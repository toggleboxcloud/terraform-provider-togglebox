resource "togglebox_private_network" "backend" {
  name            = "backend"
  template_id     = 6
  network_address = "10.20.0.0"
  network_mask    = "255.255.255.0"
  gateway         = "10.20.0.1"
}
