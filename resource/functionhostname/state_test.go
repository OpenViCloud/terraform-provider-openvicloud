package functionhostname

import (
	"strings"
	"testing"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
)

func ptr[T any](v T) *T { return &v }

func aHostname(id string, status api.FunctionHostnameStatus) api.FunctionHostnameQueryResult {
	return api.FunctionHostnameQueryResult{Id: ptr(id), Hostname: ptr("api.example.com"), Status: &status}
}

func TestFind_PicksTheHostnameById(t *testing.T) {
	hostnames := []api.FunctionHostnameQueryResult{aHostname("a", api.FunctionHostnameStatusActive), aHostname("b", api.FunctionHostnameStatusActive)}

	if found := Find(hostnames, "b"); found == nil || *found.Id != "b" {
		t.Fatalf("found = %+v", found)
	}
	if Find(hostnames, "c") != nil {
		t.Fatal("a hostname not in the list must not be found")
	}
}

// Waiting for Active would hang the apply until the customer adds the CNAME: leaving Creating is enough.
func TestCreated_WhileCreating_KeepsWaiting_ThenDoneOnceItLeavesCreating(t *testing.T) {
	if done, err := Created(aHostname("a", api.FunctionHostnameStatusCreating)); done || err != nil {
		t.Fatalf("creating: done = %v, err = %v", done, err)
	}
	for _, status := range []api.FunctionHostnameStatus{api.FunctionHostnameStatusWaitingForDns,
		api.FunctionHostnameStatusWaitingForCertificate, api.FunctionHostnameStatusActive, api.FunctionHostnameStatusUnknown} {
		if done, err := Created(aHostname("a", status)); !done || err != nil {
			t.Fatalf("%s: done = %v, err = %v", status, done, err)
		}
	}
}

func TestCreated_AStatusTheProviderDoesNotKnow_KeepsWaiting(t *testing.T) {
	if done, err := Created(aHostname("a", api.FunctionHostnameStatus("Moving"))); done || err != nil {
		t.Fatalf("done = %v, err = %v", done, err)
	}
}

func TestCreated_Failed_FailsWithTheReason(t *testing.T) {
	hostname := aHostname("a", api.FunctionHostnameStatusFailed)
	hostname.RequestFailureReason = ptr("Cloudflare refused the custom hostname")

	done, err := Created(hostname)
	if done || err == nil || !strings.Contains(err.Error(), "Failed") || !strings.Contains(err.Error(), "Cloudflare refused the custom hostname") {
		t.Fatalf("done = %v, err = %v", done, err)
	}
}

func TestCreated_FailedNotFoundDeletingOrDeleted_FailsWithoutAReason(t *testing.T) {
	for _, status := range []api.FunctionHostnameStatus{api.FunctionHostnameStatusFailed, api.FunctionHostnameStatusNotFound,
		api.FunctionHostnameStatusDeleting, api.FunctionHostnameStatusDeleted} {
		if done, err := Created(aHostname("a", status)); done || err == nil {
			t.Fatalf("%s: done = %v, err = %v", status, done, err)
		}
	}
}

func TestGone_LeavingTheList_IsGone_ARefusedDelete_Fails(t *testing.T) {
	if done, err := Gone(nil); !done || err != nil {
		t.Fatalf("not listed: done = %v, err = %v", done, err)
	}
	deleted := aHostname("a", api.FunctionHostnameStatusDeleted)
	if done, err := Gone(&deleted); !done || err != nil {
		t.Fatalf("deleted: done = %v, err = %v", done, err)
	}
	deleting := aHostname("a", api.FunctionHostnameStatusDeleting)
	if done, err := Gone(&deleting); done || err != nil {
		t.Fatalf("deleting: done = %v, err = %v", done, err)
	}
	refused := aHostname("a", api.FunctionHostnameStatusActive)
	refused.RequestFailureReason = ptr("the mapping is held")
	if done, err := Gone(&refused); done || err == nil || !strings.Contains(err.Error(), "the mapping is held") {
		t.Fatalf("refused: done = %v, err = %v", done, err)
	}
}

func TestDeletable_WhileCreating_Waits_OtherwiseGoes(t *testing.T) {
	creating := aHostname("h", api.FunctionHostnameStatusCreating)
	if Deletable(&creating) {
		t.Fatal("the API refuses to delete a hostname whose add is pending")
	}
	for _, status := range []api.FunctionHostnameStatus{api.FunctionHostnameStatusWaitingForDns, api.FunctionHostnameStatusDeleting,
		api.FunctionHostnameStatusFailed} {
		hostname := aHostname("h", status)
		if !Deletable(&hostname) {
			t.Fatalf("status %s", status)
		}
	}
	if !Deletable(nil) {
		t.Fatal("a hostname no longer listed needs no wait")
	}
}

func TestImportId_IsFunctionSlashHostname(t *testing.T) {
	function, hostname, ok := SplitImportId("f-1/h-2")
	if !ok || function != "f-1" || hostname != "h-2" {
		t.Fatalf("function = %q, hostname = %q, ok = %v", function, hostname, ok)
	}
	for _, bad := range []string{"h-2", "/h-2", "f-1/", "a/b/c"} {
		if _, _, ok := SplitImportId(bad); ok {
			t.Fatalf("%q must be refused", bad)
		}
	}
}

// The API stores a hostname trimmed, in lower case and without a trailing dot: any other form would plan a change
// every time.
func TestCheckHostname_UpperCaseATrailingDotOrSurroundingSpace_IsRefused(t *testing.T) {
	for _, good := range []string{"api.example.com", "a-b.c0.example.org"} {
		if problem := CheckHostname(good); problem != "" {
			t.Fatalf("%q: %s", good, problem)
		}
	}
	for bad, want := range map[string]string{
		"API.example.com":   "lower case",
		"api.example.com.":  "trailing dot",
		"Api.Example.com.":  "lower case",
		" api.example.com":  "space",
		"api.example.com\n": "space",
	} {
		if problem := CheckHostname(bad); !strings.Contains(problem, want) {
			t.Fatalf("%q: problem = %q, want it to say %q", bad, problem, want)
		}
	}
}
