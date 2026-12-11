resource "togglebox_volume" "data" {
  name    = "data"
  size_gb = 50
  tags    = ["database"]
}
