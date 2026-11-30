package function

import (
	"net/http"
	"strings"
	"testing"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
)

func fn(status api.FunctionStatus, running string, failure string) api.FunctionQueryResult {
	f := api.FunctionQueryResult{Status: &status}
	if running != "" {
		f.RunningVersionId = &running
	}
	if failure != "" {
		f.RequestFailureReason = &failure
	}
	return f
}

func TestDeployed_StatusAndRunningVersion_ToResult(t *testing.T) {
	cases := []struct {
		name    string
		f       api.FunctionQueryResult
		done    bool
		errPart string
	}{
		{"Active and the wanted version runs", fn(api.FunctionStatusActive, "v2", ""), true, ""},
		{"Active but an older version runs: wait", fn(api.FunctionStatusActive, "v1", ""), false, ""},
		{"Deploying: wait", fn(api.FunctionStatusDeploying, "v1", ""), false, ""},
		{"Deploying with a reason left by an earlier deploy: still wait", fn(api.FunctionStatusDeploying, "", "old failure"), false, ""},
		{"gave up on a first deploy", fn(api.FunctionStatusInactive, "", "revision not Ready"), false, "revision not Ready"},
		{"gave up, the older version still runs", fn(api.FunctionStatusActive, "v1", "revision not Ready"), false, "revision not Ready"},
		{"Inactive with no reason yet: wait", fn(api.FunctionStatusInactive, "", ""), false, ""},
		{"NotFound with the version running: the reconciler has not seen the Service, wait", fn(api.FunctionStatusNotFound, "v2", ""), false, ""},
		{"deleted meanwhile", fn(api.FunctionStatusDeleted, "", ""), false, "deleted before"},
		{"a status word the provider does not know: wait", fn(api.FunctionStatus("Warming"), "", ""), false, ""},
		{"no status: wait", api.FunctionQueryResult{}, false, ""},
	}
	for _, c := range cases {
		done, err := Deployed(c.f, "v2")
		if done != c.done || (c.errPart == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.errPart)) {
			t.Errorf("%s: Deployed = %v, %v", c.name, done, err)
		}
	}
}

func TestDeployable_OnlyAFunctionAtRestTakesADeploy(t *testing.T) {
	for status, want := range map[api.FunctionStatus]bool{
		api.FunctionStatusActive: true, api.FunctionStatusInactive: true, api.FunctionStatusNotFound: true,
		api.FunctionStatusDeploying: false, api.FunctionStatus("Warming"): false,
	} {
		ok, err := Deployable(fn(status, "", ""))
		if ok != want || err != nil {
			t.Errorf("%s: Deployable = %v, %v, want %v", status, ok, err, want)
		}
	}
	for _, status := range []api.FunctionStatus{api.FunctionStatusDeleting, api.FunctionStatusDeleted} {
		if _, err := Deployable(fn(status, "", "")); err == nil {
			t.Errorf("%s: a function that is going or gone took a deploy", status)
		}
	}
}

// titan-ops features/terraform-provider/design.md#delete-after-pending: the API refuses a delete while a deploy waits.
func TestDeletable_WaitsOutADeploy_AndAnUnknownStatus(t *testing.T) {
	for status, want := range map[api.FunctionStatus]bool{
		api.FunctionStatusDeploying: false, api.FunctionStatus("Warming"): false,
		api.FunctionStatusActive: true, api.FunctionStatusInactive: true, api.FunctionStatusNotFound: true,
		api.FunctionStatusDeleting: true, api.FunctionStatusDeleted: true,
	} {
		if got := Deletable(fn(status, "", "")); got != want {
			t.Errorf("%s: Deletable = %v, want %v", status, got, want)
		}
	}
	if Deletable(api.FunctionQueryResult{}) {
		t.Error("a function with no status was deletable")
	}
}

func TestGone_404OrDeleted_IsGone_ASettledStatusIsAFailedDelete(t *testing.T) {
	if gone, err := Gone(http.StatusNotFound, nil); !gone || err != nil {
		t.Errorf("404: %v, %v", gone, err)
	}
	f := fn(api.FunctionStatusDeleted, "", "")
	if gone, err := Gone(200, &f); !gone || err != nil {
		t.Errorf("Deleted: %v, %v", gone, err)
	}
	for _, status := range []api.FunctionStatus{api.FunctionStatusDeleting, api.FunctionStatus("Warming")} {
		f := fn(status, "", "")
		if gone, err := Gone(200, &f); gone || err != nil {
			t.Errorf("%s: %v, %v, want to wait", status, gone, err)
		}
	}
	f = fn(api.FunctionStatusActive, "v1", "the Service would not go")
	if gone, err := Gone(200, &f); gone || err == nil || !strings.Contains(err.Error(), "the Service would not go") {
		t.Errorf("Active after a delete: %v, %v", gone, err)
	}
}
