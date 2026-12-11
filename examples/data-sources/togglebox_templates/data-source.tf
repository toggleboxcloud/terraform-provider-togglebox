data "togglebox_templates" "os" {
  name = "Dallas - AlmaLinux 10"
}

output "template_id" {
  value = one(data.togglebox_templates.os.templates).id
}
