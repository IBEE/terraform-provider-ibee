# Only the nodes this pool adds are put to Billing.
resource "ibee_kubernetes_node_pool" "batch" {
  cluster_id = "CLUSTER_ID"
  name       = "batch"
  sku_code   = "PLAN_CODE"

  autoscaling = {
    min_replicas = 1
    max_replicas = 5
  }
}
