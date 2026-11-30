// Package function is the openvicloud_function resource: a function of the tenant, its code, configuration and the
// version that runs. Every change of code or configuration is a new immutable version that the resource uploads and
// deploys (titan-ops features/ovc-function/design.md#function-versions); the resource is never replaced for it.
package function

import (
	"fmt"
	"net/http"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
)

func reason(f api.FunctionQueryResult) string {
	if f.RequestFailureReason == nil {
		return "the API gives no reason"
	}
	return *f.RequestFailureReason
}

// Deployed reports whether the deploy of versionId is done: the function is Active and runs that version. Deploying
// waits. Any other settled status with a failure reason means the deploy gave up (the function goes back to where it
// was, the reason is on it). A status word the provider does not know keeps it waiting: the API may add words without
// breaking /v1.
func Deployed(f api.FunctionQueryResult, versionId string) (bool, error) {
	if f.Status == nil {
		return false, nil
	}
	status := *f.Status
	switch status {
	case api.FunctionStatusDeploying:
		return false, nil
	case api.FunctionStatusDeleting, api.FunctionStatusDeleted:
		return false, fmt.Errorf("the function was deleted before its deploy finished")
	}
	if status == api.FunctionStatusActive && f.RunningVersionId != nil && *f.RunningVersionId == versionId {
		return true, nil
	}
	if f.RequestFailureReason != nil {
		return false, fmt.Errorf("the function was not deployed, it is %s: %s", status, *f.RequestFailureReason)
	}
	return false, nil
}

// Deployable reports whether the API takes a new deploy now: it refuses one while another deploy waits
// (INVALID_STATUS). A function that is going or gone cannot be deployed to; an unknown status word is waited out.
func Deployable(f api.FunctionQueryResult) (bool, error) {
	if f.Status == nil {
		return false, nil
	}
	switch *f.Status {
	case api.FunctionStatusActive, api.FunctionStatusInactive, api.FunctionStatusNotFound:
		return true, nil
	case api.FunctionStatusDeleting, api.FunctionStatusDeleted:
		return false, fmt.Errorf("the function is %s and cannot be deployed", *f.Status)
	}
	return false, nil
}

// Deletable reports whether the API takes a delete now: it refuses one while a deploy waits. A delete already in
// progress is repeated; an unknown status word is waited out.
func Deletable(f api.FunctionQueryResult) bool {
	if f.Status == nil {
		return false
	}
	switch *f.Status {
	case api.FunctionStatusActive, api.FunctionStatusInactive, api.FunctionStatusNotFound,
		api.FunctionStatusDeleting, api.FunctionStatusDeleted:
		return true
	}
	return false
}

// Gone reports whether a function is gone: 404, or the API answers with status Deleted. A delete that ends in a settled
// status did not go through; Deleting and a status word the provider does not know are waited out.
func Gone(code int, f *api.FunctionQueryResult) (bool, error) {
	if code == http.StatusNotFound {
		return true, nil
	}
	if f == nil || f.Status == nil {
		return false, nil
	}
	switch *f.Status {
	case api.FunctionStatusDeleted:
		return true, nil
	case api.FunctionStatusActive, api.FunctionStatusInactive, api.FunctionStatusNotFound:
		return false, fmt.Errorf("the function was not deleted, it is %s: %s", *f.Status, reason(*f))
	}
	return false, nil
}
