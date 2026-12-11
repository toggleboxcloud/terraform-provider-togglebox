resource "togglebox_security_group_attachment" "web" {
  security_group_id = togglebox_security_group.web.id
  vm_id             = togglebox_vm.web.id
  nic_id            = togglebox_vm.web.nics[0].id
}
