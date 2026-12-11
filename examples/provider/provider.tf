terraform {
  required_providers {
    togglebox = {
      source = "toggleboxcloud/togglebox"
    }
  }
}

# The token comes from the TOGGLEBOX_API_TOKEN environment variable.
provider "togglebox" {
  service_id = 1234
}
