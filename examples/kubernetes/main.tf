terraform {
  required_version = ">= 1.11.0"
  required_providers {
    ibee       = { source = "ibee/ibee" }
    kubernetes = { source = "hashicorp/kubernetes", version = "~> 3.0" }
  }
}

# Set IBEE_TOKEN and IBEE_WORKSPACE_ID in your environment.
provider "ibee" {}

variable "worker_plan_code" {
  type        = string
  description = "Cloud VM plan code for the workers: a code from ibee_compute_plans (vm_type = \"cloud\") at the cluster's site."
}

variable "kubernetes_version" {
  type    = string
  default = "v1.37.1"
}

# Sites that sell clusters are listed by site code; ibee_sites maps them to a site_id.
data "ibee_kubernetes_plans" "available" {}
data "ibee_sites" "all" {}

locals {
  site_id = [
    for site in data.ibee_sites.all.sites : site.site_id
    if contains(data.ibee_kubernetes_plans.available.site_codes, site.site_code == null ? "" : site.site_code)
  ][0]
}

# Creates a NAT VPC and NAT gateway for the cluster and waits until it runs.
resource "ibee_kubernetes_cluster" "web" {
  name               = "web"
  site_id            = local.site_id
  kubernetes_version = var.kubernetes_version
  network_mode       = "create"

  node_pool = {
    name     = "workers"
    sku_code = var.worker_plan_code
    replicas = 2
  }

  # Remove the VPC and NAT gateway with the cluster. If the cluster later gets
  # load balancers (LoadBalancer Services), name them in delete_load_balancer_ids
  # too, or use delete_all_created_resources = true on its own instead.
  delete_vpc         = true
  delete_nat_gateway = true
}

# A second pool that scales between one and four workers.
resource "ibee_kubernetes_node_pool" "batch" {
  cluster_id = ibee_kubernetes_cluster.web.id
  name       = "batch"
  sku_code   = var.worker_plan_code

  autoscaling = {
    min_replicas = 1
    max_replicas = 4
  }
}

# An administrator credential: every read (each plan and apply) generates a new
# kubeconfig that expires after 30 days. It is kept in Terraform state: use an
# encrypted backend with restricted access, and revoke the ones you no longer
# need (ibee_kubernetes_kubeconfigs lists them).
data "ibee_kubernetes_kubeconfig" "web" {
  cluster_id = ibee_kubernetes_cluster.web.id
}

provider "kubernetes" {
  host                   = data.ibee_kubernetes_kubeconfig.web.host
  cluster_ca_certificate = data.ibee_kubernetes_kubeconfig.web.cluster_ca_certificate
  client_certificate     = data.ibee_kubernetes_kubeconfig.web.client_certificate
  client_key             = data.ibee_kubernetes_kubeconfig.web.client_key
}

resource "kubernetes_namespace_v1" "apps" {
  metadata {
    name = "apps"
  }
}

output "api_endpoint" {
  value = data.ibee_kubernetes_kubeconfig.web.host
}
