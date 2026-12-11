resource "togglebox_floating_ip_attachment" "vip" {
  floating_ip_id = togglebox_floating_ip.vip.id
  vm_id          = togglebox_vm.web.id
  nic_id         = one([for nic in togglebox_vm.web.nics : nic.id if nic.network_id == togglebox_floating_ip.vip.network_id])
}
