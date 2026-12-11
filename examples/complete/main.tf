# A web VM on a public and a private network, with a data volume, a floating
# IP, a firewall and nightly backups.
#
#   export TOGGLEBOX_API_TOKEN=tbpat_...
#   terraform init && terraform apply
#   terraform destroy   # removes everything above, including the volume's data

terraform {
  required_providers {
    togglebox = {
      source = "toggleboxcloud/togglebox"
    }
  }
}

provider "togglebox" {
  service_id = var.service_id
}

variable "service_id" {
  type        = number
  description = "Your Cloud service ID, from the client area URL."
}

variable "name" {
  type        = string
  default     = "tf-example"
  description = "Prefix for every object this example creates."
}

variable "template_name" {
  type    = string
  default = "Dallas - AlmaLinux 10"
}

variable "public_network_id" {
  type        = number
  description = "Public network of the template's location."
}

variable "network_template_id" {
  type        = number
  description = "Private network template of the same location."
}

variable "ssh_public_key" {
  type = string
}

variable "vm_cpu" {
  type    = number
  default = 1
}

variable "vm_memory" {
  type        = number
  default     = 1
  description = "Memory in GB."
}

data "togglebox_templates" "os" {
  name = var.template_name
}

resource "togglebox_ssh_key" "deploy" {
  name       = "${var.name}-deploy"
  public_key = var.ssh_public_key
}

resource "togglebox_security_group" "web" {
  name = "${var.name}-web"
  rules = [
    { direction = "inbound", protocol = "TCP", port = "22", source = "203.0.113.0/24" },
    { direction = "inbound", protocol = "TCP", port = "80" },
    { direction = "inbound", protocol = "TCP", port = "443" },
    { direction = "inbound", protocol = "ICMP", icmp_type = 8 },
    { direction = "outbound", protocol = "ALL" },
  ]
}

resource "togglebox_private_network" "backend" {
  name            = "${var.name}-backend"
  template_id     = var.network_template_id
  network_address = "10.77.0.0"
  network_mask    = "255.255.255.0"
  gateway         = "10.77.0.1"
}

resource "togglebox_vm" "web" {
  hostname       = "${var.name}-web"
  template_id    = one(data.togglebox_templates.os.templates).id
  cpu            = var.vm_cpu
  memory         = var.vm_memory
  network_ids    = [var.public_network_id, togglebox_private_network.backend.id]
  ssh_public_key = togglebox_ssh_key.deploy.public_key

  # A new template build has a new ID. Without this, the next apply would
  # replace the VM to install it.
  lifecycle {
    ignore_changes = [template_id]
  }

  boot_context = {
    START_SCRIPT_BASE64 = base64encode("#!/bin/sh\necho provisioned-by-terraform > /root/provisioned\n")
  }
}

locals {
  public_nic  = one([for nic in togglebox_vm.web.nics : nic if nic.network_id == var.public_network_id])
  private_nic = one([for nic in togglebox_vm.web.nics : nic if nic.network_id == togglebox_private_network.backend.id])
}

resource "togglebox_security_group_attachment" "web" {
  security_group_id = togglebox_security_group.web.id
  vm_id             = togglebox_vm.web.id
  nic_id            = local.public_nic.id
}

resource "togglebox_volume" "data" {
  name    = "${var.name}-data"
  size_gb = 1
  tags    = ["terraform"]
}

resource "togglebox_volume_attachment" "data" {
  volume_id = togglebox_volume.data.id
  vm_id     = togglebox_vm.web.id
}

resource "togglebox_floating_ip" "vip" {
  label      = "${var.name}-vip"
  network_id = togglebox_private_network.backend.id
}

resource "togglebox_floating_ip_attachment" "vip" {
  floating_ip_id = togglebox_floating_ip.vip.id
  vm_id          = togglebox_vm.web.id
  nic_id         = local.private_nic.id
}

resource "togglebox_backup_schedule" "web" {
  vm_id       = togglebox_vm.web.id
  daily_count = 3
  daily_hour  = 4
}

output "vm_id" {
  value = togglebox_vm.web.id
}

output "addresses" {
  value = togglebox_vm.web.ips
}

output "floating_ip" {
  value = togglebox_floating_ip.vip.address
}
