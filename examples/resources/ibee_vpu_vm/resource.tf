# A plan from ibee_compute_plans with vm_type = "vpu" (each has one card of its
# vpu_model) and an image from ibee_images with vm_type = "vpu".
resource "ibee_vpu_vm" "transcoder" {
  name        = "transcoder"
  site_id     = "SITE_ID"
  plan_id     = "PLAN_ID"
  template_id = "TEMPLATE_ID"
  os_distro   = "ubuntu"
  os_type     = "linux"
  ssh_key_ids = ["SSH_KEY_ID"]
  # VPU VMs are billed hourly; billing_interval defaults to HOURLY.

  # Required to destroy the VM (no default): release; reserve to keep the
  # address as a billed Reserved IP, which also needs
  # delete_reserved_ip_billing_catalog = jsonencode({ sku_id = "..." }) from the Billing catalog;
  # or keep when the VM's IP is already a Reserved IP (sends no IP choice).
  delete_public_ip_action = "release"
}
