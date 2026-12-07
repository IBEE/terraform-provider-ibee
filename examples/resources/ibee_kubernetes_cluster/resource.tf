# Creates a NAT VPC and NAT gateway with the cluster, then waits until it runs.
# Billing checks the tier, the pool's workers and the NAT gateway first.
resource "ibee_kubernetes_cluster" "web" {
  name               = "web"
  site_id            = "SITE_ID"
  kubernetes_version = "v1.37.1"
  tier               = "standard"
  network_mode       = "create"

  # Container registries every namespace can pull from, without image pull
  # Secrets. Adding or removing one changes the cluster in place.
  registry_ids = ["REGISTRY_ID"]

  # Changing tier to "ha" later upgrades the cluster in place (no way back).
  # optimize = true (HA only) suggests requests, limits and node sizes.

  # Changing replicas or autoscaling resizes the pool in place.
  node_pool = {
    name     = "workers"
    sku_code = "PLAN_CODE"
    replicas = 2
  }

  # Also remove the VPC and NAT gateway the cluster created on destroy. The VPC
  # also needs every load balancer the cluster created, by the IDs its delete
  # preview lists (otherwise 422 vpc_has_load_balancers).
  delete_vpc               = true
  delete_nat_gateway       = true
  delete_load_balancer_ids = []
  delete_volume_ids        = []
  # Or remove everything the cluster created, volumes included, on its own:
  # delete_all_created_resources = true

  timeouts = {
    create = "45m"
  }
}
