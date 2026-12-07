# VPU VM example

A VPU VM is a Linux VM with one dedicated video processing unit (VPU) card. Pick a plan from `ibee_compute_plans` with `vm_type = "vpu"`: its `vpu_model` (for example `quadra-t1u` or `t408-u2`) is the card the VM gets. VPU VMs are billed hourly.

VPU VMs cannot be resized: changing `plan_id` replaces the VM. Volume attachments and backup policies work as for cloud VMs, with `ibee_vpu_vm_volume_attachment` and `ibee_vpu_vm_backup_policy`.

Run `terraform plan` first to see the `vpu_plans` and `vpu_images` outputs. The API answers when a plan is not available at the site or no card is free.
