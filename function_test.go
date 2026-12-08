package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// tinyZip is a real zip of a one-file Python function.
func tinyZip(t testing.TB, body string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	file, err := archive.Create("app.py")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err = archive.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// writeZip writes a zip with this handler body to a new file and returns the path and the hash filebase64sha256 gives.
func writeZip(t testing.TB, body string) (path string, hash string) {
	t.Helper()
	content := tinyZip(t, body)
	path = filepath.Join(t.TempDir(), "function.zip")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	return path, base64.StdEncoding.EncodeToString(sum[:])
}

// functionCfg renders one openvicloud_function.f; extra is more attribute lines.
type functionCfg struct {
	name, cluster, runtime, handler, filename, hash, extra string
}

func newFunctionCfg(filename, hash string) functionCfg {
	return functionCfg{name: "hello", runtime: "python3.12", handler: "app.handler", filename: filename, hash: hash}
}

func (c functionCfg) render(url string) string {
	lines := []string{
		fmt.Sprintf("name = %q", c.name), fmt.Sprintf("runtime = %q", c.runtime), fmt.Sprintf("handler = %q", c.handler),
		fmt.Sprintf("filename = %q", c.filename),
	}
	if c.cluster != "" {
		lines = append(lines, fmt.Sprintf("cluster_id = %q", c.cluster))
	}
	if c.hash != "" {
		lines = append(lines, fmt.Sprintf("source_code_hash = %q", c.hash))
	}
	return fmt.Sprintf(`
provider "openvicloud" {
  api_url = %q
  token   = "ovc_unit_test"
}

resource "openvicloud_function" "f" {
  %s
  %s
}
`, url, strings.Join(lines, "\n  "), c.extra)
}

func action(a plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("openvicloud_function.f", a)}}
}

// titan-ops features/ovc-function/design.md#function-surfaces: the create makes the function, uploads the zip as a
// multipart version (config + code, Idempotency-Key), deploys that version and waits until the function is Active.
func TestFunction_Create_UploadsTheZipAsMultipart_Deploys_AndWaitsForActive(t *testing.T) {
	f := newFakeFunctionApi(t)
	f.secrets["DB_PASSWORD"] = &fakeSecret{values: []string{"a", "b"}}
	f.deployPolls = 1
	path, hash := writeZip(t, "def handler(event): return 'hello'")
	cfg := newFunctionCfg(path, hash)
	cfg.extra = `
  memory_mib      = 256
  timeout_seconds = 20
  min_instances   = 1
  max_instances   = 4
  schedule        = "*/5 * * * *"
  environment     = { LOG_LEVEL = "info" }
  secret_environment = {
    DB  = { secret = "DB_PASSWORD" }
    API = { secret = "DB_PASSWORD", version = "2" }
  }
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:           cfg.render(f.server.URL),
			ConfigPlanChecks: action(plancheck.ResourceActionCreate),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttrSet("openvicloud_function.f", "id"),
				resource.TestCheckResourceAttr("openvicloud_function.f", "cluster_id", "local-function"),
				resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "1"),
				resource.TestCheckResourceAttrSet("openvicloud_function.f", "url"),
				checkFake(func() error {
					if len(f.creates) != 1 || f.creates[0]["name"] != "hello" || f.creates[0]["clusterId"] != "local-function" {
						return fmt.Errorf("creates = %v (the only function cluster is the default)", f.creates)
					}
					if len(f.uploads) != 1 {
						return fmt.Errorf("uploads = %d", len(f.uploads))
					}
					up := f.uploads[0]
					if up.key == "" || up.contentType != "multipart/form-data" || up.configType != "application/json" {
						return fmt.Errorf("upload key %q, type %q, config type %q", up.key, up.contentType, up.configType)
					}
					want := map[string]any{
						"runtime": "python3.12", "handler": "app.handler", "memoryMiB": float64(256), "timeoutSeconds": float64(20),
						"minInstances": float64(1), "maxInstances": float64(4), "fromVersionId": nil, "cronTimeoutSeconds": nil,
						"schedule": "*/5 * * * *", "env": map[string]any{"LOG_LEVEL": "info"},
						// "latest" goes as the string, a pinned version as a number.
						"secrets": map[string]any{
							"DB":  map[string]any{"secret": "DB_PASSWORD", "version": "latest"},
							"API": map[string]any{"secret": "DB_PASSWORD", "version": float64(2)},
						},
					}
					if !reflect.DeepEqual(up.config, want) {
						return fmt.Errorf("config = %v, want %v", up.config, want)
					}
					if !bytes.Equal(up.code, tinyZip(t, "def handler(event): return 'hello'")) || up.codeName != "function.zip" {
						return fmt.Errorf("the code part is %d bytes named %q", len(up.code), up.codeName)
					}
					if len(f.deploys) != 1 || f.deploys[0] != "a0000000-0000-4000-8000-000000000001" {
						return fmt.Errorf("deploys = %v", f.deploys)
					}
					// One GET that said Deploying, one that said Active: the create waited.
					if f.getsAfterDeploy < 2 {
						return fmt.Errorf("the create did not wait for the function to be Active: %d GETs after the deploy", f.getsAfterDeploy)
					}
					return nil
				}),
			),
		}},
	})
}

// Apply twice with nothing changed: the plan is empty (the harness also checks that after every step) and no request
// that changes anything reaches the API, not even an upload of the same zip.
func TestFunction_ApplyTwiceWithTheSameZip_PlansNothing_AndWritesNothing(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	cfg.extra = `environment = { A = "1" }`
	var writes int
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: cfg.render(f.server.URL)},
			{
				PreConfig:        func() { writes = f.writes() },
				Config:           cfg.render(f.server.URL),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				Check: checkFake(func() error {
					if f.writes() != writes || len(f.uploads) != 1 || len(f.deploys) != 1 {
						return fmt.Errorf("a no-change apply wrote: %v", f.requests)
					}
					return nil
				}),
			},
		},
	})
}

// A new hash, or a change of any configuration a version carries, is a new version that is deployed: the function is
// updated in place (same id, same function), version_number goes up.
func TestFunction_AChangeThatMakesAVersion_UploadsAndDeploysItInPlace(t *testing.T) {
	changes := map[string]func(t *testing.T, c *functionCfg){
		"source_code_hash": func(t *testing.T, c *functionCfg) { c.filename, c.hash = writeZip(t, "v2") },
		"memory_mib":       func(t *testing.T, c *functionCfg) { c.extra = "memory_mib = 512" },
		"timeout_seconds":  func(t *testing.T, c *functionCfg) { c.extra = "timeout_seconds = 60" },
		"min_instances":    func(t *testing.T, c *functionCfg) { c.extra = "min_instances = 1" },
		"max_instances":    func(t *testing.T, c *functionCfg) { c.extra = "max_instances = 5" },
		"cron_timeout":     func(t *testing.T, c *functionCfg) { c.extra = "schedule = \"0 * * * *\"\n  cron_timeout_seconds = 120" },
		"handler":          func(t *testing.T, c *functionCfg) { c.handler = "app.other" },
		"runtime":          func(t *testing.T, c *functionCfg) { c.runtime = "python3.13" },
		"schedule":         func(t *testing.T, c *functionCfg) { c.extra = `schedule = "0 * * * *"` },
		"environment":      func(t *testing.T, c *functionCfg) { c.extra = `environment = { A = "2" }` },
		"secret_environment": func(t *testing.T, c *functionCfg) {
			c.extra = `secret_environment = { S = { secret = "DB_PASSWORD" } }`
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			f := newFakeFunctionApi(t)
			f.secrets["DB_PASSWORD"] = &fakeSecret{values: []string{"a"}}
			path, hash := writeZip(t, "v1")
			first := newFunctionCfg(path, hash)
			second := first
			change(t, &second)
			var id string
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{
					{
						Config: first.render(f.server.URL),
						Check: func(s *terraform.State) error {
							id = s.RootModule().Resources["openvicloud_function.f"].Primary.ID
							return nil
						},
					},
					{
						Config: second.render(f.server.URL),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction("openvicloud_function.f", plancheck.ResourceActionUpdate),
							plancheck.ExpectUnknownValue("openvicloud_function.f", tfjsonpath.New("version_number")),
						}},
						Check: resource.ComposeTestCheckFunc(
							resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "2"),
							func(s *terraform.State) error {
								if got := s.RootModule().Resources["openvicloud_function.f"].Primary.ID; got != id {
									return fmt.Errorf("the function was replaced: id %s, was %s", got, id)
								}
								return nil
							},
							checkFake(func() error {
								if len(f.creates) != 1 || len(f.deletes) != 0 || len(f.uploads) != 2 || len(f.deploys) != 2 {
									return fmt.Errorf("creates %d, deletes %d, uploads %d, deploys %d", len(f.creates), len(f.deletes), len(f.uploads), len(f.deploys))
								}
								if f.deploys[1] != "a0000000-0000-4000-8000-000000000002" {
									return fmt.Errorf("the second deploy is of %s, not of the second upload", f.deploys[1])
								}
								if name == "source_code_hash" && !bytes.Equal(f.uploads[1].code, tinyZip(t, "v2")) {
									return fmt.Errorf("the new version did not carry the new zip")
								}
								return nil
							}),
						),
					},
				},
			})
		})
	}
}

// The name of the file alone, with the same hash, does not change the code: the file name is only recorded.
func TestFunction_AChangedFilenameWithTheSameHash_IsRecordedWithoutANewVersion(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	other, _ := writeZip(t, "v1")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: newFunctionCfg(path, hash).render(f.server.URL)},
			{
				Config: newFunctionCfg(other, hash).render(f.server.URL),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("openvicloud_function.f", plancheck.ResourceActionUpdate),
					// No version is coming: the plan shows the number it has, not "known after apply".
					plancheck.ExpectKnownValue("openvicloud_function.f", tfjsonpath.New("version_number"), knownvalue.Int64Exact(1)),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "1"),
					checkFake(func() error {
						if len(f.uploads) != 1 || len(f.deploys) != 1 {
							return fmt.Errorf("uploads %d, deploys %d", len(f.uploads), len(f.deploys))
						}
						return nil
					}),
				),
			},
		},
	})
}

func TestFunction_AChangedName_ReplacesTheFunction(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	first := newFunctionCfg(path, hash)
	second := first
	second.name = "goodbye"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: first.render(f.server.URL)},
			{
				Config:           second.render(f.server.URL),
				ConfigPlanChecks: action(plancheck.ResourceActionReplace),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "1"),
					checkFake(func() error {
						if len(f.creates) != 2 || len(f.deletes) != 1 || len(f.uploads) != 2 {
							return fmt.Errorf("creates %d, deletes %d, uploads %d", len(f.creates), len(f.deletes), len(f.uploads))
						}
						return nil
					}),
				),
			},
		},
	})
}

// A function the API now says is Deleted is gone: the plan creates it again
// (titan-ops features/terraform-provider/design.md#read-desired).
func TestFunction_TheApiSaysDeleted_IsRecreated(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: cfg.render(f.server.URL)},
			{
				PreConfig:        f.markDeleted,
				Config:           cfg.render(f.server.URL),
				ConfigPlanChecks: action(plancheck.ResourceActionCreate),
				Check: checkFake(func() error {
					if len(f.creates) != 2 {
						return fmt.Errorf("creates = %d", len(f.creates))
					}
					return nil
				}),
			},
		},
	})
}

// A zip that cannot be uploaded is refused before the first request: no function is left behind.
func TestFunction_ZipTooLargeOrMissing_FailsBeforeAnyRequest(t *testing.T) {
	large := filepath.Join(t.TempDir(), "large.zip")
	file, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err = file.Truncate(50<<20 + 1); err != nil { // a sparse file: one byte over the 50 MiB the API takes
		t.Fatal(err)
	}
	file.Close()
	cases := map[string]struct{ filename, pattern string }{
		"too large": {large, `52428801 bytes; the API takes a zip of at most 52428800 bytes`},
		"missing":   {filepath.Join(t.TempDir(), "nothing.zip"), `cannot read the code zip`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeFunctionApi(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{{
					Config:      newFunctionCfg(c.filename, "x").render(f.server.URL),
					ExpectError: regexp.MustCompile(`(?s)The code zip cannot be uploaded.*` + c.pattern),
				}},
			})
			if f.requestCount() != 0 {
				t.Fatalf("a request reached the API before the zip was checked: %v", f.requests)
			}
		})
	}
}

// Several function clusters and no cluster_id: the create stops and asks, before it makes a function.
func TestFunction_SeveralFunctionClustersAndNoClusterId_AsksForIt(t *testing.T) {
	f := newFakeFunctionApi(t)
	f.clusters = []string{"fn-a", "fn-b"}
	path, hash := writeZip(t, "v1")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:      newFunctionCfg(path, hash).render(f.server.URL),
				ExpectError: regexp.MustCompile(`(?s)there are 2 function clusters \(fn-a,\s+fn-b\):\s+set\s+cluster_id`),
			},
			{
				Config: func() string { c := newFunctionCfg(path, hash); c.cluster = "fn-b"; return c.render(f.server.URL) }(),
				Check: checkFake(func() error {
					if len(f.creates) != 1 || f.creates[0]["clusterId"] != "fn-b" {
						return fmt.Errorf("creates = %v", f.creates)
					}
					return nil
				}),
			},
		},
	})
}

// A deploy that gives up leaves the function where it was with the reason on it: the create fails with that reason.
func TestFunction_ADeployThatFails_IsAnErrorWithTheReason(t *testing.T) {
	f := newFakeFunctionApi(t)
	f.deployFailure = "revision hello-00001 is not Ready"
	path, hash := writeZip(t, "v1")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      newFunctionCfg(path, hash).render(f.server.URL),
			ExpectError: regexp.MustCompile(`(?s)Deploying the function failed.*the function was not deployed, it is\s+Inactive:\s+revision\s+hello-00001\s+is\s+not\s+Ready`),
		}},
	})
}

// Another version deployed from outside Terraform (the CLI, the portal) shows as a diff, and the apply deploys a new
// version with the configured values.
func TestFunction_AVersionDeployedFromOutside_IsPutBack(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	cfg.extra = "memory_mib = 256"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: cfg.render(f.server.URL)},
			{
				PreConfig: func() {
					for id := range f.functions {
						f.deployOutside(id, map[string]any{"runtime": "python3.12", "handler": "app.handler", "memoryMiB": float64(1024), "timeoutSeconds": float64(30), "minInstances": float64(3), "maxInstances": float64(8)})
					}
				},
				Config:           cfg.render(f.server.URL),
				ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function.f", "memory_mib", "256"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "min_instances", "0"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "max_instances", "10"),
					resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "3"),
				),
			},
		},
	})
}

// The API never returns the zip: an imported function only records the configured file and hash, it does not upload
// (titan-ops features/terraform-provider/design.md#read-desired). The configuration it does return is compared.
func TestFunction_Imported_IsRecordedInPlace_WithoutUploading(t *testing.T) {
	f := newFakeFunctionApi(t)
	id := f.seedFunction("hello", map[string]any{
		"runtime": "python3.12", "handler": "app.handler", "memoryMiB": float64(256), "timeoutSeconds": float64(30),
		"minInstances": float64(2), "maxInstances": float64(6), "env": map[string]any{"A": "1"},
	})
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	cfg.extra = "environment = { A = \"1\" }\n  min_instances = 2\n  max_instances = 6"
	config := fmt.Sprintf("import {\n  to = openvicloud_function.f\n  id = %q\n}\n", id) + cfg.render(f.server.URL)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:           config,
			ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("openvicloud_function.f", "id", id),
				resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "1"),
				resource.TestCheckResourceAttr("openvicloud_function.f", "min_instances", "2"),
				resource.TestCheckResourceAttr("openvicloud_function.f", "max_instances", "6"),
				checkFake(func() error {
					if len(f.uploads) != 0 || len(f.deploys) != 0 {
						return fmt.Errorf("the import uploaded: %d uploads, %d deploys", len(f.uploads), len(f.deploys))
					}
					return nil
				}),
			),
		}},
	})
}

// The memory a function gets when the configuration names none is the smallest size, 256 MiB (titan-ops
// features/catalog/design.md#function-sizes): the upload carries it, and the state holds it.
func TestFunction_WithNoMemory_UploadsTheDefaultSize256(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: cfg.render(f.server.URL),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("openvicloud_function.f", "memory_mib", "256"),
				checkFake(func() error {
					if len(f.uploads) != 1 || f.uploads[0].config["memoryMiB"] != float64(256) {
						return fmt.Errorf("the upload config = %v, want memoryMiB 256", f.uploads)
					}
					return nil
				}),
			),
		}},
	})
}

// A configuration that names neither number keeps no instance running and lets the function scale out to 10: the
// upload carries both, and the state holds them.
func TestFunction_WithNoInstances_UploadsMin0AndMax10(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: cfg.render(f.server.URL),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("openvicloud_function.f", "min_instances", "0"),
				resource.TestCheckResourceAttr("openvicloud_function.f", "max_instances", "10"),
				checkFake(func() error {
					if len(f.uploads) != 1 || f.uploads[0].config["minInstances"] != float64(0) || f.uploads[0].config["maxInstances"] != float64(10) {
						return fmt.Errorf("the upload config = %v, want minInstances 0 and maxInstances 10", f.uploads)
					}
					return nil
				}),
			),
		}},
	})
}

// A cron timeout goes in the upload config and is kept in the state; one the configuration leaves out is sent as none,
// and the state keeps none although the API answers the version's timeout: a plan after the apply is empty.
func TestFunction_ACronTimeout_IsSentWithTheVersion_AndOneLeftOutIsSentAsNone(t *testing.T) {
	for name, given := range map[string]struct {
		extra string
		sent  any
		state string
	}{
		"named":    {"timeout_seconds = 30\n  schedule = \"* * * * *\"\n  cron_timeout_seconds = 120", float64(120), "120"},
		"left out": {"timeout_seconds = 30\n  schedule = \"* * * * *\"", nil, ""},
	} {
		f := newFakeFunctionApi(t)
		path, hash := writeZip(t, "v1")
		cfg := newFunctionCfg(path, hash)
		cfg.extra = given.extra
		check := resource.TestCheckResourceAttr("openvicloud_function.f", "cron_timeout_seconds", given.state)
		if given.state == "" {
			check = resource.TestCheckNoResourceAttr("openvicloud_function.f", "cron_timeout_seconds")
		}
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps: []resource.TestStep{{
				Config: cfg.render(f.server.URL),
				Check: resource.ComposeTestCheckFunc(check, checkFake(func() error {
					if len(f.uploads) != 1 || f.uploads[0].config["cronTimeoutSeconds"] != given.sent {
						return fmt.Errorf("%s: the upload config = %v, want cronTimeoutSeconds %v", name, f.uploads, given.sent)
					}
					return nil
				})),
			}},
		})
	}
}

// An imported version whose cron timeout is not its timeout is recorded with it, and nothing is uploaded.
func TestFunction_Imported_ShowsACronTimeoutThatIsNotTheTimeout(t *testing.T) {
	f := newFakeFunctionApi(t)
	id := f.seedFunction("hello", map[string]any{
		"runtime": "python3.12", "handler": "app.handler", "memoryMiB": float64(256), "timeoutSeconds": float64(30),
		"schedule": "* * * * *", "cronTimeoutSeconds": float64(240),
	})
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	cfg.extra = "schedule = \"* * * * *\"\n  cron_timeout_seconds = 240"
	config := fmt.Sprintf("import {\n  to = openvicloud_function.f\n  id = %q\n}\n", id) + cfg.render(f.server.URL)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:           config,
			ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("openvicloud_function.f", "cron_timeout_seconds", "240"),
				checkFake(func() error {
					if len(f.uploads) != 0 {
						return fmt.Errorf("the import uploaded %d versions", len(f.uploads))
					}
					return nil
				}),
			),
		}},
	})
}

// The API caps the instances all of a tenant's functions keep running at 10 and refuses the deploy that would pass it with
// 422 FUNCTION_INSTANCE_QUOTA_EXCEEDED; the provider adds nothing to it: the code and the title reach the diagnostic.
func TestFunction_TheTenantsInstanceQuotaIsFull_TheCodeAndTheTitleReachTheDiagnostic(t *testing.T) {
	f := newFakeFunctionApi(t)
	f.quotaRefusedAt = "deploy"
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	cfg.extra = "min_instances = 9"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      cfg.render(f.server.URL),
			ExpectError: regexp.MustCompile(`(?s)FUNCTION_INSTANCE_QUOTA_EXCEEDED.*would\s+keep\s+11\s+instances\s+running;\s+the\s+most\s+is\s+10`),
		}},
	})
}

// A function made at 128 MiB, a size once and the default then, whose configuration names no memory is planned to the new
// default: an update in place that makes version 2 at 256 MiB, never a silent keep of 128 (the API no longer takes it).
func TestFunction_AFunctionAt128WithNoMemoryInItsConfig_IsPlannedToTheNewDefault(t *testing.T) {
	f := newFakeFunctionApi(t)
	id := f.seedFunction("hello", map[string]any{
		"runtime": "python3.12", "handler": "app.handler", "memoryMiB": float64(128), "timeoutSeconds": float64(30),
	})
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	config := fmt.Sprintf("import {\n  to = openvicloud_function.f\n  id = %q\n}\n", id) + cfg.render(f.server.URL)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:           config,
			ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("openvicloud_function.f", "memory_mib", "256"),
				resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "2"),
				checkFake(func() error {
					if len(f.uploads) != 1 || f.uploads[0].config["memoryMiB"] != float64(256) {
						return fmt.Errorf("uploads = %v, want one at memoryMiB 256", f.uploads)
					}
					return nil
				}),
			),
		}},
	})
}

// A function that pins `tostring(secret.version)` gets a new version when the secret's value rotates: the one apply
// adds the secret version and uploads and deploys the function version that names it.
func TestFunction_PinningTheSecretResourcesVersion_APlannedRotationMakesANewFunctionVersion(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	config := func(value string) string {
		cfg := newFunctionCfg(path, hash)
		cfg.extra = `secret_environment = { DB = { secret = openvicloud_function_secret.s.name, version = tostring(openvicloud_function_secret.s.version) } }`
		secret := fmt.Sprintf("resource \"openvicloud_function_secret\" \"s\" {\n  name  = \"DB_PASSWORD\"\n  value = %q\n}\n", value)
		return secret + cfg.render(f.server.URL)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config("one")},
			{
				Config: config("two"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("openvicloud_function.f", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "2"),
					checkFake(func() error {
						secrets := f.uploads[1].config["secrets"].(map[string]any)["DB"].(map[string]any)
						if len(f.uploads) != 2 || secrets["version"] != float64(2) {
							return fmt.Errorf("the second version names %v", secrets)
						}
						return nil
					}),
				),
			},
		},
	})
}

// A value the API would refuse is refused at plan, before any request (titan-ops features/ovc-function/design.md#function-surfaces
// lists the limits): not after a created function and an uploaded zip.
func TestFunction_ConfigTheApiWouldRefuse_FailsAtPlanWithoutAnyRequest(t *testing.T) {
	cases := map[string]struct {
		change  func(c *functionCfg)
		pattern string
	}{
		"memory between two sizes":                    {func(c *functionCfg) { c.extra = "memory_mib = 200" }, `(?s)memory_mib.*one\s+of`},
		"memory a multiple of 128 that is not a size": {func(c *functionCfg) { c.extra = "memory_mib = 384" }, `(?s)memory_mib.*one\s+of`},
		"memory above the largest size":               {func(c *functionCfg) { c.extra = "memory_mib = 4096" }, `(?s)memory_mib.*one\s+of`},
		"memory of the dropped 128 MiB size":          {func(c *functionCfg) { c.extra = "memory_mib = 128" }, `(?s)memory_mib.*one\s+of`},
		"timeout one below the least":                 {func(c *functionCfg) { c.extra = "timeout_seconds = 14" }, `(?s)timeout_seconds.*between\s+15\s+and\s+60`},
		"timeout of one second":                       {func(c *functionCfg) { c.extra = "timeout_seconds = 1" }, `(?s)timeout_seconds.*between\s+15\s+and\s+60`},
		"timeout above the most":                      {func(c *functionCfg) { c.extra = "timeout_seconds = 61" }, `(?s)timeout_seconds.*between\s+15\s+and\s+60`},
		"timeout of the old most":                     {func(c *functionCfg) { c.extra = "timeout_seconds = 300" }, `(?s)timeout_seconds.*between\s+15\s+and\s+60`},
		"cron timeout one below the least":            {func(c *functionCfg) { c.extra = "schedule = \"* * * * *\"\n  cron_timeout_seconds = 14" }, `(?s)cron_timeout_seconds.*between\s+15\s+and\s+300`},
		"cron timeout above the most":                 {func(c *functionCfg) { c.extra = "schedule = \"* * * * *\"\n  cron_timeout_seconds = 301" }, `(?s)cron_timeout_seconds.*between\s+15\s+and\s+300`},
		"cron timeout without a schedule":             {func(c *functionCfg) { c.extra = "cron_timeout_seconds = 120" }, `(?s)Invalid\s+cron_timeout_seconds.*needs\s+a\s+schedule`},
		"min_instances of 10":                         {func(c *functionCfg) { c.extra = "min_instances = 10" }, `(?s)min_instances.*between\s+0\s+and\s+9`},
		"min_instances below zero":                    {func(c *functionCfg) { c.extra = "min_instances = -1" }, `(?s)min_instances.*between\s+0\s+and\s+9`},
		"max_instances of 0":                          {func(c *functionCfg) { c.extra = "max_instances = 0" }, `(?s)max_instances.*between\s+1\s+and\s+10`},
		"max_instances of 11":                         {func(c *functionCfg) { c.extra = "max_instances = 11" }, `(?s)max_instances.*between\s+1\s+and\s+10`},
		"min_instances equal to max_instances":        {func(c *functionCfg) { c.extra = "min_instances = 3\n  max_instances = 3" }, `(?s)min_instances\s+\(3\)\s+must\s+be\s+below\s+max_instances\s+\(3\)`},
		"min_instances above max_instances":           {func(c *functionCfg) { c.extra = "min_instances = 5\n  max_instances = 2" }, `(?s)min_instances\s+\(5\)\s+must\s+be\s+below\s+max_instances\s+\(2\)`},
		"min_instances 9 and max_instances 9":         {func(c *functionCfg) { c.extra = "min_instances = 9\n  max_instances = 9" }, `(?s)min_instances\s+\(9\)\s+must\s+be\s+below\s+max_instances\s+\(9\)`},
		"handler without a dot":                       {func(c *functionCfg) { c.handler = "handler" }, `(?s)Invalid\s+handler`},
		"handler with an empty part":                  {func(c *functionCfg) { c.handler = "app..handler" }, `(?s)Invalid\s+handler`},
		"handler starting with a digit":               {func(c *functionCfg) { c.handler = "1app.handler" }, `(?s)Invalid\s+handler`},
		"handler too long":                            {func(c *functionCfg) { c.handler = "app." + strings.Repeat("h", 125) }, `(?s)at\s+most\s+128`},
		"schedule of four fields":                     {func(c *functionCfg) { c.extra = `schedule = "* * * *"` }, `(?s)Invalid\s+schedule`},
		"schedule of six fields":                      {func(c *functionCfg) { c.extra = `schedule = "0 * * * * *"` }, `(?s)Invalid\s+schedule`},
		"schedule of letters":                         {func(c *functionCfg) { c.extra = `schedule = "a b c d e"` }, `(?s)Invalid\s+schedule`},
		"minute 60":                                   {func(c *functionCfg) { c.extra = `schedule = "60 * * * *"` }, `(?s)Invalid\s+schedule`},
		"weekday 7":                                   {func(c *functionCfg) { c.extra = `schedule = "0 0 * * 7"` }, `(?s)Invalid\s+schedule`},
		"step 0":                                      {func(c *functionCfg) { c.extra = `schedule = "*/0 * * * *"` }, `(?s)Invalid\s+schedule`},
		"fields separated by a tab":                   {func(c *functionCfg) { c.extra = `schedule = "0\t0 * * *"` }, `(?s)Invalid\s+schedule`},
		"fields separated by two spaces":              {func(c *functionCfg) { c.extra = `schedule = "0  0 * * *"` }, `(?s)Invalid\s+schedule`},
		"a space around the schedule":                 {func(c *functionCfg) { c.extra = `schedule = " 0 0 * * *"` }, `(?s)Invalid\s+schedule`},
		"a name in both environments": {func(c *functionCfg) {
			c.extra = "environment = { DB = \"x\" }\n  secret_environment = { DB = { secret = \"S\" } }"
		}, `(?s)DB.*both\s+environment\s+and\s+secret_environment`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeFunctionApi(t)
			cfg := newFunctionCfg(filepath.Join(t.TempDir(), "nothing.zip"), "x")
			c.change(&cfg)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps:                    []resource.TestStep{{Config: cfg.render(f.server.URL), ExpectError: regexp.MustCompile(c.pattern)}},
			})
			if f.requestCount() != 0 {
				t.Fatalf("a request reached the API before the plan refused the config: %v", f.requests)
			}
		})
	}
}

// The limits are the API's, not stricter: the edges and a dotted path pass the plan.
func TestFunction_ConfigAtTheEdgesOfTheLimits_IsPlanned(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	cfg.handler = "pkg.sub.Handler_1"
	cfg.extra = "memory_mib = 2048\n  timeout_seconds = 15\n  schedule = \"0 */2 * * 1-5\"\n  environment = { A = \"1\" }\n  secret_environment = { B = { secret = \"S\" } }"
	f.secrets["S"] = &fakeSecret{values: []string{"a"}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps:                    []resource.TestStep{{Config: cfg.render(f.server.URL), PlanOnly: true, ExpectNonEmptyPlan: true}},
	})
	// min_instances must be below max_instances: the closest pairs and the widest pair pass.
	for _, extra := range []string{"min_instances = 0\n  max_instances = 1", "min_instances = 9\n  max_instances = 10", "min_instances = 0\n  max_instances = 10"} {
		pair := newFunctionCfg(path, hash)
		pair.extra = extra
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps:                    []resource.TestStep{{Config: pair.render(f.server.URL), PlanOnly: true, ExpectNonEmptyPlan: true}},
		})
	}
	// cron_timeout_seconds accepts both edges of 15 to 300 with a schedule.
	for _, edge := range []string{"15", "300"} {
		cron := newFunctionCfg(path, hash)
		cron.extra = "schedule = \"* * * * *\"\n  cron_timeout_seconds = " + edge
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps:                    []resource.TestStep{{Config: cron.render(f.server.URL), PlanOnly: true, ExpectNonEmptyPlan: true}},
		})
	}
	long := newFunctionCfg(path, hash)
	long.handler = "a." + strings.Repeat("h", 126)
	long.extra = "timeout_seconds = 60"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps:                    []resource.TestStep{{Config: long.render(f.server.URL), PlanOnly: true, ExpectNonEmptyPlan: true}},
	})
}

// An import only records (the docs say so) also for a function that has a secret_environment entry: the API resolved
// "latest" to a number, and the configured "latest" of the same secret is not a change.
func TestFunction_ImportedWithASecretEnvironment_IsRecordedWithoutANewVersion(t *testing.T) {
	f := newFakeFunctionApi(t)
	f.secrets["DB_PASSWORD"] = &fakeSecret{values: []string{"a", "b"}}
	id := f.seedFunction("hello", map[string]any{
		"runtime": "python3.12", "handler": "app.handler", "memoryMiB": float64(256), "timeoutSeconds": float64(30),
		"secrets": map[string]any{"DB": map[string]any{"secret": "DB_PASSWORD", "version": float64(2)}},
	})
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	cfg.extra = `secret_environment = { DB = { secret = "DB_PASSWORD" } }`
	config := fmt.Sprintf("import {\n  to = openvicloud_function.f\n  id = %q\n}\n", id) + cfg.render(f.server.URL)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:           config,
			ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "1"),
				resource.TestCheckResourceAttr("openvicloud_function.f", "secret_environment.DB.version", "latest"),
				checkFake(func() error {
					if len(f.uploads) != 0 || len(f.deploys) != 0 {
						return fmt.Errorf("the import uploaded: %d uploads, %d deploys", len(f.uploads), len(f.deploys))
					}
					return nil
				}),
			),
		}},
	})
}

// The API refuses a deploy while the function is Deploying (422 INVALID_STATUS): an update that meets such a function
// waits until it is settled and then deploys.
func TestFunction_UpdateOfAFunctionThatIsDeploying_WaitsBeforeItDeploys(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	first := newFunctionCfg(path, hash)
	second := first
	second.extra = "memory_mib = 512" // the default is 256: a change that makes a version
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: first.render(f.server.URL)},
			{
				PreConfig: func() { f.stayDeploying(2) },
				Config:    second.render(f.server.URL),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("openvicloud_function.f", "version_number", "2"),
					checkFake(func() error {
						if f.refusals() != 0 || len(f.deploys) != 2 {
							return fmt.Errorf("the update did not wait: %d refusals, %d deploys", f.refusals(), len(f.deploys))
						}
						// The provider holds the upload back: it polled the function while it was Deploying and sent
						// the version only after a poll that saw it settled.
						return f.waitedBefore("UPLOAD", 2)
					}),
				),
			},
		},
	})
}

// The same for a destroy: the delete of a function that is Deploying is refused, so the destroy waits first.
func TestFunction_DestroyOfAFunctionThatIsDeploying_WaitsBeforeItDeletes(t *testing.T) {
	f := newFakeFunctionApi(t)
	path, hash := writeZip(t, "v1")
	cfg := newFunctionCfg(path, hash)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if f.refusals() != 0 || len(f.deletes) != 1 {
				return fmt.Errorf("the destroy did not wait: %d refusals, %d deletes", f.refusals(), len(f.deletes))
			}
			return f.waitedBefore("DELETE", 2)
		},
		Steps: []resource.TestStep{
			{Config: cfg.render(f.server.URL)},
			{
				PreConfig: func() { f.stayDeploying(2) },
				Config:    cfg.render(f.server.URL),
				Destroy:   true,
			},
		},
	})
}

// The acceptance test of functions skips, not fails, where it cannot run: prd has no function cluster, and the regression
// module that runs every TestAcc there must not go red for it.
func TestPythonRuntime_SkipsWithoutAFunctionClusterOrAPythonRuntime(t *testing.T) {
	cases := map[string]struct {
		clusters, runtimes []string
		skipped            bool
		want               string
	}{
		"no function cluster":  {nil, []string{"python3.15"}, true, ""},
		"no Python runtime":    {[]string{"fn"}, []string{"go1.25", "node24"}, true, ""},
		"a cluster and Python": {[]string{"fn"}, []string{"go1.25", "python3.15"}, false, "python3.15"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeFunctionApi(t)
			f.clusters, f.runtimes = c.clusters, c.runtimes
			t.Setenv("OPENVICLOUD_API_URL", f.server.URL)
			t.Setenv("OPENVICLOUD_TOKEN", "ovc_unit_test")
			var skipped bool
			var got string
			// t.Skip ends the goroutine of its test, so the verdict is read from a deferred call of a subtest.
			passed := t.Run("pythonRuntime", func(t *testing.T) {
				defer func() { skipped = t.Skipped() }()
				got = pythonRuntime(t)
			})
			if !passed || skipped != c.skipped || got != c.want {
				t.Fatalf("passed = %v, skipped = %v, runtime = %q", passed, skipped, got)
			}
		})
	}
}
