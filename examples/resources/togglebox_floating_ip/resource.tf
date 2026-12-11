resource "togglebox_floating_ip" "vip" {
  label      = "vip"
  network_id = togglebox_private_network.backend.id
}
