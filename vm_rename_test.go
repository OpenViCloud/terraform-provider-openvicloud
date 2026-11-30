package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The spec's PATCH /v1/tenant/vms/{id} body is UpdateVmBody (name and stopTimeoutSeconds, both nullable): a rename
// sends the name and a null stop time, which the provider does not manage, so the VM keeps the one it has.
func TestVmRename_SendsTheNameAndANullStopTimeout_InPlace(t *testing.T) {
	var mu sync.Mutex
	var patches []map[string]any
	vms := map[string]map[string]any{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/tenant/vms", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		vms["vm-1"] = body
		mu.Unlock()
		writeJson(w, http.StatusAccepted, map[string]string{"vmId": "vm-1"})
	})
	mux.HandleFunc("GET /v1/tenant/vms/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body, ok := vms[r.PathValue("id")]
		mu.Unlock()
		if !ok {
			problem(w, http.StatusNotFound, "VM_NOT_FOUND", "VM not found.")
			return
		}
		writeJson(w, http.StatusOK, map[string]any{"id": "vm-1", "name": body["name"], "clusterId": body["clusterId"], "networkId": body["networkId"],
			"templateId": body["templateId"], "vmOfferingId": body["vmOfferingId"], "diskSizeGb": 10, "status": "Running"})
	})
	mux.HandleFunc("PATCH /v1/tenant/vms/{id}", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		patches = append(patches, body)
		vms[r.PathValue("id")]["name"] = body["name"]
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /v1/tenant/vms/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		delete(vms, r.PathValue("id"))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	config := func(name string) string {
		return fmt.Sprintf(`
provider "openvicloud" {
  api_url = %q
  token   = "ovc_unit_test"
}

resource "openvicloud_vm" "v" {
  name           = %q
  cluster_id     = "local"
  network_id     = "9a1d0000-0000-4000-8000-000000000001"
  template_id    = "tpl-ubuntu"
  vm_offering_id = "s"
}
`, server.URL, name)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config("web")},
			{
				Config: config("web-2"),
				Check: func(_ *terraform.State) error {
					mu.Lock()
					defer mu.Unlock()
					if len(patches) != 1 || patches[0]["name"] != "web-2" {
						return fmt.Errorf("patches = %v", patches)
					}
					if value, present := patches[0]["stopTimeoutSeconds"]; !present || value != nil {
						return fmt.Errorf("stopTimeoutSeconds = %v (present %v), want null", value, present)
					}
					return nil
				},
			},
		},
	})
}
