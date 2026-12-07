# Examples

Each directory below is an independent Terraform configuration. Set the required values for your workspace before running it. The `resources/` and `data-sources/` directories hold the short examples and import commands shown on each documentation page. See the [getting started guide](../docs/guides/terraform.md) for installation and setup.

| Area | Example |
| --- | --- |
| Compute | [compute](compute/main.tf) |
| VPU VMs | [vpu](vpu/main.tf) ([notes](vpu/README.md)) |
| Networking and load balancer | [networking](networking/main.tf) |
| NAT gateway import | [nat-gateway-import](nat-gateway-import/main.tf) |
| Block storage | [block-storage](block-storage/main.tf) |
| Object storage and Secret Manager | [storage](storage/main.tf) |
| CDN | [cdn](cdn/main.tf) |
| Container Registry | [container-registry](container-registry/main.tf) |
| Managed Kubernetes | [kubernetes](kubernetes/main.tf) ([notes](kubernetes/README.md)) |
| API tokens | [api-tokens](api-tokens/main.tf) |

Set your API token and workspace ID in the environment:

```sh
export IBEE_TOKEN="your-api-token"
export IBEE_WORKSPACE_ID="your-workspace-id"
```

`IBEE_API_TOKEN`, the variable the IBEE SDKs and CLI read, also works when `IBEE_TOKEN` is not set.

Review the Terraform plan before applying. Creating, replacing, or retaining infrastructure can incur charges.
