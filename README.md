# terraform-provider-togglebox

Terraform and OpenTofu provider for [ToggleBox](https://www.togglebox.com) Cloud VPS, built on the ToggleBox User API. You authenticate with a personal access token and never need OpenNebula credentials.

## What it manages

| Resource | |
|---|---|
| `togglebox_vm` | Virtual machine: create, in-place hostname, CPU, memory, boot disk growth and tags, destroy |
| `togglebox_private_network` | Private network |
| `togglebox_volume`, `togglebox_volume_attachment` | Persistent data volume and its attachment to a VM |
| `togglebox_floating_ip`, `togglebox_floating_ip_attachment` | Floating IP and its attachment to a VM interface |
| `togglebox_security_group`, `togglebox_security_group_attachment` | Firewall rules and their attachment to a VM interface |
| `togglebox_ssh_key` | Saved SSH public key |
| `togglebox_backup_schedule` | Automatic backup schedule of a VM |

Data sources: `togglebox_templates`, `togglebox_private_networks`, `togglebox_security_groups`.

Every import ID starts with `<service_id>/`. Attachments use multiple IDs after that prefix. See `docs/` for each resource's import format and `docs/guides/migrate-from-opennebula.md` for moving off the OpenNebula provider.

## Quick start

```terraform
terraform {
  required_providers {
    togglebox = {
      source  = "toggleboxcloud/togglebox"
      version = "~> 0.1"
    }
  }
}

provider "togglebox" {
  service_id = 1234 # your Cloud service, from the client area URL
}

data "togglebox_templates" "os" {
  name = "Dallas - AlmaLinux 10"
}

resource "togglebox_vm" "web" {
  hostname       = "web-1"
  template_id    = one(data.togglebox_templates.os.templates).id
  cpu            = 2
  memory         = 4
  network_ids    = [0]
  ssh_public_key = file("~/.ssh/id_ed25519.pub")

  # A new template build has a new ID. Without this, the next apply would
  # replace the VM to install it.
  lifecycle {
    ignore_changes = [template_id]
  }
}
```

```shell
export TOGGLEBOX_API_TOKEN=tbpat_...
terraform apply
```

Create the token at <https://manage.togglebox.com/userapi&action=tokens>. The API reference is at <https://manage.togglebox.com/userapi>.

`Dallas - AlmaLinux 10` is one template name. To list the names and IDs your service can use:

```shell
curl -sS -H "Authorization: Bearer $TOGGLEBOX_API_TOKEN" \
  https://manage.togglebox.com/api/service/1234/template-selector \
  | jq -r '.selector.templates[] | "\(.id)\t\(.name)"'
```

`examples/complete` is a full stack: VM, private network, volume, floating IP, firewall and backups, with teardown.

## Things to know

- **An interrupted apply does not make a second VM.** Each VM is created with an ownership marker, `external_ref`, by default `terraform:<hostname>`. A create first looks for a VM with that marker and adopts it. Destroy is refused unless the VM still carries the marker in state. Other resource types have no marker: an apply killed while a volume or floating IP is being created can leave one behind.
- **`create_before_destroy` does not work on a VM.** Hostnames are unique per service, so the new VM cannot exist beside the old one.
- **Three VM arguments are write-only in the API.** The API never returns `ssh_public_key`, `boot_context` or `security_group_id`, so they are not checked for drift, and an import leaves them empty until the next apply records them. Terraform stores `boot_context` values in state.
- **Security group rule sources are compared by the addresses they cover.** `10.0.0.5` and `10.0.0.5/32` are the same source. An older API that does not return sources leaves them unchecked for drift.
- **Replacing instead of updating.** A private network cannot be renamed and a volume cannot be resized, so changing those replaces the object.
- **Rate limits.** The API allows 5 VM creates an hour per service, among other limits. The provider waits and retries a refusal that asks for up to two minutes; a longer one fails the apply.

## Tested versions

| Engine | Version | Fake API suite | Live run on a real service |
|---|---|---|---|
| Terraform | 1.17.3 | pass | pass, including recovery from a killed apply (December 10, 2026) |
| OpenTofu | 1.13.11 | pass | pass (December 10, 2026) |

## Development

All HTTP goes through [togglebox-go](https://github.com/toggleboxcloud/togglebox-go), pinned in `go.mod`. To build against a local checkout of it, add a `go.work` (ignored by Git): `go work init . ../togglebox-go`.

```shell
make build      # gofmt check, go vet, provider binary in .bin/provider
make testacc    # acceptance tests against an in-memory fake API, on Terraform and OpenTofu
make docs       # regenerate docs/ from the schema and examples/
```

To use the local build, point a CLI configuration at it and skip `terraform init`:

```hcl
# dev.tfrc; export TF_CLI_CONFIG_FILE=$PWD/dev.tfrc
provider_installation {
  dev_overrides {
    "toggleboxcloud/togglebox" = "/path/to/terraform-provider-togglebox/.bin/provider"
  }
  direct {}
}
```

`scripts/live-e2e.sh <terraform|tofu> [--interrupt]` runs `examples/complete` against a real service: apply, empty second plan, import of every resource, in-place resize, destroy, and a leftover check. It creates billable resources.

## Releasing

A release is an annotated `vX.Y.Z` or `vX.Y.Z-beta.N` tag pushed from `main`:

```shell
git tag -a v0.2.0 -m "v0.2.0" && git push origin v0.2.0
```

The `release` workflow runs GoReleaser: zipped binaries, `SHA256SUMS` and its GPG signature, the layout both registries expect. A tag containing `-` becomes a GitHub prerelease, which the Terraform Registry does not publish. Tags are never moved or reused; a bad release is fixed by the next tag. When a release needs a newer togglebox-go, tag that first and bump `go.mod` here.

## License

MIT
