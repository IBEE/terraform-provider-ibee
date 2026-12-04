# An administrator credential that can't be rotated or revoked. It is kept in
# Terraform state: use an encrypted backend with restricted access.
data "ibee_kubernetes_kubeconfig" "web" {
  cluster_id = "CLUSTER_ID"
}
