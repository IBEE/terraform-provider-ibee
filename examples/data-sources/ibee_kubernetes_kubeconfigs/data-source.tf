# The cluster's kubeconfigs, without their files: nothing secret is read.
data "ibee_kubernetes_kubeconfigs" "web" {
  cluster_id = "CLUSTER_ID"
}

output "active_kubeconfigs" {
  value = [for k in data.ibee_kubernetes_kubeconfigs.web.kubeconfigs : "${k.name} (${k.role}, ${k.user_id}) until ${k.expires_at}" if k.status == "active"]
}
