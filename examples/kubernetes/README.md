# Managed Kubernetes example

Creates a cluster with a fixed pool of two workers, adds an autoscaling pool, reads the cluster's kubeconfig and uses it to configure the `hashicorp/kubernetes` provider, which creates a namespace.

```sh
terraform init
terraform apply -var worker_plan_code=PLAN_CODE
```

Take `PLAN_CODE` from `ibee_compute_plans` with `vm_type = "cloud"` at the cluster's site. Workers are cloud VMs billed at their plan's price on top of the cluster tier. The API checks Billing before it creates or grows anything and refuses with `billing_reason`, which Terraform shows.

## The kubeconfig is kept in state

`ibee_kubernetes_kubeconfig` returns an administrator credential for the cluster. Every read (each plan and apply) generates a new kubeconfig that expires after 30 days, and each one stays valid until it expires or is revoked. An API before contract 0.18.1 instead returns the same permanent credential on every read. Terraform stores it in state and in saved plan files, so:

- use a remote backend that encrypts state and limits who can read it;
- keep state and plan files out of source control and chat;
- revoke a kubeconfig that leaks, in the portal's Access tab or with the API.

The cluster resource itself never holds the kubeconfig. Leave the data source out of configurations that don't need it.

## One configuration or two

This example creates the cluster and configures the Kubernetes provider from it in one configuration to keep it short. HashiCorp recommends keeping the cluster and the resources inside it in separate configurations, because the Kubernetes provider can't connect until the cluster exists. If the first apply fails for that reason, run `terraform apply -target=ibee_kubernetes_node_pool.batch` first, then a full `terraform apply`.

## Changes and deletion

- Changing `replicas` or `autoscaling` on either pool resizes it in place. So do these cluster settings, each through its own API operation:
  - `tier` from `standard` to `ha`. This is an upgrade with no way back, so plan refuses `ha` to `standard`.
  - `optimize`, which needs HA.
  - `registry_ids`.

  The `delete_*` choices and `timeouts` are only recorded. Any other change replaces the pool or the cluster.
- Who else may generate kubeconfigs for the cluster is `ibee_kubernetes_cluster_access`, and `ibee_kubernetes_kubeconfigs` lists the kubeconfigs that exist, without their files. Each read of `ibee_kubernetes_kubeconfig` generates a new kubeconfig that expires after 30 days.
- The `delete_*` choices are sent on destroy. Of what the cluster created, only what they name goes with it:
  - `delete_vpc` and `delete_nat_gateway` for its VPC and NAT gateway. The API refuses to delete the VPC without its NAT gateway (`vpc_needs_nat_gateway`) or without every load balancer the cluster created (`vpc_has_load_balancers`), and keeps either one while something besides the cluster still uses it.
  - `delete_load_balancer_ids` and `delete_volume_ids` for the load balancers and Block Storage volumes the cluster's delete preview lists. A load balancer not named is kept as your own; a volume not named stays in Block Storage with its data. Both keep billing.
  - `delete_all_created_resources = true`, on its own, for all of them, including load balancers and volumes created after you last looked. Volume data is erased.
- A failed create leaves the cluster in state, tainted, so the next apply replaces it.

See the [cluster](../../docs/resources/kubernetes_cluster.md), [node pool](../../docs/resources/kubernetes_node_pool.md) and [kubeconfig](../../docs/data-sources/kubernetes_kubeconfig.md) documentation for every option.
