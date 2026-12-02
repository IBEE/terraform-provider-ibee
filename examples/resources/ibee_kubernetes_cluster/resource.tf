# Creates a NAT VPC and NAT gateway with the cluster, then waits until it runs.
# Billing checks the tier, the pool's workers and the NAT gateway first.
resource "ibee_kubernetes_cluster" "web" {
  name               = "web"
  site_id            = "SITE_ID"
  kubernetes_version = "v1.37.1"
  tier               = "standard"
  network_mode       = "create"

  # Changing replicas or autoscaling resizes the pool in place.
  node_pool = {
    name     = "workers"
    sku_code = "PLAN_CODE"
    replicas = 2
  }

  # Also remove the VPC and NAT gateway the cluster created on destroy.
  delete_vpc         = true
  delete_nat_gateway = true

  timeouts = {
    create = "45m"
  }
}
