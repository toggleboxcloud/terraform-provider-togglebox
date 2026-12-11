resource "togglebox_security_group" "web" {
  name = "web"
  rules = [
    { direction = "inbound", protocol = "TCP", port = "22", source = "203.0.113.0/24" },
    { direction = "inbound", protocol = "TCP", port = "443" },
    { direction = "outbound", protocol = "ALL" },
  ]
}
