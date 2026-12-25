package main

// Acceptance test of openvicloud_function_hostname against a real OpenViCloud API with a function cluster. Same setup
// as acceptance_function_test.go, plus OPENVICLOUD_ACC_HOSTNAME_DOMAIN: the test adds tfacc-<random>.<that domain>.
// Where the worker reaches Cloudflare (prd) the add registers a real custom hostname, so the test runs only where an
// operator names a domain for it.

import (
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const hostnameDomainVariable = "OPENVICLOUD_ACC_HOSTNAME_DOMAIN"

// accHostname is a new hostname under the domain the operator named; without one the test is skipped, not failed.
func accHostname(t *testing.T) string {
	domain := os.Getenv(hostnameDomainVariable)
	if domain == "" {
		t.Skip(hostnameDomainVariable + " is not set: no domain to add test hostnames under")
	}
	return "tfacc-" + acctest.RandString(8) + "." + domain
}

func TestAccFunctionHostname_CreateImportDestroy(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1 (the runtime is read from the API before the test case starts)")
	}
	hostname := accHostname(t)
	preCheck(t)
	runtime := pythonRuntime(t)
	name := "tfacc-" + acctest.RandString(8)
	zip, hash := writeZip(t, "def handler(event, context):\n    return 'ok'\n")
	config := fmt.Sprintf(`
resource "openvicloud_function" "f" {
  name             = %q
  runtime          = %q
  handler          = "app.handler"
  filename         = %q
  source_code_hash = %q
}

resource "openvicloud_function_hostname" "h" {
  function_id = openvicloud_function.f.id
  hostname    = %q
}
`, name, runtime, zip, hash, hostname)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: factories,
		// The function's delete is refused while one of its hostnames is still being deleted, so a function gone means
		// its hostname went first.
		CheckDestroy: func(s *terraform.State) error { return functionLeftovers(t, name, "") },
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrSet(hostnameAddress, "id"),
					resource.TestCheckResourceAttr(hostnameAddress, "hostname", hostname),
					resource.TestMatchResourceAttr(hostnameAddress, "status", regexp.MustCompile(`^(WaitingForDns|WaitingForCertificate|Active)$`)),
				),
			},
			{
				ResourceName: hostnameAddress, ImportState: true, ImportStateVerify: true,
				// The status moves on by itself (WaitingForDns, then on with the CNAME): not a difference of the import.
				ImportStateVerifyIgnore: []string{"status"},
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					attributes := s.RootModule().Resources[hostnameAddress].Primary.Attributes
					return attributes["function_id"] + "/" + attributes["id"], nil
				},
			},
		},
	})
}
