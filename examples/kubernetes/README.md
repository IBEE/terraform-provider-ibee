# Managed Kubernetes example

Creates a cluster with a fixed pool of two workers, adds an autoscaling pool, reads the cluster's kubeconfig and uses it to configure the `hashicorp/kubernetes` provider, which creates a namespace.

```sh
terraform init
terraform apply -var worker_plan_code=PLAN_CODE
```

Take `PLAN_CODE` from `ibee_compute_plans` with `vm_type = "cloud"` at the cluster's site. Workers are cloud VMs billed at their plan's price on top of the cluster tier. The API checks Billing before it creates or grows anything and refuses with `billing_reason`, which Terraform shows.

## The kubeconfig is kept in state

`ibee_kubernetes_kubeconfig` returns an administrator credential for the cluster. Every read returns the same credential and the API can't rotate or revoke it yet. Terraform stores it in state and in saved plan files, so:

- use a remote backend that encrypts state and limits who can read it;
- keep state and plan files out of source control and chat;
- delete the cluster if the credential leaks.

The cluster resource itself never holds the kubeconfig. Leave the data source out of configurations that don't need it.

## One configuration or two

This example creates the cluster and configures the Kubernetes provider from it in one configuration to keep it short. HashiCorp recommends keeping the cluster and the resources inside it in separate configurations, because the Kubernetes provider can't connect until the cluster exists. If the first apply fails for that reason, run `terraform apply -target=ibee_kubernetes_node_pool.batch` first, then a full `terraform apply`.

## Changes and deletion

- Changing `replicas` or `autoscaling` on either pool resizes it in place. `delete_vpc`, `delete_nat_gateway` and `timeouts` are only recorded. Any other change replaces the pool or the cluster.
- `delete_vpc` and `delete_nat_gateway` are sent on destroy. The API refuses to delete the VPC without its NAT gateway (`vpc_needs_nat_gateway`), and keeps either one while something besides the cluster still uses it.
- A failed create leaves the cluster in state, tainted, so the next apply replaces it.

See the [cluster](../../docs/resources/kubernetes_cluster.md), [node pool](../../docs/resources/kubernetes_node_pool.md) and [kubeconfig](../../docs/data-sources/kubernetes_kubeconfig.md) documentation for every option.
