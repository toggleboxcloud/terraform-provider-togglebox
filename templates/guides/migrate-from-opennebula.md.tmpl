---
page_title: "Migrate from the OpenNebula provider"
description: |-
  Move resources managed by OpenNebula/opennebula to the ToggleBox provider without recreating them.
---

# Migrate from the OpenNebula provider

ToggleBox used to document the `OpenNebula/opennebula` provider against an OpenNebula endpoint. This provider replaces it: it talks to the ToggleBox User API with a personal access token, and you no longer need OpenNebula credentials.

Migrating moves each object from one provider's state to the other's. Nothing is recreated: the IDs are the same on both sides, so you import each object by the ID you already have.

~> The import path below is tested end to end with this provider. It has not been run against state written by the OpenNebula provider, so try it on one non-critical VM first.

## What maps to what

| OpenNebula provider | ToggleBox provider | Import ID |
|---|---|---|
| `data "opennebula_template"` | `data "togglebox_templates"` | none |
| `data "opennebula_virtual_network"` | `data "togglebox_private_networks"`, or the network ID as a number | none |
| `opennebula_virtual_machine` | `togglebox_vm` | `<service_id>/<VM id>` |
| `opennebula_image` (persistent `DATABLOCK`) | `togglebox_volume` | `<service_id>/<image id>` |
| `opennebula_virtual_network` | `togglebox_private_network` | `<service_id>/<network id>` |
| `opennebula_security_group` | `togglebox_security_group` | `<service_id>/<group id>` |

`<service_id>` is your Cloud service ID, the number in the client area URL of the service.

Arguments that change:

| OpenNebula | ToggleBox | Note |
|---|---|---|
| `name` | `hostname` | |
| `cpu`, `vcpu` | `cpu` | One number. |
| `memory` (MB) | `memory` (GB) | `2048` becomes `2`. |
| `nic { network_id }` | `network_ids = [...]` | One entry per interface, in order. |
| `context = {...}` | `ssh_public_key`, `boot_context` | Both apply at create only. |
| `tags = { k = "v" }` | `tags = ["v"]` | A set of labels, not a map. |
| `opennebula_image.size` (MB) | `togglebox_volume.size_gb` | `10240` becomes `10`. |

Not covered: OS and CD-ROM images, non-persistent images, and your own saved templates. Keep those in the client area.

## Steps

1. Create a personal access token in the client area under **API tokens**, and export it:

   ```shell
   export TOGGLEBOX_API_TOKEN=tbpat_...
   ```

2. Add the ToggleBox provider next to the OpenNebula one. Keep both until the last step.

   ```terraform
   terraform {
     required_providers {
       opennebula = { source = "OpenNebula/opennebula" }
       togglebox  = { source = "toggleboxcloud/togglebox" }
     }
   }

   provider "togglebox" {
     service_id = 1234
   }
   ```

3. Read the ID of each object you manage today:

   ```shell
   terraform state show opennebula_virtual_machine.web | grep -w id
   ```

4. Write the matching ToggleBox resource and an `import` block with that ID. Leave the OpenNebula resource in place for now.

   ```terraform
   import {
     to = togglebox_vm.web
     id = "1234/5678"
   }

   resource "togglebox_vm" "web" {
     hostname    = "web-1"
     template_id = 297 # the VM's current template; data "togglebox_templates" lists IDs
     cpu         = 2
     memory      = 4
     network_ids = [0]
   }
   ```

   Set `hostname`, `template_id`, `cpu`, `memory` and `network_ids` to the VM's current values. `terraform plan` tells you where they differ.

5. Run `terraform plan`. It must show `import` for the new resources and no `must be replaced`, `will be created` or `will be destroyed` for them. A plan that wants to replace the VM means one of `template_id` or `network_ids` does not match the real VM: fix the configuration, do not apply.

   `ssh_public_key`, `boot_context` and `security_group_id` cannot be read back from a VM. If you set them, the plan shows an in-place update that only records them in state.

6. Apply. Then make Terraform forget the OpenNebula resources without destroying them:

   ```shell
   terraform state rm opennebula_virtual_machine.web
   ```

   Do this for every `opennebula_*` resource before you delete its block. Deleting the block first makes Terraform plan to destroy the VM.

7. Remove the `opennebula_*` blocks and the OpenNebula provider, run `terraform init`, and confirm `terraform plan` reports no changes.

The same steps work with OpenTofu: replace `terraform` with `tofu`.
