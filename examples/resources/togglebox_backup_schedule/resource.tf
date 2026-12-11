# Keep 7 daily backups taken at 04:00 UTC and 4 weekly ones taken Sunday 02:00 UTC.
resource "togglebox_backup_schedule" "web" {
  vm_id        = togglebox_vm.web.id
  daily_count  = 7
  daily_hour   = 4
  weekly_count = 4
  weekly_dow   = 0
  weekly_hour  = 2
}
