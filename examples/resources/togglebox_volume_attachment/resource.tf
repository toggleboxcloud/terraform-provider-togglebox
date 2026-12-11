resource "togglebox_volume_attachment" "data" {
  volume_id = togglebox_volume.data.id
  vm_id     = togglebox_vm.web.id
}
