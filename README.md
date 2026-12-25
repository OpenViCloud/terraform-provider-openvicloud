# Terraform provider for OpenViCloud

Manage the resources of your OpenViCloud tenant from Terraform or OpenTofu, with an API token you create on the
OpenViCloud portal (API tokens page).

> Published to the [Terraform Registry](https://registry.terraform.io/providers/openvicloud/openvicloud/latest). The OpenTofu
> registry has not accepted it yet; until it does, OpenTofu users can build it locally (below).

## What it manages today

| Kind | Name |
|---|---|
| Data source | `openvicloud_clusters`, `openvicloud_templates`, `openvicloud_vm_offerings`, `openvicloud_volume_offerings` |
| Resource | `openvicloud_network`, `openvicloud_firewall_rule`, `openvicloud_ssh_key`, `openvicloud_vm`, `openvicloud_volume`, `openvicloud_volume_attachment`, `openvicloud_load_balancer`, `openvicloud_function_secret`, `openvicloud_function`, `openvicloud_function_hostname` |

```hcl
terraform {
  required_providers {
    openvicloud = { source = "openvicloud/openvicloud" }
  }
}

provider "openvicloud" {} # reads OPENVICLOUD_TOKEN, and OPENVICLOUD_API_URL when set

resource "openvicloud_network" "web" {
  name    = "web"
  cluster_id = "singapore01"
}

resource "openvicloud_firewall_rule" "ssh" {
  network_id = openvicloud_network.web.id
  direction  = "Ingress"
  protocol   = "TCP"
  start_port = 22
  end_port   = 22
  cidr       = "0.0.0.0/0"
}

data "openvicloud_templates" "here" { cluster_id = "singapore01" }

resource "openvicloud_ssh_key" "me" {
  name       = "me"
  public_key = file("~/.ssh/id_ed25519.pub")
}

resource "openvicloud_vm" "web" {
  name           = "web-1"
  cluster_id        = "singapore01"
  network_id     = openvicloud_network.web.id
  template_id    = data.openvicloud_templates.here.templates[0].id
  vm_offering_id = "s"
  ssh_key_ids    = [openvicloud_ssh_key.me.id]
}

resource "openvicloud_volume" "data" {
  name               = "data"
  cluster_id            = "singapore01"
  volume_offering_id = "standard"
  size_gb            = 20
}

resource "openvicloud_volume_attachment" "data" {
  volume_id = openvicloud_volume.data.id
  vm_id     = openvicloud_vm.web.id
}
```

Creates and deletes wait until OpenViCloud has finished them on the cloud, which can take a couple of minutes; a VM
is created when it is Running or Ready.

Terraform declares what exists, not whether a VM is on: stop and start a VM with the `openvicloud` CLI or the
portal, and Terraform leaves it as it is. Only a VM's name changes in place; any other change replaces the VM, apart
from values the API never returns, which an import (`ssh_key_ids`, `console_password`) or a provider upgrade
(`console_password`) only records in state.

`console_password` is deprecated and will be removed in a later version: the console in the portal asks for no
password. It still sets the password of user `ubuntu` in the VM; set it from a sensitive variable, never in a `.tf`
file. A VM whose state holds none yet (imported, or created by a provider version without this attribute) only
records it on the next apply and keeps the password it has: `terraform apply -replace` sets a new one.
Upgrading to a version with `console_password` from one without it plans one in-place update per VM, never a
replacement.

A load balancer (on a network with `enable_public_ipv6 = true`) changes its name, listeners and backend VMs in place
and keeps its VIP. OpenViCloud refuses to delete a VM a load balancer still sends to, so to replace such a VM, first
remove it from `backend_vm_ids` and apply, then make the change that replaces it.

```hcl
resource "openvicloud_load_balancer" "web" {
  name           = "web"
  network_id     = openvicloud_network.web.id
  listener       = [{ protocol = "TCP", port = 80, target_port = 8080 }]
  backend_vm_ids = [openvicloud_vm.web.id]
}
```

A function (on a tenant with a function cluster) is a zip of code plus its configuration. Every change of the zip
(`source_code_hash`) or of `runtime`, `handler`, `memory_mib`, `timeout_seconds`, `cron_timeout_seconds`, `min_instances`,
`max_instances`, `schedule`, `environment` or `secret_environment` uploads a new immutable version and deploys it, in place: the function
keeps its id and URL, and `version_number` goes up. Only `name` and `cluster_id` replace it. `min_instances` (default 0)
is the number of instances that stay running even when nothing calls the function, and they are billed like any running
instance; `max_instances` (default 10) caps the scale-out. `min_instances` must be below `max_instances`, and the
`min_instances` of the tenant's functions together are at most 10. Create and update wait until the new version runs;
a zip is at most 50 MiB and is checked before any request. Set `source_code_hash = filebase64sha256(filename)` (or
`data.archive_file.<name>.output_base64sha256`): without it a changed zip goes unnoticed. The function's access key is
not managed here.

A secret's value is sent once and never read back; Terraform keeps it in state like other sensitive values. A changed
value adds a version to the secret in place. A function names a secret with `version = "latest"` (pinned when its
version is uploaded) or a number, so a rotated secret reaches a running function only with a new function version: set
`version = tostring(openvicloud_function_secret.db.version)` to have the rotation plan one. Destroying a secret a
running function still uses fails with `FUNCTION_SECRET_IN_USE`.

A function hostname is a hostname of your own that serves a function: point it with a CNAME record at
`cname_target`. The function must have been deployed, and a tenant has at most 5 hostnames. Create waits until
OpenViCloud has added it (`status` no longer `Creating`), not until it is `Active`, which needs that record. Every
change replaces it, and so does replacing its function. A hostname deleted outside Terraform, or removed by
OpenViCloud because it did not become `Active` within 7 days, leaves the state, and the next plan adds it again.

```hcl
resource "openvicloud_function_secret" "db" {
  name  = "DB_PASSWORD"
  value = var.db_password # a sensitive variable
}

resource "openvicloud_function" "hello" {
  name             = "hello"
  runtime          = "python3.15"
  handler          = "app.handler"
  filename         = "hello.zip"
  source_code_hash = filebase64sha256("hello.zip")
  environment      = { LOG_LEVEL = "info" }
  secret_environment = {
    DB_PASSWORD = {
      secret  = openvicloud_function_secret.db.name
      version = tostring(openvicloud_function_secret.db.version)
    }
  }
}
```

## Develop

- `go test ./...`: unit tests.
- `TF_ACC=1 go test -run TestAcc -timeout 30m .`: acceptance tests against a real OpenViCloud API; set
  `OPENVICLOUD_API_URL` and `OPENVICLOUD_TOKEN` (and `OPENVICLOUD_TEST_CLUSTER`, default `local`). They create and
  destroy resources named `tfacc-<random>`. The function hostname test runs only with `OPENVICLOUD_ACC_HOSTNAME_DOMAIN`
  set to a domain to add `tfacc-<random>.<domain>` under: where the worker reaches Cloudflare, the hostname is real.
- `scripts/sync-spec.sh <commit>`: copy the API contract from a commit of OpenViCloud/titan-control-plane and regenerate the client;
  `api/SOURCE` records the commit.
- `go tool tfplugindocs generate --provider-name openvicloud`: regenerate the registry pages in `docs/` from the
  schema descriptions and `examples/`; CI fails when they are out of date.
- Release: a tag `vX.Y.Z` runs `.github/workflows/release.yml`, which waits for approval in the GitHub environment
  `release` (its reviewer approves), then builds the zips with goreleaser and signs `SHA256SUMS` with the OpenViCloud
  release key (fingerprint `BB74B8ECF2BAA2321296E3BA62009A5A7C779F46`). Only admins can create, move or delete `v*`
  tags.
- Use a local build: `go build -o <dir>/terraform-provider-openvicloud .` and a CLI configuration with
  `provider_installation { dev_overrides { "openvicloud/openvicloud" = "<dir>" } direct {} }`.

## License

[MPL-2.0](LICENSE)
