package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const hostnameAddress = "openvicloud_function_hostname.h"

func hostnameConfig(url, functionId, hostname string) string {
	return fmt.Sprintf(`
provider "openvicloud" {
  api_url = %q
  token   = "ovc_unit_test"
}

resource "openvicloud_function_hostname" "h" {
  function_id = %q
  hostname    = %q
}
`, url, functionId, hostname)
}

func hostnameAction(a plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(hostnameAddress, a)}}
}

// newHostnameFake is a fake API with one deployed function, the only kind the API adds a hostname to.
func newHostnameFake(t *testing.T) (*fakeFunctionApi, string) {
	f := newFakeFunctionApi(t)
	return f, f.seedFunction("hello", map[string]any{"runtime": "python3.12", "handler": "app.handler"})
}

// titan-ops features/ovc-function/design.md#function-custom-domain: the add carries an Idempotency-Key, and the
// create waits until the hostname leaves Creating, not until it is Active, which needs the customer's CNAME first.
func TestFunctionHostname_Create_WaitsUntilItLeavesCreating_AndRecordsStatusAndCnameTarget(t *testing.T) {
	f, functionId := newHostnameFake(t)
	f.hostnameCreating = 2
	config := hostnameConfig(f.server.URL, functionId, "api.example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:           config,
				ConfigPlanChecks: hostnameAction(plancheck.ResourceActionCreate),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrSet(hostnameAddress, "id"),
					resource.TestCheckResourceAttr(hostnameAddress, "function_id", functionId),
					resource.TestCheckResourceAttr(hostnameAddress, "hostname", "api.example.com"),
					resource.TestCheckResourceAttr(hostnameAddress, "status", "WaitingForDns"),
					resource.TestCheckResourceAttr(hostnameAddress, "cname_target", fakeCnameTarget),
					checkFake(func() error {
						if len(f.hostnameAdds) != 1 || f.hostnameAdds[0]["hostname"] != "api.example.com" || len(f.hostnameAdds[0]) != 1 {
							return fmt.Errorf("adds = %v", f.hostnameAdds)
						}
						if f.hostnameKeys[0] == "" {
							return fmt.Errorf("no Idempotency-Key on the add")
						}
						return nil
					}),
				),
			},
			{
				// Nothing changed: no plan, and no write reaches the API.
				Config:           config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				Check: checkFake(func() error {
					if len(f.hostnameAdds) != 1 {
						return fmt.Errorf("an unchanged hostname was added again: %v", f.hostnameAdds)
					}
					return nil
				}),
			},
		},
	})
}

func TestFunctionHostname_AnAddThatGivesUp_IsAnErrorWithTheReason(t *testing.T) {
	f, functionId := newHostnameFake(t)
	f.hostnameFailure = "Cloudflare refused the custom hostname"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      hostnameConfig(f.server.URL, functionId, "api.example.com"),
			ExpectError: regexp.MustCompile(`(?s)Waiting for the function hostname failed.*it is Failed:\s+Cloudflare\s+refused\s+the\s+custom\s+hostname`),
		}},
	})
}

func TestFunctionHostname_AHostnameAnotherFunctionHolds_TheCodeAndTheTitleReachTheDiagnostic(t *testing.T) {
	f, functionId := newHostnameFake(t)
	other := f.seedFunction("other", map[string]any{"runtime": "python3.12", "handler": "app.handler"})
	f.seedHostname(other, "api.example.com", "Active")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      hostnameConfig(f.server.URL, functionId, "api.example.com"),
			ExpectError: regexp.MustCompile(`(?s)Adding the function hostname failed.*409 FUNCTION_HOSTNAME_TAKEN.*already\s+used`),
		}},
	})
}

// The API stores a hostname trimmed, in lower case and without a trailing dot, so another form would plan a change on
// every plan.
func TestFunctionHostname_UpperCaseOrATrailingDot_IsRefusedAtPlan_BeforeAnyRequest(t *testing.T) {
	for hostname, want := range map[string]string{"API.example.com": "lower case", "api.example.com.": "trailing dot"} {
		t.Run(hostname, func(t *testing.T) {
			f, functionId := newHostnameFake(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{{
					Config: hostnameConfig(f.server.URL, functionId, hostname), PlanOnly: true,
					ExpectError: regexp.MustCompile(`(?s)Invalid hostname.*` + strings.ReplaceAll(want, " ", `\s+`)),
				}},
			})
			if n := f.requestCount(); n != 0 {
				t.Fatalf("%d requests reached the API: %v", n, f.requests)
			}
		})
	}
}

func TestFunctionHostname_ANewHostnameOrFunction_ReplacesIt(t *testing.T) {
	f, functionId := newHostnameFake(t)
	other := f.seedFunction("other", map[string]any{"runtime": "python3.12", "handler": "app.handler"})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: hostnameConfig(f.server.URL, functionId, "api.example.com")},
			{
				Config:           hostnameConfig(f.server.URL, functionId, "www.example.com"),
				ConfigPlanChecks: hostnameAction(plancheck.ResourceActionReplace),
			},
			{
				Config:           hostnameConfig(f.server.URL, other, "www.example.com"),
				ConfigPlanChecks: hostnameAction(plancheck.ResourceActionReplace),
				Check: checkFake(func() error {
					f.mu.Lock()
					defer f.mu.Unlock()
					if len(f.hostnames) != 1 || len(f.hostnameAdds) != 3 || len(f.hostnameDeletes) != 2 {
						return fmt.Errorf("held = %d, adds = %v, deletes = %v", len(f.hostnames), f.hostnameAdds, f.hostnameDeletes)
					}
					for _, h := range f.hostnames {
						if h.function != other || h.hostname != "www.example.com" {
							return fmt.Errorf("held %s on %s", h.hostname, h.function)
						}
					}
					return nil
				}),
			},
		},
	})
}

// The API refuses to delete a hostname whose add is pending (an apply that was interrupted, an add from the portal):
// the destroy waits that out, deletes, then waits until the hostname has left the list.
func TestFunctionHostname_DestroyOfAHostnameStillCreating_WaitsBeforeItDeletes_ThenUntilItIsGone(t *testing.T) {
	f, functionId := newHostnameFake(t)
	f.hostnameDeleting = 2
	config := hostnameConfig(f.server.URL, functionId, "api.example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				// More lists than the refreshes of the destroy make: the delete itself has to wait some out.
				PreConfig: func() { f.stayCreating(5) },
				Config:    config,
				Destroy:   true,
				// The Check of a destroy step runs after the destroy; the CheckDestroy of the test case would not run
				// at all, as nothing is left to destroy after this step.
				Check: checkFake(func() error {
					f.mu.Lock()
					refused, deletes := f.hostnameRefused, len(f.hostnameDeletes)
					f.mu.Unlock()
					if refused != 0 || deletes != 1 {
						return fmt.Errorf("the destroy did not wait: %d refusals, %d deletes", refused, deletes)
					}
					if held := f.hostnameIds(); len(held) != 0 {
						return fmt.Errorf("the destroy did not wait until the hostname was gone: %v still listed", held)
					}
					return nil
				}),
			},
		},
	})
}

// A hostname deleted outside Terraform, or removed by OpenViCloud after 7 days without becoming Active, leaves the
// list: it leaves the state, and the next plan adds it again.
func TestFunctionHostname_GoneFromTheList_LeavesTheState_AndIsAddedAgain(t *testing.T) {
	f, functionId := newHostnameFake(t)
	config := hostnameConfig(f.server.URL, functionId, "api.example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					f.mu.Lock()
					clear(f.hostnames)
					f.mu.Unlock()
				},
				Config:           config,
				ConfigPlanChecks: hostnameAction(plancheck.ResourceActionCreate),
				Check: checkFake(func() error {
					if len(f.hostnameAdds) != 2 {
						return fmt.Errorf("adds = %v", f.hostnameAdds)
					}
					return nil
				}),
			},
		},
	})
}

func TestFunctionHostname_ImportsFromFunctionIdSlashHostnameId(t *testing.T) {
	f, functionId := newHostnameFake(t)
	config := hostnameConfig(f.server.URL, functionId, "api.example.com")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				Config: config, ResourceName: hostnameAddress, ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					attributes := s.RootModule().Resources[hostnameAddress].Primary.Attributes
					return attributes["function_id"] + "/" + attributes["id"], nil
				},
			},
			{
				Config: config, ResourceName: hostnameAddress, ImportState: true, ImportStateId: "no-function-id",
				ExpectError: regexp.MustCompile(`(?s)Invalid import id.*expected <function id>/<hostname id>`),
			},
		},
	})
}

// The acceptance test adds a real custom hostname where the worker reaches Cloudflare, and the regression module
// runs every TestAcc there: without a domain named for it, it skips before any request.
func TestAcceptanceHostname_SkipsWithoutADomain_OtherwiseIsARandomLabelUnderIt(t *testing.T) {
	cases := map[string]struct {
		domain  string
		skipped bool
	}{
		"no domain": {"", true},
		"a domain":  {"tfacc.example.com", false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv(hostnameDomainVariable, c.domain)
			var skipped bool
			var got string
			// t.Skip ends the goroutine of its test, so the verdict is read from a deferred call of a subtest.
			passed := t.Run("accHostname", func(t *testing.T) {
				defer func() { skipped = t.Skipped() }()
				got = accHostname(t)
			})
			if !passed || skipped != c.skipped {
				t.Fatalf("passed = %v, skipped = %v", passed, skipped)
			}
			if !c.skipped && !regexp.MustCompile(`^tfacc-[a-z0-9]{8}\.tfacc\.example\.com$`).MatchString(got) {
				t.Fatalf("hostname = %q", got)
			}
		})
	}
}
