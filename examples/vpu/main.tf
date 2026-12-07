terraform {
  required_providers {
    ibee = {
      source = "ibee/ibee"
    }
  }
}

# Set IBEE_TOKEN and IBEE_WORKSPACE_ID in your environment.
provider "ibee" {
  operation_timeout = "30m"
}

variable "site_id" { type = string }
variable "vpu_plan_id" {
  type        = string
  description = "A plan_id from the vpu_plans output (ibee_compute_plans with vm_type = \"vpu\")."
}
variable "vpu_template_id" {
  type        = string
  description = "A template_id from the vpu_images output (ibee_images with vm_type = \"vpu\")."
}
variable "vpu_os_distro" { type = string }
variable "ssh_key_ids" { type = set(string) }

# VPU plans are sold hourly. Each has one card of its vpu_model; the API
# decides which plans are selectable at the site.
data "ibee_compute_plans" "vpu" {
  vm_type          = "vpu"
  site_id          = var.site_id
  billing_interval = "HOURLY"
}
data "ibee_images" "vpu" { vm_type = "vpu" }

resource "ibee_vpu_vm" "transcoder" {
  name        = "terraform-transcoder"
  site_id     = var.site_id
  plan_id     = var.vpu_plan_id
  template_id = var.vpu_template_id
  os_distro   = var.vpu_os_distro
  os_type     = "linux"
  ssh_key_ids = var.ssh_key_ids

  delete_public_ip_action = "release"
}

output "vpu_plans" {
  value = [for p in data.ibee_compute_plans.vpu.plans : {
    plan_id            = p.plan_id
    vpu_model          = p.vpu_model
    cpu                = p.cpu
    ram_mb             = p.ram_mb
    disk_gb            = p.disk_gb
    hourly_price_minor = p.hourly_price_minor
    selectable         = p.selectable
  }]
}
output "vpu_images" {
  value = [for i in data.ibee_images.vpu.images : { template_id = i.template_id, name = i.name, os_distro = i.os_distro }]
}
output "transcoder_vpu_model" { value = ibee_vpu_vm.transcoder.vpu_model }
output "transcoder_public_ip" { value = ibee_vpu_vm.transcoder.public_ip }
