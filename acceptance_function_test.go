package main

// Acceptance test of openvicloud_function and openvicloud_function_secret against a real OpenViCloud API that has a
// function cluster (the dev cluster; prd has none). Same setup as acceptance_test.go. The function and the secret are
// named tfacc-<random> / TFACC_<random> and checked gone at the end.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// pythonRuntime is the first Python runtime the API lists. An OpenViCloud with no function cluster (prd) or with no
// Python runtime cannot run this test: it is skipped there, not failed.
func pythonRuntime(t *testing.T) string {
	client := oracle(t)
	clusters, err := client.TitanInfrastructureEndpointsCatalogListFunctionClustersEndpointWithResponse(context.Background())
	if err != nil || clusters.JSON200 == nil {
		t.Fatalf("listing the function clusters: %v", err)
	}
	if len(*clusters.JSON200) == 0 {
		t.Skip("this OpenViCloud has no function cluster (GET /v1/function-clusters is empty): nothing to deploy a function to")
	}
	response, err := client.TitanInfrastructureEndpointsCatalogListFunctionRuntimesEndpointWithResponse(context.Background())
	if err != nil || response.JSON200 == nil {
		t.Fatalf("listing the function runtimes: %v", err)
	}
	for _, runtime := range *response.JSON200 {
		if runtime.Name != nil && strings.HasPrefix(*runtime.Name, "python") {
			return *runtime.Name
		}
	}
	t.Skip("this OpenViCloud lists no Python runtime (GET /v1/function-runtimes)")
	return ""
}

func functionLeftovers(t *testing.T, name, secret string) error {
	client := oracle(t)
	functions, err := client.TitanInfrastructureEndpointsFunctionListFunctionsEndpointWithResponse(context.Background())
	if err != nil || functions.JSON200 == nil {
		return fmt.Errorf("listing functions: %v", err)
	}
	for _, f := range *functions.JSON200 {
		if f.Name != nil && *f.Name == name {
			return fmt.Errorf("function %s is still there", name)
		}
	}
	secrets, err := client.TitanInfrastructureEndpointsFunctionSecretListFunctionSecretsEndpointWithResponse(context.Background())
	if err != nil || secrets.JSON200 == nil {
		return fmt.Errorf("listing secrets: %v", err)
	}
	for _, s := range *secrets.JSON200 {
		if s.Name != nil && *s.Name == secret {
			return fmt.Errorf("secret %s is still there", secret)
		}
	}
	return nil
}

func functionAcceptanceConfig(runtime, name, secret, zip, hash, secretValue, logLevel string) string {
	return fmt.Sprintf(`
resource "openvicloud_function_secret" "s" {
  name  = %[4]q
  value = %[5]q
}

resource "openvicloud_function" "f" {
  name             = %[2]q
  runtime          = %[1]q
  handler          = "app.handler"
  filename         = %[6]q
  source_code_hash = %[7]q
  memory_mib       = 256
  min_instances    = 1
  max_instances    = 3
  environment      = { LOG_LEVEL = %[3]q }
  secret_environment = {
    DB_PASSWORD = {
      secret  = openvicloud_function_secret.s.name
      version = tostring(openvicloud_function_secret.s.version)
    }
  }
}
`, runtime, name, logLevel, secret, secretValue, zip, hash)
}

// A function and its secret: create (upload, deploy, wait until Active), a new zip and a rotated secret that deploy a
// second version in place, import, destroy.
func TestAccFunctionAndSecret_CreateUpdateInPlaceImportDestroy(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1 (the runtime is read from the API before the test case starts)")
	}
	preCheck(t)
	runtime := pythonRuntime(t)
	name := "tfacc-" + acctest.RandString(8)
	secret := "TFACC_" + acctest.RandString(8)
	code := "def handler(event, context):\n    return 'ok'\n"
	zip1, hash1 := writeZip(t, code)
	zip2, hash2 := writeZip(t, code+"# second\n")
	var functionId string
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             func(s *terraform.State) error { return functionLeftovers(t, name, secret) },
		Steps: []resource.TestStep{
			{
				Config: functionAcceptanceConfig(runtime, name, secret, zip1, hash1, "first-secret-value", "info"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function_secret.s", "version", "1"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "1"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "min_instances", "1"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "max_instances", "3"),
					resource.TestCheckResourceAttrSet("openvicloud_function.f", "id"),
					resource.TestCheckResourceAttrSet("openvicloud_function.f", "cluster_id"),
					func(s *terraform.State) error {
						functionId = s.RootModule().Resources["openvicloud_function.f"].Primary.ID
						return nil
					},
				),
			},
			{
				// A new zip and a rotated secret: the function pins the new secret version through the attribute, so
				// the one apply makes version 2 of the function, in place.
				Config: functionAcceptanceConfig(runtime, name, secret, zip2, hash2, "second-secret-value", "debug"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("openvicloud_function.f", plancheck.ResourceActionUpdate),
					plancheck.ExpectResourceAction("openvicloud_function_secret.s", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function_secret.s", "version", "2"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "2"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "min_instances", "1"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "max_instances", "3"),
					func(s *terraform.State) error {
						if got := s.RootModule().Resources["openvicloud_function.f"].Primary.ID; got != functionId {
							return fmt.Errorf("the function was replaced: %s, was %s", got, functionId)
						}
						return nil
					},
				),
			},
			{
				ResourceName: "openvicloud_function.f", ImportState: true, ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"filename", "source_code_hash"},
			},
			{
				ResourceName: "openvicloud_function_secret.s", ImportState: true, ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"value"},
			},
		},
	})
}
