package function

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestSecretVersion_LatestStaysAString_APositiveNumberBecomesANumber(t *testing.T) {
	got, err := SecretVersion("latest")
	if err != nil || got != "latest" {
		t.Fatalf("latest: %v, %v", got, err)
	}
	got, err = SecretVersion("12")
	if err != nil || got != int32(12) {
		t.Fatalf("12: %#v, %v", got, err)
	}
	// On the wire: "latest" quoted, 12 bare.
	body, _ := json.Marshal(api.UploadFunctionVersionSecretConfig{Version: got})
	if string(body) != `{"secret":null,"version":12}` {
		t.Fatalf("number on the wire: %s", body)
	}
	body, _ = json.Marshal(api.UploadFunctionVersionSecretConfig{Version: "latest"})
	if string(body) != `{"secret":null,"version":"latest"}` {
		t.Fatalf("latest on the wire: %s", body)
	}
}

func TestSecretVersion_AnythingElse_IsRefused(t *testing.T) {
	for _, text := range []string{"", "0", "-1", "+3", "03", "1.5", " 3", "3 ", "LATEST", "newest", "2147483648", "99999999999"} {
		if got, err := SecretVersion(text); err == nil {
			t.Errorf("%q was taken as %#v", text, got)
		}
	}
	if got, err := SecretVersion("2147483647"); err != nil || got != int32(2147483647) {
		t.Errorf("the largest int32: %#v, %v", got, err)
	}
}

func TestEnvName_FollowsTheApisRule(t *testing.T) {
	for _, ok := range []string{"A", "_x", "LOG_LEVEL", "a1", strings.Repeat("A", 128)} {
		if p := EnvName(ok); p != "" {
			t.Errorf("%q refused: %s", ok, p)
		}
	}
	for _, bad := range []string{"", "1A", "A-B", "A B", "TITAN_TOKEN", "PORT", "K_SERVICE", "K_REVISION", "K_CONFIGURATION", strings.Repeat("A", 129)} {
		if EnvName(bad) == "" {
			t.Errorf("%q accepted", bad)
		}
	}
	// PORT is reserved, PORTAL is not.
	if EnvName("PORTAL") != "" {
		t.Error("PORTAL refused")
	}
}

func strs(pairs ...string) types.Map {
	values := map[string]attr.Value{}
	for i := 0; i < len(pairs); i += 2 {
		values[pairs[i]] = types.StringValue(pairs[i+1])
	}
	return types.MapValueMust(types.StringType, values)
}

func refs(triples ...string) types.Map {
	values := map[string]attr.Value{}
	for i := 0; i < len(triples); i += 3 {
		values[triples[i]] = types.ObjectValueMust(secretRefType, map[string]attr.Value{
			"secret": types.StringValue(triples[i+1]), "version": types.StringValue(triples[i+2])})
	}
	return types.MapValueMust(types.ObjectType{AttrTypes: secretRefType}, values)
}

func baseModel() model {
	return model{
		Name: types.StringValue("hello"), Runtime: types.StringValue("python3.12"), Handler: types.StringValue("app.handler"),
		MemoryMib: types.Int32Value(128), TimeoutSeconds: types.Int32Value(30), MinInstances: types.Int32Value(0), MaxInstances: types.Int32Value(10),
		Schedule:    types.StringNull(),
		Environment: strs("A", "1"), SecretEnvironment: refs("S", "DB", "latest"),
		Filename: types.StringValue("/tmp/a.zip"), SourceCodeHash: types.StringValue("h1"),
		VersionNumber: types.Int32Value(1),
	}
}

func TestNeedsNewVersion_OnlyWhatAVersionCarries(t *testing.T) {
	changes := map[string]func(m *model){
		"hash":               func(m *model) { m.SourceCodeHash = types.StringValue("h2") },
		"runtime":            func(m *model) { m.Runtime = types.StringValue("python3.13") },
		"handler":            func(m *model) { m.Handler = types.StringValue("app.other") },
		"memory":             func(m *model) { m.MemoryMib = types.Int32Value(256) },
		"timeout":            func(m *model) { m.TimeoutSeconds = types.Int32Value(31) },
		"min_instances":      func(m *model) { m.MinInstances = types.Int32Value(1) },
		"max_instances":      func(m *model) { m.MaxInstances = types.Int32Value(9) },
		"cron_timeout":       func(m *model) { m.CronTimeoutSeconds = types.Int32Value(120) },
		"schedule":           func(m *model) { m.Schedule = types.StringValue("* * * * *") },
		"environment":        func(m *model) { m.Environment = strs("A", "2") },
		"secret_environment": func(m *model) { m.SecretEnvironment = refs("S", "DB", "2") },
	}
	for name, change := range changes {
		plan := baseModel()
		change(&plan)
		if !needsNewVersion(plan, baseModel()) {
			t.Errorf("a changed %s makes no version", name)
		}
	}
	same := baseModel()
	if needsNewVersion(same, baseModel()) {
		t.Error("nothing changed, and a version is needed")
	}
	// The file name alone, next to a hash, only moves the file.
	moved := baseModel()
	moved.Filename = types.StringValue("/tmp/b.zip")
	if needsNewVersion(moved, baseModel()) {
		t.Error("a moved file with the same hash makes a version")
	}
	// Without a hash the file name is all there is to tell.
	noHash := baseModel()
	noHash.SourceCodeHash = types.StringNull()
	noHashMoved := noHash
	noHashMoved.Filename = types.StringValue("/tmp/b.zip")
	if !needsNewVersion(noHashMoved, noHash) {
		t.Error("a moved file with no hash makes no version")
	}
	// An imported function has no file name in state: the configured code is only recorded.
	imported := baseModel()
	imported.Filename, imported.SourceCodeHash = types.StringNull(), types.StringNull()
	if needsNewVersion(baseModel(), imported) {
		t.Error("recording the code of an imported function makes a version")
	}
	if !needsNewVersion(func() model { m := baseModel(); m.MemoryMib = types.Int32Value(512); return m }(), imported) {
		t.Error("an imported function with another memory makes no version")
	}
	// Both numbers are part of a version: the same numbers plan nothing, and an imported function that runs others does.
	sameNumbers := baseModel()
	sameNumbers.MinInstances, sameNumbers.MaxInstances = types.Int32Value(0), types.Int32Value(10)
	if needsNewVersion(sameNumbers, baseModel()) {
		t.Error("the same min_instances and max_instances make a version")
	}
	if !needsNewVersion(func() model { m := baseModel(); m.MinInstances = types.Int32Value(2); return m }(), imported) {
		t.Error("an imported function with another min_instances makes no version")
	}
}

func TestUploadConfig_SendsTheModelAsTheConfigPart(t *testing.T) {
	m := baseModel()
	m.Schedule = types.StringValue("*/5 * * * *")
	m.MinInstances, m.MaxInstances = types.Int32Value(2), types.Int32Value(7)
	m.SecretEnvironment = refs("A", "DB", "latest", "B", "DB", "7")
	config, diags := uploadConfig(context.Background(), m)
	if diags.HasError() {
		t.Fatal(diags)
	}
	body, _ := json.Marshal(config)
	var got map[string]any
	json.Unmarshal(body, &got)
	secrets := got["secrets"].(map[string]any)
	if got["runtime"] != "python3.12" || got["handler"] != "app.handler" || got["memoryMiB"] != float64(128) || got["schedule"] != "*/5 * * * *" ||
		got["minInstances"] != float64(2) || got["maxInstances"] != float64(7) ||
		secrets["A"].(map[string]any)["version"] != "latest" || secrets["B"].(map[string]any)["version"] != float64(7) ||
		got["env"].(map[string]any)["A"] != "1" {
		t.Fatalf("config = %s", body)
	}
	// No handler, no schedule, no variables: null handler and schedule, empty maps.
	bare := baseModel()
	bare.Handler, bare.Environment, bare.SecretEnvironment = types.StringNull(), types.MapNull(types.StringType), types.MapNull(types.ObjectType{AttrTypes: secretRefType})
	config, _ = uploadConfig(context.Background(), bare)
	body, _ = json.Marshal(config)
	if !strings.Contains(string(body), `"handler":null`) || !strings.Contains(string(body), `"schedule":null`) ||
		!strings.Contains(string(body), `"env":{}`) || !strings.Contains(string(body), `"secrets":{}`) {
		t.Fatalf("bare config = %s", body)
	}
}

func version(number int32, runtime string, memory int32, env map[string]string, secrets map[string]api.FunctionVersionSecretQueryResult) api.FunctionVersionQueryResult {
	timeout := int32(30)
	return api.FunctionVersionQueryResult{Number: &number, Runtime: &runtime, MemoryMiB: &memory, TimeoutSeconds: &timeout, Env: &env, Secrets: &secrets}
}

func TestFillFromVersion_TakesWhatTheRunningVersionHas_KeepsLatestWhileTheSecretIsTheSame(t *testing.T) {
	db, other := "DB", "OTHER"
	three := int32(3)
	m := baseModel()
	m.SecretEnvironment = refs("S", "DB", "latest", "T", "DB", "3", "U", "DB", "2")
	v := version(4, "python3.13", 512, map[string]string{"B": "2"}, map[string]api.FunctionVersionSecretQueryResult{
		"S": {Secret: &db, Version: &three},    // latest resolved to 3: stays latest
		"T": {Secret: &db, Version: &three},    // pinned to 3, still 3
		"U": {Secret: &db, Version: &three},    // pinned to 2, now 3: drift
		"V": {Secret: &other, Version: &three}, // not in the model: drift
	})
	if diags := fillFromVersion(context.Background(), &m, v); diags.HasError() {
		t.Fatal(diags)
	}
	if m.Runtime.ValueString() != "python3.13" || m.MemoryMib.ValueInt32() != 512 || m.VersionNumber.ValueInt32() != 4 || !m.Environment.Equal(strs("B", "2")) {
		t.Fatalf("model = %+v", m)
	}
	want := refs("S", "DB", "latest", "T", "DB", "3", "U", "DB", "3", "V", "OTHER", "3")
	if !m.SecretEnvironment.Equal(want) {
		t.Fatalf("secret_environment = %v, want %v", m.SecretEnvironment, want)
	}
	// A "latest" in the model that now names another secret is not kept.
	m2 := baseModel()
	m2.SecretEnvironment = refs("S", "DB", "latest")
	fillFromVersion(context.Background(), &m2, version(1, "python3.12", 128, nil, map[string]api.FunctionVersionSecretQueryResult{"S": {Secret: &other, Version: &three}}))
	if !m2.SecretEnvironment.Equal(refs("S", "OTHER", "3")) {
		t.Fatalf("secret_environment = %v", m2.SecretEnvironment)
	}
}

func TestFillFromVersion_TakesMinAndMaxInstances_AVersionWithNoneKeepsWhatTheModelHas(t *testing.T) {
	m := baseModel()
	v := version(2, "python3.12", 128, nil, nil)
	two, six := int32(2), int32(6)
	v.MinInstances, v.MaxInstances = &two, &six
	fillFromVersion(context.Background(), &m, v)
	if m.MinInstances.ValueInt32() != 2 || m.MaxInstances.ValueInt32() != 6 {
		t.Fatalf("min_instances %v, max_instances %v, want 2 and 6", m.MinInstances, m.MaxInstances)
	}
	// An API that names neither leaves the model's numbers, the defaults here.
	kept := baseModel()
	fillFromVersion(context.Background(), &kept, version(2, "python3.12", 128, nil, nil))
	if kept.MinInstances.ValueInt32() != 0 || kept.MaxInstances.ValueInt32() != 10 {
		t.Fatalf("min_instances %v, max_instances %v, want the defaults 0 and 10", kept.MinInstances, kept.MaxInstances)
	}
}

func TestFillFromVersion_NoVariablesAndNoSecrets_LeavesNullAsNull_AndClearsWhatIsGone(t *testing.T) {
	bare := baseModel()
	bare.Environment, bare.SecretEnvironment = types.MapNull(types.StringType), types.MapNull(types.ObjectType{AttrTypes: secretRefType})
	fillFromVersion(context.Background(), &bare, version(1, "python3.12", 128, map[string]string{}, map[string]api.FunctionVersionSecretQueryResult{}))
	if !bare.Environment.IsNull() || !bare.SecretEnvironment.IsNull() {
		t.Fatalf("null became %v, %v", bare.Environment, bare.SecretEnvironment)
	}
	gone := baseModel() // the model has A=1 and S, the running version has none
	fillFromVersion(context.Background(), &gone, version(2, "python3.12", 128, map[string]string{}, map[string]api.FunctionVersionSecretQueryResult{}))
	if !gone.Environment.IsNull() || !gone.SecretEnvironment.IsNull() {
		t.Fatalf("variables that are gone stayed: %v, %v", gone.Environment, gone.SecretEnvironment)
	}
}

// An imported state holds the secret versions the API resolved (numbers); the configured "latest" for the same secret
// is the same thing, so it makes no version. Another secret, or another number, still does.
func TestNeedsNewVersion_ImportedPinnedSecret_EqualsPlannedLatestOfTheSameSecret(t *testing.T) {
	imported := baseModel()
	imported.Filename, imported.SourceCodeHash = types.StringNull(), types.StringNull()
	imported.SecretEnvironment = refs("S", "DB", "3")
	plan := func(triples ...string) model { m := baseModel(); m.SecretEnvironment = refs(triples...); return m }

	if needsNewVersion(plan("S", "DB", "latest"), imported) {
		t.Error("latest of the pinned secret makes a version after an import")
	}
	if needsNewVersion(plan("S", "DB", "3"), imported) {
		t.Error("the same number makes a version after an import")
	}
	if !needsNewVersion(plan("S", "DB", "2"), imported) {
		t.Error("another number makes no version")
	}
	if !needsNewVersion(plan("S", "OTHER", "latest"), imported) {
		t.Error("another secret makes no version")
	}
	if !needsNewVersion(plan("S", "DB", "latest", "T", "DB", "latest"), imported) {
		t.Error("an added entry makes no version")
	}
	// Only an import is read this way: a function Terraform made keeps latest != a number.
	managed := baseModel()
	managed.SecretEnvironment = refs("S", "DB", "3")
	if !needsNewVersion(plan("S", "DB", "latest"), managed) {
		t.Error("a managed function's latest vs 3 makes no version")
	}
}
