package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenViCloud/terraform-provider-openvicloud/resource/function"
	"github.com/OpenViCloud/terraform-provider-openvicloud/resource/functionhostname"
)

// fakeFunctionApi answers the /v1 routes of functions and function secrets from memory, so Terraform itself plans and
// applies the provider without an OpenViCloud API. Every request is logged; a function is Active at once after a
// deploy, unless a test asks for polls that still show Deploying or a failed deploy.
type fakeFunctionApi struct {
	mu        sync.Mutex
	server    *httptest.Server
	requests  []string
	clusters  []string
	runtimes  []string // names GET /v1/function-runtimes lists
	secrets   map[string]*fakeSecret
	secretUse map[string]string // secret name -> the message of the 409 a delete gets
	functions map[string]*fakeFunction
	nextId    int

	creates []map[string]any // POST /v1/tenant/functions bodies
	uploads []fakeUpload
	deploys []string // version ids sent to deploy
	deletes []string // function ids sent to DELETE

	secretCreates  []map[string]any
	secretVersions []map[string]any
	secretKeys     []string // Idempotency-Key of every secret write

	deployPolls     int    // GETs of a function after a deploy that still say Deploying
	deployFailure   string // when set, a deploy gives up with this reason
	getsAfterDeploy int
	refused         int      // deploys and deletes answered 422 INVALID_STATUS because the function was Deploying
	quotaRefusedAt  string   // "deploy": when set, a deploy answers 422 FUNCTION_INSTANCE_QUOTA_EXCEEDED
	events          []string // what the function endpoints answered, in order: "GET Deploying", "GET Active", "UPLOAD", "DEPLOY", "DELETE"

	hostnames         map[string]*fakeHostname // by id
	hostnameAdds      []map[string]any         // POST …/hostnames bodies
	hostnameKeys      []string                 // Idempotency-Key of every add
	hostnameDeletes   []string                 // hostname ids sent to DELETE
	hostnameRefused   int                      // deletes answered 422 INVALID_STATUS because the hostname was Creating
	hostnameCreating  int                      // lists that still show a new hostname Creating
	hostnameDeleting  int                      // lists that still show a deleted hostname Deleting
	hostnameFailure   string                   // when set, an add gives up with this reason
	hostnameSettlesAt string                   // the status an add ends in; WaitingForDns when unset
}

type fakeHostname struct {
	id, function, hostname, status, reason string
	pollsLeft                              int // lists that still show Creating or Deleting
}

const quotaTitle = "The tenant's functions would keep 11 instances running; the most is 10."

type fakeSecret struct{ values []string }

type fakeFunction struct {
	id, name, cluster, status string
	running                   string
	reason                    string
	pollsLeft                 int
	busy                      int // polls (GETs in a row, no other request between) that still say Deploying; a deploy or a delete meanwhile is refused with 422
	versions                  []*fakeVersion
}

type fakeVersion struct {
	id     string
	number int
	config map[string]any
	code   []byte
}

type fakeUpload struct {
	key, contentType, configType, codeType, codeName string
	config                                           map[string]any
	code                                             []byte
}

func newFakeFunctionApi(t *testing.T) *fakeFunctionApi {
	f := &fakeFunctionApi{
		clusters: []string{"local-function"}, secrets: map[string]*fakeSecret{}, secretUse: map[string]string{},
		functions: map[string]*fakeFunction{}, hostnames: map[string]*fakeHostname{},
	}
	// The waits of the function resource poll every 5 s; against a fake they need not.
	t.Cleanup(function.SetPollInterval(time.Millisecond))
	t.Cleanup(functionhostname.SetPollInterval(time.Millisecond))
	mux := http.NewServeMux()
	logged := func(handler http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.requests = append(f.requests, r.Method+" "+r.URL.Path)
			f.mu.Unlock()
			handler(w, r)
		}
	}
	mux.HandleFunc("GET /v1/function-clusters", logged(f.listClusters))
	mux.HandleFunc("GET /v1/function-runtimes", logged(f.listRuntimes))
	mux.HandleFunc("POST /v1/tenant/function-secrets", logged(f.createSecret))
	mux.HandleFunc("POST /v1/tenant/function-secrets/{name}/versions", logged(f.addSecretVersion))
	mux.HandleFunc("GET /v1/tenant/function-secrets", logged(f.listSecrets))
	mux.HandleFunc("DELETE /v1/tenant/function-secrets/{name}", logged(f.deleteSecret))
	mux.HandleFunc("POST /v1/tenant/functions", logged(f.createFunction))
	mux.HandleFunc("GET /v1/tenant/functions/{id}", logged(f.getFunction))
	mux.HandleFunc("DELETE /v1/tenant/functions/{id}", logged(f.deleteFunction))
	mux.HandleFunc("POST /v1/tenant/functions/{id}/versions", logged(f.uploadVersion))
	mux.HandleFunc("GET /v1/tenant/functions/{id}/versions", logged(f.listVersions))
	mux.HandleFunc("POST /v1/tenant/functions/{id}/deploy", logged(f.deploy))
	mux.HandleFunc("GET /v1/tenant/functions/{id}/hostnames", logged(f.listHostnames))
	mux.HandleFunc("POST /v1/tenant/functions/{id}/hostnames", logged(f.addHostname))
	mux.HandleFunc("DELETE /v1/tenant/functions/{id}/hostnames/{hostnameId}", logged(f.deleteHostname))
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func writeJson(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func problem(w http.ResponseWriter, status int, code, title string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"status": status, "title": title, "code": code})
}

// count is how many requests of this kind ("POST /v1/tenant/functions") the API has seen.
func (f *fakeFunctionApi) count(request string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if r == request {
			n++
		}
	}
	return n
}

// writes is how many requests that change something the API has seen.
func (f *fakeFunctionApi) writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if !strings.HasPrefix(r, "GET ") {
			n++
		}
	}
	return n
}

func (f *fakeFunctionApi) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeFunctionApi) listClusters(w http.ResponseWriter, r *http.Request) {
	list := []map[string]string{}
	for _, id := range f.clusters {
		list = append(list, map[string]string{"id": id, "name": id})
	}
	writeJson(w, http.StatusOK, list)
}

func (f *fakeFunctionApi) listRuntimes(w http.ResponseWriter, r *http.Request) {
	list := []map[string]string{}
	for _, name := range f.runtimes {
		list = append(list, map[string]string{"name": name})
	}
	writeJson(w, http.StatusOK, list)
}

// ---- secrets

func (f *fakeFunctionApi) createSecret(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if json.NewDecoder(r.Body).Decode(&body) != nil || r.Header.Get("Idempotency-Key") == "" {
		problem(w, http.StatusBadRequest, "VALIDATION_ERROR", "bad body or no Idempotency-Key")
		return
	}
	name, _ := body["name"].(string)
	value, _ := body["value"].(string)
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.secrets[name]; exists {
		problem(w, http.StatusConflict, "FUNCTION_SECRET_EXISTS", "A secret named "+name+" already exists.")
		return
	}
	f.secrets[name] = &fakeSecret{values: []string{value}}
	f.secretCreates = append(f.secretCreates, body)
	f.secretKeys = append(f.secretKeys, r.Header.Get("Idempotency-Key"))
	writeJson(w, http.StatusCreated, map[string]any{"version": 1})
}

func (f *fakeFunctionApi) addSecretVersion(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if json.NewDecoder(r.Body).Decode(&body) != nil || r.Header.Get("Idempotency-Key") == "" {
		problem(w, http.StatusBadRequest, "VALIDATION_ERROR", "bad body or no Idempotency-Key")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	secret, ok := f.secrets[r.PathValue("name")]
	if !ok {
		problem(w, http.StatusNotFound, "FUNCTION_SECRET_NOT_FOUND", "No such secret.")
		return
	}
	value, _ := body["value"].(string)
	secret.values = append(secret.values, value)
	f.secretVersions = append(f.secretVersions, body)
	f.secretKeys = append(f.secretKeys, r.Header.Get("Idempotency-Key"))
	writeJson(w, http.StatusCreated, map[string]any{"version": len(secret.values)})
}

func (f *fakeFunctionApi) listSecrets(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := []map[string]any{}
	for name, secret := range f.secrets {
		versions := []map[string]any{}
		for i := range secret.values {
			versions = append(versions, map[string]any{"version": i + 1, "createdAt": "2026-11-30T00:00:00Z"})
		}
		// Never a value: the API does not return one.
		list = append(list, map[string]any{"name": name, "latestVersion": len(secret.values), "createdAt": "2026-11-30T00:00:00Z",
			"versions": versions, "usedBy": []any{}})
	}
	writeJson(w, http.StatusOK, list)
}

func (f *fakeFunctionApi) deleteSecret(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := r.PathValue("name")
	if _, ok := f.secrets[name]; !ok {
		problem(w, http.StatusNotFound, "FUNCTION_SECRET_NOT_FOUND", "No such secret.")
		return
	}
	if message, inUse := f.secretUse[name]; inUse {
		problem(w, http.StatusConflict, "FUNCTION_SECRET_IN_USE", message)
		return
	}
	delete(f.secrets, name)
	w.WriteHeader(http.StatusNoContent)
}

// secretValues is every value the fake holds for a secret, oldest first.
func (f *fakeFunctionApi) secretValues(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if secret, ok := f.secrets[name]; ok {
		return append([]string(nil), secret.values...)
	}
	return nil
}

// ---- functions

func (f *fakeFunctionApi) createFunction(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if json.NewDecoder(r.Body).Decode(&body) != nil || r.Header.Get("Idempotency-Key") == "" {
		problem(w, http.StatusBadRequest, "VALIDATION_ERROR", "bad body or no Idempotency-Key")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextId++
	id := fmt.Sprintf("7c1e0000-0000-4000-8000-%012d", f.nextId)
	f.functions[id] = &fakeFunction{id: id, name: fmt.Sprint(body["name"]), cluster: fmt.Sprint(body["clusterId"]), status: "Inactive"}
	f.creates = append(f.creates, body)
	writeJson(w, http.StatusCreated, map[string]any{"functionId": id})
}

func (f *fakeFunctionApi) getFunction(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn, ok := f.functions[r.PathValue("id")]
	if !ok {
		problem(w, http.StatusNotFound, "FUNCTION_NOT_FOUND", "Function not found.")
		return
	}
	if len(f.deploys) > 0 {
		f.getsAfterDeploy++
	}
	status := fn.status
	if fn.busy > 0 {
		// A refresh is a GET of the function followed by a GET of its versions; only a GET right after a GET of the same
		// function is a poll, and only a poll lets the busy period run out: the wait that has to happen is the one of the
		// request that is held back, not the refresh before it.
		self := "GET " + r.URL.Path
		if n := len(f.requests); n >= 2 && f.requests[n-2] == self {
			fn.busy--
		}
		status = "Deploying"
	} else if fn.pollsLeft > 0 {
		fn.pollsLeft--
		status = "Deploying"
	}
	f.events = append(f.events, "GET "+status)
	body := map[string]any{"id": fn.id, "name": fn.name, "clusterId": fn.cluster, "status": status}
	if fn.running != "" {
		body["runningVersionId"] = fn.running
		body["url"] = "http://fn" + fn.id[len(fn.id)-4:] + ".fn.localhost"
	}
	if fn.reason != "" {
		body["requestFailureReason"] = fn.reason
	}
	writeJson(w, http.StatusOK, body)
}

func (f *fakeFunctionApi) deleteFunction(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn, ok := f.functions[r.PathValue("id")]
	if !ok {
		problem(w, http.StatusNotFound, "FUNCTION_NOT_FOUND", "Function not found.")
		return
	}
	if fn.busy > 0 {
		f.refused++
		problem(w, http.StatusUnprocessableEntity, "INVALID_STATUS", "The function is Deploying.")
		return
	}
	fn.status = "Deleted"
	f.events = append(f.events, "DELETE")
	f.deletes = append(f.deletes, fn.id)
	w.WriteHeader(http.StatusAccepted)
}

func (f *fakeFunctionApi) uploadVersion(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || key == "" {
		problem(w, http.StatusBadRequest, "VALIDATION_ERROR", "not multipart/form-data, or no Idempotency-Key")
		return
	}
	upload := fakeUpload{key: key, contentType: mediaType}
	reader := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			problem(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		content, _ := io.ReadAll(part)
		switch part.FormName() {
		case "config":
			upload.configType = part.Header.Get("Content-Type")
			if json.Unmarshal(content, &upload.config) != nil {
				problem(w, http.StatusBadRequest, "VALIDATION_ERROR", "config is not JSON")
				return
			}
		case "code":
			upload.codeType, upload.codeName, upload.code = part.Header.Get("Content-Type"), part.FileName(), content
		default:
			problem(w, http.StatusBadRequest, "VALIDATION_ERROR", "unexpected part "+part.FormName())
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fn, ok := f.functions[r.PathValue("id")]
	if !ok {
		problem(w, http.StatusNotFound, "FUNCTION_NOT_FOUND", "Function not found.")
		return
	}
	f.events = append(f.events, "UPLOAD")
	f.uploads = append(f.uploads, upload)
	version := &fakeVersion{id: fmt.Sprintf("a0000000-0000-4000-8000-%012d", len(f.uploads)), number: len(fn.versions) + 1, config: upload.config, code: upload.code}
	fn.versions = append(fn.versions, version)
	writeJson(w, http.StatusCreated, map[string]any{"versionId": version.id})
}

// orDefault is what the API gives a version for a number its config left out (or null): the default.
func orDefault(value, fallback any) any {
	if value == nil {
		return fallback
	}
	return value
}

// versionBody is a version as GET …/versions shows it: the configuration with each secret's version resolved to a number.
func (f *fakeFunctionApi) versionBody(v *fakeVersion) map[string]any {
	body := map[string]any{"id": v.id, "number": v.number, "runtime": v.config["runtime"], "memoryMiB": v.config["memoryMiB"],
		"timeoutSeconds": v.config["timeoutSeconds"], "cronTimeoutSeconds": orDefault(v.config["cronTimeoutSeconds"], v.config["timeoutSeconds"]), "minInstances": orDefault(v.config["minInstances"], float64(0)), "maxInstances": orDefault(v.config["maxInstances"], float64(10)), "handler": v.config["handler"], "schedule": v.config["schedule"],
		"env": v.config["env"], "codeBytes": len(v.code)}
	secrets := map[string]any{}
	if configured, ok := v.config["secrets"].(map[string]any); ok {
		for env, ref := range configured {
			ref := ref.(map[string]any)
			version := ref["version"]
			if version == "latest" {
				if secret, ok := f.secrets[fmt.Sprint(ref["secret"])]; ok {
					version = len(secret.values)
				}
			}
			secrets[env] = map[string]any{"secret": ref["secret"], "version": version}
		}
	}
	body["secrets"] = secrets
	if body["env"] == nil {
		body["env"] = map[string]any{}
	}
	return body
}

func (f *fakeFunctionApi) listVersions(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn, ok := f.functions[r.PathValue("id")]
	if !ok {
		problem(w, http.StatusNotFound, "FUNCTION_NOT_FOUND", "Function not found.")
		return
	}
	list := []map[string]any{}
	for i := len(fn.versions) - 1; i >= 0; i-- {
		list = append(list, f.versionBody(fn.versions[i]))
	}
	writeJson(w, http.StatusOK, list)
}

func (f *fakeFunctionApi) deploy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		VersionId string `json:"versionId"`
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fn, ok := f.functions[r.PathValue("id")]
	if !ok {
		problem(w, http.StatusNotFound, "FUNCTION_NOT_FOUND", "Function not found.")
		return
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		problem(w, http.StatusBadRequest, "VALIDATION_ERROR", "bad body")
		return
	}
	if f.quotaRefusedAt == "deploy" {
		problem(w, http.StatusUnprocessableEntity, "FUNCTION_INSTANCE_QUOTA_EXCEEDED", quotaTitle)
		return
	}
	if fn.busy > 0 {
		f.refused++
		problem(w, http.StatusUnprocessableEntity, "INVALID_STATUS", "The function is Deploying.")
		return
	}
	for _, v := range fn.versions {
		if v.id == body.VersionId {
			f.events = append(f.events, "DEPLOY")
			f.deploys = append(f.deploys, body.VersionId)
			if f.deployFailure != "" {
				fn.reason = f.deployFailure
				w.WriteHeader(http.StatusAccepted)
				return
			}
			fn.running, fn.status, fn.reason, fn.pollsLeft = v.id, "Active", "", f.deployPolls
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}
	problem(w, http.StatusNotFound, "FUNCTION_VERSION_NOT_FOUND", "No such version.")
}

// seedFunction adds a function with one running version, as another client (portal, CLI) would have made it.
func (f *fakeFunctionApi) seedFunction(name string, config map[string]any) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextId++
	id := fmt.Sprintf("7c1e0000-0000-4000-8000-%012d", f.nextId)
	version := &fakeVersion{id: fmt.Sprintf("b0000000-0000-4000-8000-%012d", f.nextId), number: 1, config: config, code: []byte("outside")}
	f.functions[id] = &fakeFunction{id: id, name: name, cluster: f.clusters[0], status: "Active", running: version.id, versions: []*fakeVersion{version}}
	return id
}

// deployOutside deploys one more version of a function behind Terraform's back.
func (f *fakeFunctionApi) deployOutside(id string, config map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn := f.functions[id]
	version := &fakeVersion{id: fmt.Sprintf("c0000000-0000-4000-8000-%012d", len(fn.versions)+100), number: len(fn.versions) + 1, config: config, code: []byte("outside")}
	fn.versions = append(fn.versions, version)
	fn.running = version.id
}

// markDeleted makes the API answer Deleted for every function, as if someone had deleted them.
func (f *fakeFunctionApi) markDeleted() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fn := range f.functions {
		fn.status = "Deleted"
	}
}

// stayDeploying makes every function answer Deploying (a deploy from the portal, an apply that was interrupted) until
// the request that has to wait has polled it n times: a deploy or a delete of it meanwhile is refused with 422
// INVALID_STATUS, as the API does. The reads of a refresh answer Deploying too but do not count.
func (f *fakeFunctionApi) stayDeploying(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fn := range f.functions {
		fn.busy = n
	}
}

// refusals is how many deploys and deletes the API refused because the function was Deploying.
func (f *fakeFunctionApi) refusals() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refused
}

// waitedBefore reports whether the last request of this kind ("UPLOAD", "DEPLOY", "DELETE") came only after the
// provider had polled the function at least polls times while it was Deploying and then once more with it settled.
func (f *fakeFunctionApi) waitedBefore(kind string, polls int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	at := -1
	for i, e := range f.events {
		if e == kind {
			at = i
		}
	}
	if at < 0 {
		return fmt.Errorf("no %s was sent: %v", kind, f.events)
	}
	if at == 0 || f.events[at-1] != "GET Active" {
		return fmt.Errorf("%s was not sent right after a poll that saw the function settled: %v", kind, f.events)
	}
	deploying := 0
	for i := at - 2; i >= 0 && f.events[i] == "GET Deploying"; i-- {
		deploying++
	}
	if deploying < polls {
		return fmt.Errorf("%s came after %d polls that saw Deploying, want at least %d: %v", kind, deploying, polls, f.events)
	}
	return nil
}

// ---- hostnames

const fakeCnameTarget = "domains.ovc-run.com"

// addHostname stores the hostname lower case without a trailing dot (plan refuses a spaced one); an add sent again
// with the same Idempotency-Key answers the first hostname.
func (f *fakeFunctionApi) addHostname(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	key := r.Header.Get("Idempotency-Key")
	if json.NewDecoder(r.Body).Decode(&body) != nil || key == "" {
		problem(w, http.StatusBadRequest, "VALIDATION_ERROR", "bad body or no Idempotency-Key")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fn, ok := f.functions[r.PathValue("id")]
	if !ok || fn.status == "Deleted" {
		problem(w, http.StatusNotFound, "FUNCTION_NOT_FOUND", "Function not found.")
		return
	}
	if fn.running == "" {
		problem(w, http.StatusUnprocessableEntity, "INVALID_STATUS", "The function has never been deployed.")
		return
	}
	for i, earlier := range f.hostnameKeys {
		if earlier == key {
			writeJson(w, http.StatusCreated, map[string]any{"hostnameId": fmt.Sprintf("40000000-0000-4000-8000-%012d", i+1)})
			return
		}
	}
	name := strings.TrimSuffix(strings.ToLower(fmt.Sprint(body["hostname"])), ".")
	for _, h := range f.hostnames {
		if h.hostname == name {
			problem(w, http.StatusConflict, "FUNCTION_HOSTNAME_TAKEN", "The hostname "+name+" is already used by a function.")
			return
		}
	}
	f.hostnameAdds = append(f.hostnameAdds, body)
	f.hostnameKeys = append(f.hostnameKeys, key)
	id := fmt.Sprintf("40000000-0000-4000-8000-%012d", len(f.hostnameKeys))
	f.hostnames[id] = &fakeHostname{id: id, function: fn.id, hostname: name, status: "Creating", pollsLeft: f.hostnameCreating}
	writeJson(w, http.StatusCreated, map[string]any{"hostnameId": id})
}

// listHostnames answers the hostnames of a function; every list counts down the ones Creating or Deleting, and a
// hostname whose delete ran out leaves the list, as a Deleted one does.
func (f *fakeFunctionApi) listHostnames(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn, ok := f.functions[r.PathValue("id")]
	if !ok || fn.status == "Deleted" {
		problem(w, http.StatusNotFound, "FUNCTION_NOT_FOUND", "Function not found.")
		return
	}
	list := []map[string]any{}
	for _, h := range f.hostnames {
		if h.function != fn.id {
			continue
		}
		if h.status == "Creating" || h.status == "Deleting" {
			if h.pollsLeft > 0 {
				h.pollsLeft--
			} else if h.status == "Deleting" {
				delete(f.hostnames, h.id)
				continue
			} else if f.hostnameFailure != "" {
				h.status, h.reason = "Failed", f.hostnameFailure
			} else {
				h.status = cmp.Or(f.hostnameSettlesAt, "WaitingForDns")
			}
		}
		body := map[string]any{"id": h.id, "hostname": h.hostname, "status": h.status, "cnameTarget": fakeCnameTarget,
			"createdAt": "2026-12-25T00:00:00Z"}
		if h.reason != "" {
			body["requestFailureReason"] = h.reason
		}
		list = append(list, body)
	}
	writeJson(w, http.StatusOK, list)
}

func (f *fakeFunctionApi) deleteHostname(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hostnames[r.PathValue("hostnameId")]
	if !ok || h.function != r.PathValue("id") {
		problem(w, http.StatusNotFound, "FUNCTION_HOSTNAME_NOT_FOUND", "Hostname not found.")
		return
	}
	if h.status == "Creating" {
		f.hostnameRefused++
		problem(w, http.StatusUnprocessableEntity, "INVALID_STATUS", "The hostname is Creating.")
		return
	}
	f.hostnameDeletes = append(f.hostnameDeletes, h.id)
	if h.status != "Deleting" {
		h.status, h.reason, h.pollsLeft = "Deleting", "", f.hostnameDeleting
	}
	w.WriteHeader(http.StatusAccepted)
}

// seedHostname adds a hostname to a function, as another client (portal, CLI) would have; it returns its id.
func (f *fakeFunctionApi) seedHostname(function, hostname, status string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostnameKeys = append(f.hostnameKeys, "seeded")
	id := fmt.Sprintf("40000000-0000-4000-8000-%012d", len(f.hostnameKeys))
	f.hostnames[id] = &fakeHostname{id: id, function: function, hostname: hostname, status: status}
	return id
}

// stayCreating puts every hostname back in Creating (an add from the portal, an apply that was interrupted) for n
// more lists: a delete meanwhile is refused with 422 INVALID_STATUS, as the API does.
func (f *fakeFunctionApi) stayCreating(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range f.hostnames {
		h.status, h.pollsLeft = "Creating", n
	}
}

// hostnameIds is the id of every hostname the fake holds, any status.
func (f *fakeFunctionApi) hostnameIds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := []string{}
	for id := range f.hostnames {
		ids = append(ids, id)
	}
	return ids
}
