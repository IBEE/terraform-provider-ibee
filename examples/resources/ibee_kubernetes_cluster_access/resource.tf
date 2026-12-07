# Who may generate kubeconfigs for the cluster, besides its owner and the
# organization's admins. Each change revokes the kubeconfigs it no longer
# allows; destroy sets the cluster back to owner-only.
resource "ibee_kubernetes_cluster_access" "web" {
  cluster_id = "CLUSTER_ID"
  mode       = "members"

  members = [
    { user_id = "USER_ID", role = "admin" },
    { user_id = "OTHER_USER_ID", role = "read" },
  ]
}
