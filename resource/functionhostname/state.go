// Package functionhostname is the openvicloud_function_hostname resource: a hostname of the customer's own that
// serves a function (titan-ops features/ovc-function/design.md#function-custom-domain). A hostname cannot change
// in place; the API has no GET for one hostname, only the list of its function.
package functionhostname

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
)

// Find returns the hostname with id in the list of its function, or nil: a deleted hostname leaves the list.
func Find(hostnames []api.FunctionHostnameQueryResult, id string) *api.FunctionHostnameQueryResult {
	for i := range hostnames {
		if hostnames[i].Id != nil && *hostnames[i].Id == id {
			return &hostnames[i]
		}
	}
	return nil
}

// Created reports whether an add is done: the hostname has left Creating. Active needs the customer's CNAME, which may
// come days later, so WaitingForDns and WaitingForCertificate are done too, and so is Unknown (the add went through but
// its state was not read). A reason fails the add whatever the status; Failed, NotFound, Deleting and Deleted, which
// only follow an add that ended, fail it; Creating and a status word the provider does not know keep it waiting.
func Created(hostname api.FunctionHostnameQueryResult) (bool, error) {
	if hostname.Status == nil {
		return false, nil
	}
	if hostname.RequestFailureReason != nil {
		return false, fmt.Errorf("the hostname was not added, it is %s: %s", *hostname.Status, *hostname.RequestFailureReason)
	}
	switch *hostname.Status {
	case api.FunctionHostnameStatusWaitingForDns, api.FunctionHostnameStatusWaitingForCertificate,
		api.FunctionHostnameStatusActive, api.FunctionHostnameStatusUnknown:
		return true, nil
	case api.FunctionHostnameStatusFailed, api.FunctionHostnameStatusNotFound:
		return false, fmt.Errorf("the hostname was not added, it is %s", *hostname.Status)
	case api.FunctionHostnameStatusDeleting, api.FunctionHostnameStatusDeleted:
		return false, fmt.Errorf("the hostname is %s: a delete followed its add", *hostname.Status)
	}
	return false, nil
}

// Gone reports whether a hostname is gone: no longer in the list, or Deleted. A delete that gave up leaves the
// hostname in another status with the reason set; Deleting, and Creating, are waited out.
func Gone(hostname *api.FunctionHostnameQueryResult) (bool, error) {
	if hostname == nil {
		return true, nil
	}
	if hostname.Status == nil {
		return false, nil
	}
	if *hostname.Status == api.FunctionHostnameStatusDeleted {
		return true, nil
	}
	refused := *hostname.Status != api.FunctionHostnameStatusDeleting && *hostname.Status != api.FunctionHostnameStatusCreating &&
		hostname.RequestFailureReason != nil
	if refused {
		return false, fmt.Errorf("the hostname was not deleted, it is %s: %s", *hostname.Status, *hostname.RequestFailureReason)
	}
	return false, nil
}

// Deletable reports whether the API takes a delete now: it refuses one while the add is pending. A pending delete is
// repeated; a hostname no longer listed needs no wait.
func Deletable(hostname *api.FunctionHostnameQueryResult) bool {
	return hostname == nil || hostname.Status == nil || *hostname.Status != api.FunctionHostnameStatusCreating
}

// SplitImportId reads the import id <function id>/<hostname id>.
func SplitImportId(id string) (function string, hostname string, ok bool) {
	parts := strings.Split(id, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// CheckHostname refuses the forms the API accepts but stores otherwise (trimmed, lower case, no trailing dot): written
// so, the hostname would differ from the stored one on every plan. The rest of the rule is the API's. It returns the
// problem, or "".
func CheckHostname(hostname string) string {
	stored := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	if strings.TrimSpace(hostname) != hostname {
		return fmt.Sprintf("write the hostname without a space around it, %q: OpenViCloud stores it trimmed", stored)
	}
	if strings.IndexFunc(hostname, unicode.IsUpper) >= 0 {
		return fmt.Sprintf("write the hostname in lower case, %q: OpenViCloud stores it in lower case without a trailing dot", stored)
	}
	if strings.HasSuffix(hostname, ".") {
		return fmt.Sprintf("write the hostname without the trailing dot, %q: OpenViCloud stores it without one", stored)
	}
	return ""
}
