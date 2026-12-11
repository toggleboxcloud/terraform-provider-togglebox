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
