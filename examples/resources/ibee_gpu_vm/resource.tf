resource "ibee_gpu_vm" "worker" {
  name             = "worker"
  site_id          = "SITE_ID"
  plan_id          = "PLAN_ID"
  template_id      = "TEMPLATE_ID"
  os_distro        = "ubuntu"
  os_type          = "linux"
  billing_interval = "HOURLY" # or MONTHLY (a one-month commitment); HOURLY when omitted
  ssh_key_ids      = ["SSH_KEY_ID"]

  # Required to destroy the VM (no default): release; reserve to keep the
  # address as a billed Reserved IP, which also needs
  # delete_reserved_ip_billing_catalog = jsonencode({ sku_id = "..." }) from the Billing catalog;
  # or keep when the VM's IP is already a Reserved IP (sends no IP choice).
  delete_public_ip_action = "release"
}
