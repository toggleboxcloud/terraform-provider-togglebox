resource "togglebox_ssh_key" "deploy" {
  name       = "deploy"
  public_key = trimspace(file("~/.ssh/id_ed25519.pub"))
}
