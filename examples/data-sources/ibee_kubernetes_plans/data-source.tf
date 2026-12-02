# Sites that sell clusters, and each tier's price per cluster-hour.
data "ibee_kubernetes_plans" "available" {
  currency = "INR"
}
