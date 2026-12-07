# An administrator credential: every read (each plan and apply) generates a new
# kubeconfig that expires after 30 days. It is kept in Terraform state: use an
# encrypted backend with restricted access, and revoke the ones you no longer
# need (ibee_kubernetes_kubeconfigs lists them).
data "ibee_kubernetes_kubeconfig" "web" {
  cluster_id = "CLUSTER_ID"
}
