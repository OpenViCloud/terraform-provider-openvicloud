package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func secretConfig(url, name, value string) string {
	return fmt.Sprintf(`
provider "openvicloud" {
  api_url = %q
  token   = "ovc_unit_test"
}

resource "openvicloud_function_secret" "s" {
  name  = %q
  value = %q
}
`, url, name, value)
}

func secretIsSensitive() resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectSensitiveValue("openvicloud_function_secret.s", tfjsonpath.New("value")),
	}}
}

func checkFake(check func() error) resource.TestCheckFunc {
	return func(_ *terraform.State) error { return check() }
}

// titan-ops features/ovc-function/design.md#function-secrets: the value goes to the API at create with an
// Idempotency-Key, a changed value adds a version in place (never a new secret), the plan never shows the value, and
// destroy deletes the secret.
func TestFunctionSecret_CreateThenAChangedValueAddsAVersionInPlace_ThenDestroy(t *testing.T) {
	f := newFakeFunctionApi(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(_ *terraform.State) error {
			if len(f.secretValues("DB_PASSWORD")) != 0 {
				return fmt.Errorf("the secret was not deleted")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config:           secretConfig(f.server.URL, "DB_PASSWORD", "first-value"),
				ConfigPlanChecks: secretIsSensitive(),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function_secret.s", "id", "DB_PASSWORD"),
					resource.TestCheckResourceAttr("openvicloud_function_secret.s", "version", "1"),
					checkFake(func() error {
						if len(f.secretCreates) != 1 || f.secretCreates[0]["name"] != "DB_PASSWORD" || f.secretCreates[0]["value"] != "first-value" {
							return fmt.Errorf("creates = %v", f.secretCreates)
						}
						if len(f.secretKeys) != 1 || f.secretKeys[0] == "" {
							return fmt.Errorf("no Idempotency-Key on the create: %v", f.secretKeys)
						}
						return nil
					}),
				),
			},
			{
				Config: secretConfig(f.server.URL, "DB_PASSWORD", "second-value"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectSensitiveValue("openvicloud_function_secret.s", tfjsonpath.New("value")),
					plancheck.ExpectResourceAction("openvicloud_function_secret.s", plancheck.ResourceActionUpdate),
					plancheck.ExpectUnknownValue("openvicloud_function_secret.s", tfjsonpath.New("version")),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function_secret.s", "version", "2"),
					checkFake(func() error {
						if len(f.secretCreates) != 1 || len(f.secretVersions) != 1 || f.secretVersions[0]["value"] != "second-value" {
							return fmt.Errorf("creates = %v, versions = %v", f.secretCreates, f.secretVersions)
						}
						if len(f.secretKeys) != 2 || f.secretKeys[1] == "" || f.secretKeys[0] == f.secretKeys[1] {
							return fmt.Errorf("every write needs its own Idempotency-Key: %v", f.secretKeys)
						}
						return nil
					}),
				),
			},
			{
				// Nothing changed: no plan, and no write reaches the API.
				Config:           secretConfig(f.server.URL, "DB_PASSWORD", "second-value"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				Check: checkFake(func() error {
					if len(f.secretCreates) != 1 || len(f.secretVersions) != 1 {
						return fmt.Errorf("an unchanged secret wrote: creates = %v, versions = %v", f.secretCreates, f.secretVersions)
					}
					return nil
				}),
			},
		},
	})
}

func TestFunctionSecret_ANewName_ReplacesTheSecret(t *testing.T) {
	f := newFakeFunctionApi(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: secretConfig(f.server.URL, "OLD_NAME", "v")},
			{
				Config: secretConfig(f.server.URL, "NEW_NAME", "v"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("openvicloud_function_secret.s", plancheck.ResourceActionReplace),
				}},
				Check: checkFake(func() error {
					if len(f.secretValues("OLD_NAME")) != 0 || len(f.secretValues("NEW_NAME")) != 1 {
						return fmt.Errorf("old %v, new %v", f.secretValues("OLD_NAME"), f.secretValues("NEW_NAME"))
					}
					return nil
				}),
			},
		},
	})
}

// A secret that is no longer in the API's list is gone: the plan creates it again (read-desired).
func TestFunctionSecret_NoLongerInTheList_IsRecreated(t *testing.T) {
	f := newFakeFunctionApi(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: secretConfig(f.server.URL, "DB_PASSWORD", "v")},
			{
				PreConfig: func() {
					f.mu.Lock()
					delete(f.secrets, "DB_PASSWORD")
					f.mu.Unlock()
				},
				Config: secretConfig(f.server.URL, "DB_PASSWORD", "v"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("openvicloud_function_secret.s", plancheck.ResourceActionCreate),
				}},
				Check: checkFake(func() error {
					if len(f.secretCreates) != 2 {
						return fmt.Errorf("creates = %v", f.secretCreates)
					}
					return nil
				}),
			},
		},
	})
}

// The API refuses to delete a secret a running or deploying version still uses (409 FUNCTION_SECRET_IN_USE): the error
// carries the API's title, which names the functions.
func TestFunctionSecret_DeleteWhileInUse_FailsWithTheApisTitle(t *testing.T) {
	f := newFakeFunctionApi(t)
	config := secretConfig(f.server.URL, "DB_PASSWORD", "v")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					f.mu.Lock()
					f.secretUse["DB_PASSWORD"] = "Secret DB_PASSWORD is used by function checkout."
					f.mu.Unlock()
				},
				Config:      config,
				Destroy:     true,
				ExpectError: regexp.MustCompile(`(?s)The function secret is still in use.*FUNCTION_SECRET_IN_USE.*used by function\s+checkout`),
			},
			{
				// Let the final destroy through.
				PreConfig: func() {
					f.mu.Lock()
					delete(f.secretUse, "DB_PASSWORD")
					f.mu.Unlock()
				},
				Config: config,
			},
		},
	})
}

// The API counts the value in bytes of UTF-8 (1 to 4096): 2000 characters of three bytes are 6000 bytes and refused.
func TestFunctionSecret_ValueOutsideOneTo4096Bytes_IsRefusedAtPlan_BeforeAnyRequest(t *testing.T) {
	f := newFakeFunctionApi(t)
	for name, value := range map[string]string{
		"empty": "", "4097 bytes": strings.Repeat("a", 4097), "2000 characters of 3 bytes": strings.Repeat("ả", 2000),
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{{
					Config: secretConfig(f.server.URL, "DB_PASSWORD", value), PlanOnly: true,
					ExpectError: regexp.MustCompile(`(?s)Invalid secret value.*(at least 1 byte|at most 4096 bytes)`),
				}},
			})
		})
	}
	if f.requestCount() != 0 {
		t.Fatalf("a request reached the API: %v", f.requests)
	}
}

func TestFunctionSecret_Of4096Bytes_PassesThePlan(t *testing.T) {
	f := newFakeFunctionApi(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: secretConfig(f.server.URL, "DB_PASSWORD", strings.Repeat("a", 4096)), PlanOnly: true, ExpectNonEmptyPlan: true,
		}},
	})
}

// The API never returns a value, so a secret with no value in state (imported) only records the configured one:
// nothing is written, the secret keeps its versions (read-desired).
func TestFunctionSecret_Imported_IsRecordedInPlace_NotReplaced(t *testing.T) {
	f := newFakeFunctionApi(t)
	f.secrets["DB_PASSWORD"] = &fakeSecret{values: []string{"a", "b", "c"}}
	config := `
import {
  to = openvicloud_function_secret.s
  id = "DB_PASSWORD"
}
` + secretConfig(f.server.URL, "DB_PASSWORD", "whatever-it-is")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: config,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction("openvicloud_function_secret.s", plancheck.ResourceActionUpdate),
			}},
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("openvicloud_function_secret.s", "version", "3"),
				checkFake(func() error {
					if f.writes() != 0 {
						return fmt.Errorf("the import wrote to the API: %v", f.requests)
					}
					return nil
				}),
			),
		}},
	})
}
