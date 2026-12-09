# Changelog

## 0.17.0 (2026-12-09)

- The provider names only the production API, `https://api.ibee.ai/v1`. `IBEE_ENV` accepts
  `prod` or `production`; to use another endpoint, set `endpoint`, `IBEE_ENDPOINT` or
  `IBEE_BASE_URL`.
- Public API contract 0.20.1.

## 0.16.0 (2026-12-08)

Moves the provider to public API contract 0.20.0. Adds the Kubernetes cluster
delete choices (0.19.0), and the tier upgrade, Optimize, registries and
kubeconfig access (0.20.0). Fixes `ibee_sites`.

- `ibee_kubernetes_cluster` changes these in place, each through its own API
  operation that the provider waits for:
  - `tier` from `standard` to `ha` upgrades the running cluster
    (`POST .../tier`). Billing is asked about the HA price first. There is no
    way back: the API refuses `ha` to `standard`
    (`tier_downgrade_unsupported`), so plan now refuses it. Before, the
    provider planned a replacement, which would delete everything on the
    cluster. To run standard again, destroy the cluster and create a new one.
    New computed `upgraded_from_standard`.
  - New `optimize`, optional, which is sent with the create when true. A
    change turns it on (`POST .../optimize`) or off (`DELETE`); turning it
    off deletes the usage collected so far. It is for HA clusters only, and
    the API refuses it on standard (`optimize_requires_ha`).
  - New `registry_ids`, optional: container registries of the workspace that
    every namespace can pull from. It is sent with the create. A change
    detaches each removed registry, then attaches the added ones in one
    operation. It is read back from the cluster's registry list, leaving out
    registries being detached.

  Left out, `optimize` and `registry_ids` record what the API reports and
  change nothing. A create that sets neither sends the same body as before.
- New resource `ibee_kubernetes_cluster_access`: who may generate kubeconfigs
  for a cluster.
  - Takes `mode` (`owner`, `members` or `workspace`), `members` (a `user_id`
    and a `role` each) and `owner_user_id`. Plan refuses `members` without
    `mode = "members"`.
  - Each change revokes the kubeconfigs it no longer allows, counted in
    `revoked_on_last_change`.
  - Destroy sets the cluster back to owner-only, which revokes everyone
    else's kubeconfigs.
  - Import with the cluster ID.
- New data source `ibee_kubernetes_kubeconfigs`: a cluster's kubeconfigs
  (name, owner, role, status, expiry and revocation), without their files.
- `ibee_kubernetes_kubeconfig`: the description now says what the API does
  since contract 0.18.1. Every read (each plan and apply) generates a new
  admin kubeconfig that expires after 30 days and stays valid until it
  expires or is revoked. It used to return the same permanent credential.

- `ibee_kubernetes_cluster` (contract 0.19.0): destroy can also delete the
  load balancers and Block Storage volumes the cluster created. New
  attributes:
  - `delete_load_balancer_ids` and `delete_volume_ids` (sets of IDs, unset by
    default): the IDs the cluster's delete preview lists. An ID it doesn't
    list is refused (422 `not_cluster_resource`).
  - `delete_all_created_resources` (default `false`): deletes the VPC and NAT
    gateway (when the cluster created them), every load balancer and every
    volume, including ones created after you last looked. The API takes it
    alone, so it can't be combined with the other `delete_*` choices; plan
    shows the conflict.

  Nothing is sent for them unless you set them, so a destroy that names no
  load balancer or volume sends the same body as before. Deleting the VPC now
  also needs every load balancer the cluster created (422
  `vpc_has_load_balancers`): a cluster with LoadBalancer Services and
  `delete_vpc = true` needs their IDs in `delete_load_balancer_ids`, or
  `delete_all_created_resources = true` instead. A load balancer not named is
  kept as your own load balancer, and a volume not named stays in Block
  Storage; both keep billing.
- **Breaking:** `ibee_sites` no longer has `sites[*].available`. The API never
  returned it, so it was always null. Every listed site accepts VM creation:
  drop any `if site.available` filter on `ibee_sites` (`ibee_network_sites`
  keeps its own `available`, which the networking service does return).
- `ibee_sites`: sites now have `location`, `region_id`, `country_id` and
  `timezone`, as the API lists them (null when the catalog has none).

## 0.15.0 (2026-12-07)

Adds VPU VMs from public API contract 0.18.0 (first in 0.17.0).

- New resource `ibee_vpu_vm`: a Linux VM with one video processing unit (VPU)
  card (`/compute/vpu-vms`). Take `plan_id` from `ibee_compute_plans` with
  `vm_type = "vpu"` and `template_id` from `ibee_images` with `vm_type =
  "vpu"`. Create sends the plan's `cpu`, `ram_mb`, `disk_gb`, `vpu_model`,
  `vpu_count` and `billing_catalog`; `vpu_count` and `vpu_model` are read
  back. VPU VMs are billed hourly (`billing_interval` defaults to `HOURLY`)
  and have no resize, so a `plan_id` change replaces the VM. After an import,
  a configured plan of the VM's shape is only recorded; another plan is
  refused before anything is sent. Destroy needs `delete_public_ip_action`,
  as for cloud and GPU VMs. The API decides availability, limits and price.
- New resources `ibee_vpu_vm_volume_attachment` and
  `ibee_vpu_vm_backup_policy`, the same as their cloud and GPU forms.
- `ibee_compute_plans`: plans have `vpu_count` and `vpu_model`; `vm_type` and
  `ibee_images` `vm_type` accept `vpu`.
- New example `examples/vpu`.

## 0.14.0 (2026-12-04)

Moves the provider to public API contract 0.18.0 and adds API token management.

- New resource `ibee_api_token`: create and revoke IBEE API tokens with an API
  token that holds `api-tokens.write` (`POST /api-tokens`, `GET` and `DELETE
  /api-tokens/{token_id}`). Every argument replaces the token. The token value
  is returned once at creation and kept in state as a sensitive attribute, so
  keep state in an encrypted remote backend. Import by token ID (the value
  stays null). A token that is gone (404) or revoked outside Terraform leaves
  state.
- `expires_at` (RFC 3339) is optional: leave it out for the calling token's
  expiry. A later time than the calling token's is refused (`403
  expiry_exceeds_parent`). Use a fixed date, not `timestamp()`, or every plan
  replaces the token.
- New data source `ibee_api_token_scopes` (`GET /api-token-scopes`).
- New example `examples/api-tokens`.
- The vendored contract is 0.18.0. Contract 0.17.0's VPU VMs are not surfaced yet.

## 0.13.0 (2026-12-03)

Moves the provider to public API contract 0.16.0 and adds Managed Kubernetes. The
provider relays the API: sites, versions, plans, limits, prices and Billing are decided by
the service, and a refusal is shown as the API answers it (for example `402
billing_denied` with `billing_reason`).

- New resource `ibee_kubernetes_cluster`: a cluster with its first node pool
  (`node_pool`). Create waits for the cluster's operation (`timeouts.create`, 30m by
  default; `update` and `delete` likewise). `node_pool.replicas` and
  `node_pool.autoscaling` resize the pool in place; any other change replaces the
  cluster. `network_mode` is `create` (a new NAT VPC and NAT gateway) or `existing`
  (`vpc_id` and `subnet_id`). `delete_vpc` and `delete_nat_gateway` (default `false`)
  choose what destroy also removes; they are only recorded until destroy. Import with
  the cluster ID; `node_pool` is then the cluster's oldest pool.
- New resource `ibee_kubernetes_node_pool`: an extra pool, resized in place. Import with
  `CLUSTER_ID/NODE_POOL_ID`.
- New data sources `ibee_kubernetes_plans` (site codes and each tier's price per
  cluster-hour), `ibee_kubernetes_cluster` (a cluster by ID, with its pools, endpoint and
  last operation) and `ibee_kubernetes_kubeconfig`.
- `ibee_kubernetes_kubeconfig` returns `raw_config` and the values the `kubernetes` and
  `helm` providers take: `host`, `cluster_ca_certificate`, `client_certificate` and
  `client_key` (PEM). **The kubeconfig is a permanent administrator credential**: the API
  can't rotate or revoke it, and the data source writes it to state and saved plan files.
  Use an encrypted state backend with restricted access. The cluster resource never holds
  the kubeconfig. While the credential is prepared (`409 kubeconfig_pending`) the data
  source asks again until the provider's `operation_timeout`.
- While another change runs on a cluster (`409 operation_in_progress`), changes are sent
  again with the same `Idempotency-Key` until accepted or the timeout ends. A resize to
  the size a pool already has (`409 replicas_unchanged` or `autoscaling_unchanged`)
  counts as done. A cluster or pool whose create fails stays in state, tainted, and the
  error names the operation's phase, waiting reason and error code.
- `ibee_sites`: `sites[*].site_code`, to match the site codes `ibee_kubernetes_plans`
  lists.
- New example `examples/kubernetes`: a cluster, an autoscaling pool, and the kubeconfig
  configuring the `hashicorp/kubernetes` provider. `make docs` now runs `terraform init`
  (in a temporary directory) for examples that need another provider.
- Adds the `gopkg.in/yaml.v3` dependency to read the kubeconfig.
- Contract 0.15.2 to 0.16.0 changes outside Kubernetes are not surfaced yet: load balancer
  region `public_ip_targets` and `target_kinds`, and the `deletion` objects on reserved IP
  detach and S3 credential revoke. Existing resources behave as before.

## 0.12.1

The provider now publishes as **`ibee/ibee`**. Its source moved from `devs-ibee/terraform-provider-ibee` to `IBEE/terraform-provider-ibee`, and the Registry name follows the GitHub owner. No resource or schema changes.

To upgrade, change the source in `required_providers`, then run `terraform init -upgrade`:

```hcl
terraform {
  required_providers {
    ibee = { source = "ibee/ibee", version = "~> 0.12.1" }
  }
}
```

State made with `devs-ibee/ibee` moves with one command:

```bash
terraform state replace-provider registry.terraform.io/devs-ibee/ibee registry.terraform.io/ibee/ibee
```

Versions already published as `devs-ibee/ibee` stay installable.

## 0.12.0

Moves the provider to public API contract 0.15.0.

- Every delete now answers with a body (`deletion`: `deleted`, or `deleting` while it
  continues in the background). The provider already treated any `2xx` as success, so
  destroys behave as before.
- `ibee_container_registry`: create, update and destroy stop waiting when the API
  reports `reconciliation_status` `FAILED` for a pending change. The registry keeps its
  previous settings and will not converge on its own, so the apply fails with the reason
  instead of waiting out the timeout. Retry with `ibee registries retry` (or
  `POST .../reconcile`) or apply again.

Fixes from the customer-style run of 29 Nov 2026:

- Provider: the token falls back to `IBEE_API_TOKEN` (the variable the SDKs and CLI
  read) when `token` and `IBEE_TOKEN` are not set. `IBEE_TOKEN` still wins.
- API errors: a validation answer (`422`) now lists its field errors from `detail[]`
  as `field: message` (for example `port_start: Input should be less than or equal to
  65535`), up to 20. The echoed input values are left out because they can hold secrets.
- `ibee_cloud_vm`, `ibee_gpu_vm`:
  - A `plan_id` change no longer ends in "Provider produced inconsistent result after
    apply" followed by `409 Requested values match current VM resources` on every later
    apply: the VM read has no `plan_id`, so the provider records the planned plan once
    the resize succeeds.
  - Import no longer plans a replacement. `site_id` and `template_id` (which the VM
    read does not return) replace the VM only when a recorded value changes; after an
    import the first apply records them, with `plan_id` and `billing_interval`, without
    calling the API. It resizes only when the configured plan's `cpu`, `ram_mb` and
    `disk_gb` differ from the VM's.
  - `delete_public_ip_action` keeps no default: the customer chooses `release`,
    `reserve` or `keep` (below). While it is unset, a destroy plan now fails with a
    diagnostic that says to set it and apply, before anything is destroyed or sent (a
    replacement stops the same way when the old VM is deleted). After an import it is
    unset; adding it is an in-place change that only records it.
  - New `delete_reserved_ip_billing_catalog`: the Reserved IP's Billing catalog entry
    (a JSON object with its `sku_id`, copied unchanged), sent as
    `reserved_ip_billing_catalog` with `public_ip_action = reserve`, as the contract
    requires. `delete_public_ip_action = "reserve"` without it fails at plan time.
    Before this, `reserve` was sent without the catalog, which the contract says the
    API refuses with 400.
  - New `delete_public_ip_action = "keep"`: sends no IP choice (the VM delete has no
    body), as the contract requires for a VM whose IP is already a Reserved IP, for
    which `release` and `reserve` are refused with 400. The address stays reserved and
    keeps billing until it is released from Reserved IPs. The API refuses `keep` for a
    VM that still has an automatically assigned public IP.
  - An unknown `ssh_key_ids` (not configured, not returned by the read) no longer sends
    an access operation.
- `ibee_cloud_vm_volume_attachment`, `ibee_gpu_vm_volume_attachment`:
  - Read the attachment from `GET /block-storage/volumes/{volume_id}` (`attachments[]`
    entry for `vm_id`; `guest_device` and `mode` from it, `billing_catalog` from the
    volume's metadata). The VM read has no `data_volumes`, so attach, plan, import and
    destroy failed with "the VM read has no data_volumes".
  - `confirm_unmounted` defaults to `false` and is sent with the detach only when `true`.
    The API refuses to detach from a running VM (`409`) without it: unmount the
    filesystem in the guest, set `confirm_unmounted = true` and apply, then destroy, or
    stop the VM first. Existing state without a value plans a one-time in-place change
    that only records `false`.
- `ibee_bucket`: a bucket with object lock whose retention `ibee_bucket_object_lock`
  manages no longer plans an update with identical before and after values on every
  run.
- `ibee_bucket_object_lock`: the documentation now says that destroy is refused by the
  API (`400 Retention rule is required`) and the retention stays; use
  `terraform state rm` to stop managing it.
- `ibee_cdn_distribution`: import records the bucket name the API reports
  (`bucket_name`) as `origin_id`, so a configuration that names the bucket plans no
  replacement. Switching `origin_id` between the bucket name and the
  `canonical_origin_id` of the same origin is recorded in place without a request.
- `ibee_container_registry_access_token`: after an import, `expires_in_days`,
  `description` and `registry_ids` (not returned by the API) are recorded by the next
  apply instead of replacing the token; changing a recorded value still replaces it.
- `ibee_vpc`: import fills `default_subnet_id` from the VPC's `subnets[]` (the earliest
  created subnet, since the API marks none as default).
- `ibee_cloud_vm_backup_policy`, `ibee_gpu_vm_backup_policy`: the update that records
  `billing_catalog` after an import (the policy read does not return it) sends no
  `PATCH`.

## 0.11.0

Moves the provider to public API contract 0.14.3.

- `ibee_load_balancer`:
  - `firewall` (`mode` public or restricted, and `rules` with `address_family`,
    `protocol`, `source`, `port` and `action`). Left out, the API default applies
    (public).
  - Target-group `proxy_protocol` (off, v1 or v2; TCP target groups).
  - Health-check `hostname` and `expected_statuses` (HTTP checks).
  - Computed `address`: the public IP clients connect to (the first of
    `conditions.addresses`), for a DNS A record. Null until the frontend is ready.
  - `unhealthy_threshold` is no longer sent unless configured: the server picks it
    (1 for HTTP, 3 for TCP). The health-check fields the service fills in (`protocol`,
    `path`, `interval_seconds`, `timeout_seconds`, `healthy_threshold`,
    `expected_statuses`) are now Optional+Computed, so a partly configured health check
    no longer ends in "inconsistent result after apply".
- `ibee_load_balancer_regions`: **`regions` is now a list of objects** (`id`, `code`,
  `name`, `site_id`, `max_nodes` and `capabilities` with `private_targets` and
  `udp_firewall`) instead of a list of string maps. `regions[0].id` and
  `regions[0]["name"]` still work; `max_nodes` is a number and the capabilities are
  booleans. Filter with
  `[for r in data.ibee_load_balancer_regions.x.regions : r.id if r.capabilities.private_targets]`.
- `ibee_cloud_vm_volume_attachment` and `ibee_gpu_vm_volume_attachment`:
  `shared_access_confirmed`, sent with the attach. The API requires `true` with
  `mode = "multi-writer"` (shared raw block access for cluster-aware software).
- No new object resources: upload and download links are one-off operations for the
  CLI and SDKs.

## 0.10.0 (2026-11-18)

Breaking. Moves the provider to public API contract 0.13.0 and keeps only what Terraform
is for: infrastructure that lives across runs, with create, read, update, delete and
import. One-off operations belong in the CLI and SDKs.

- Add `ibee_load_balancer` (regional load balancer: listeners, routing rules, target
  groups, health checks, logging; changes wait for the operation and send the current
  `version`) and the `ibee_load_balancer_regions` data source.
- Add Secret Manager: `ibee_secret_manager` (turns it on for the workspace; destroy
  leaves it on), `ibee_secret_manager_secret` (type, settings and tags of one secret
  path; never the value; the service's own `ibee_type` and `managed_by` keys stay out of
  `custom_metadata`) and `ibee_secret_manager_app_credential` (AppRole login; the secret
  ID is issued once and kept in state as sensitive; destroy revokes it). Secret values
  go through the Vault API, never Terraform.
- Add `ibee_bucket_object_lock` (default retention) and `ibee_bucket_custom_domain`.
- `ibee_load_balancer` no longer plans an in-place update on every run after apply. The API
  always answers `logging`, which made `version`, `managed_by` and `observed_state` unknown.
- Errors now show the server's `billing_reason` and `required_scope` next to the code, for
  example `HTTP 402 billing_denied (initial_topup_required): Add at least ₹500…`.
- Remove the Secret Store resources (`ibee_secret_store`, `ibee_secret`,
  `ibee_secret_identity`, `ibee_secret_identity_scope`): Secret Manager replaces Secret
  Store in the public API.
- Remove `ibee_load_balancer_l4` and `ibee_load_balancer_l7`: their API is gone; use
  `ibee_load_balancer`.
- Remove `ibee_cloud_vm_snapshot`, `ibee_gpu_vm_snapshot` and the
  `ibee_snapshot_storage_plans` data source: snapshots are point-in-time operations, not
  infrastructure. Backup policies stay.
- Remove all actions (`ibee_vm_power`, `ibee_vm_access`, `ibee_vm_backup_create`,
  `ibee_vm_backup_restore`, `ibee_vm_backup_restore_cancel`, `ibee_vm_snapshot_restore`,
  `ibee_cdn_purge`, `ibee_cdn_verify_domain`). Use the CLI or SDKs for these.
  Terraform 1.11 or newer is still required; 1.14 is no longer needed for anything.
- Object Storage and Container Registry are no longer paused; the README note is gone.

Before upgrading, run `terraform state rm` for any removed resource you want to keep in
IBEE, or Terraform will report an unsupported resource type.

## 0.9.0 (2026-11-12)

- Update the vendored public API contract to 0.10.0, still retaining the paused Object
  Storage and Container Registry resources, data sources and actions.
- Fix: a `plan_id` change on `ibee_cloud_vm` and `ibee_gpu_vm` now resizes the VM. The
  resize sends the new plan's `cpu`, `ram_mb`, `disk_gb` and its `billing_catalog` with
  the VM's `billing_interval` term merged in, the same selection a create builds. The
  API refused 0.8.0's resize, which sent only the size (`400` "Plan changes require the
  target billing_catalog").
- Contract 0.10.0 also adds the organization wallet and top-up operations. They have no
  resources or data sources: a wallet balance and a payment link are not infrastructure.

## 0.8.0 (2026-11-03)

- Update the vendored public API contract to 0.9.0 while retaining the paused Object
  Storage and Container Registry resources, data sources and actions.
- Explain empty 404 responses from the paused services. Resource reads preserve
  Terraform state instead of treating a temporarily paused route as deletion.
- Add the `ibee_vm_backup_create` action for cloud/GPU manual backups, with optional
  policy billing-catalog inheritance and polling until completion.
- Add the `ibee_vm_backup_restore_cancel` action for queued restores, preserving the
  API's refusal for running restores and requiring confirmed cancellation.
- Keep the existing signed draft release workflow and Terraform runtime baseline.


## 0.7.0 (2026-10-30)

Moves the provider to public API contract 0.7.1 (vendored at `contract/ibee-cloud.yaml`) and adds Container Registry. The public API now runs the portal's own checks, so the provider is a thin layer over it: each change is one API operation, settings that are not configured are not sent (the API's defaults apply and the API's values are recorded), and the API decides prices, eligibility, limits and lifecycle. The provider has no validation, defaults or rules of its own; the only value check is a contract enum (`ibee_s3_credential.permission_type`). The one convenience left is the VM `billing_interval`: the provider builds `billing_catalog` from `GET /compute/plans`, as the portal does. Server errors are shown as the server sent them (status, code, message, request id).

### Breaking changes

- Removed `ibee_billing_eligibility`: contract 0.6 has no `POST /billing/resource-eligibility`.
- Removed `ibee_block_volume_attachment`: the block-storage attach and detach operations are gone. Attach a volume to a VM with `ibee_cloud_vm_volume_attachment` or `ibee_gpu_vm_volume_attachment`.
- Removed the `ibee_vm_backup_run` action: the manual backup run operation is gone.
- Removed `ibee_bucket_retention` and `ibee_cdn_origin` (deprecated in 0.6.0; the API never served their routes). Set a bucket's default retention with `ibee_bucket.default_retention`. Run `terraform state rm` for these resources before upgrading.
- `ibee_cloud_vm`, `ibee_gpu_vm`: `os_type` is required (the contract requires it; it defaulted to `linux`).
- `ibee_compute_plans`, `ibee_images`: `vm_type` is required (the contract requires it; it defaulted to `cloud`).
- `ibee_bucket`: `force_destroy` and the provider's object-count check before destroy are removed; destroy sends the delete and the API decides.
- `ibee_cloud_vm_volume_attachment`, `ibee_gpu_vm_volume_attachment`: `billing_catalog` is no longer read from the volume; set it, for example to `ibee_block_volume.<name>.billing_catalog`. `mode` and `confirm_unmounted` have no provider default and are sent only when set; the attachment is no longer refused when the VM already reports the volume.
- Contract 0.6 removed these update operations, so a change now replaces the resource: `ibee_secret_store` `name` and `description` (the archived store keeps its name, so a replacement needs a new name); `ibee_secret_identity` `token_policy_mode`; every `ibee_secret_identity_scope` permission; `ibee_vpc_subnet` `name` and `dns`.
- `ibee_cloud_vm_backup_policy`, `ibee_gpu_vm_backup_policy`: the policy update operation has no `billing_catalog`, so a `billing_catalog` change replaces the policy. Schedule settings no longer have provider defaults (daily, 12:00 UTC, 7 days); the API's defaults apply and are recorded.
- `ibee_vpc`: `owned_default_subnet_id` and `owned_default_nat_gateway_id` are removed. Destroy sends `DELETE /networking/vpcs/{id}` and the API decides what happens to its subnets and NAT gateway; the provider no longer inspects or deletes children first, and create no longer refuses a duplicate name.
- `ibee_load_balancer_l4`, `ibee_load_balancer_l7`: the provider no longer composes TLS settings from `protocol`. Set the new `tls` block (for example `{ mode = "terminate", certificate_source = "managed" }` for `https`).
- `ibee_vm_access`: `admin_username` is removed (not in the contract).
- Provider: `organization_id` is deprecated and unused.

### New data sources

- `ibee_block_storage_plans` (`GET /block-storage/plans`): plans with `sku_code`, sizes, prices, `iops` and `throughput` (display text, as in contract 0.6.3) and `billing_catalog`.
- `ibee_snapshot_storage_plans` (`GET /compute/plans/snapshot-storage`) and `ibee_backup_storage_plans` (`GET /compute/plans/backup-storage`): the storage SKUs. Pass a plan's `billing_catalog` unchanged to a snapshot or backup policy.
- `ibee_container_registries`: the workspace's registries, every page.

### New resources and attributes

- `ibee_container_registry`: a registry with a storage plan (`sku_code`). Create waits until `observed_state` is `ACTIVE` with every change applied, and stops on `ERROR`. `visibility` (with `acknowledge_public_egress_charges`) and `vulnerability_pull_policy` change in place; a new `sku_code` is sent as a plan upgrade with an `Idempotency-Key` header. Destroy sends `confirm_registry_name` and waits until the API reports the registry deleted. Import with the registry ID.
- `ibee_container_registry_access_token`: a docker login credential. Every input replaces the token. `username` and the sensitive `secret` are returned once, at creation, and kept in state. Destroy revokes the token. Import with `REGISTRY_ID/TOKEN_ID`.
- `ibee_bucket`: `default_retention` (`mode`, `days`, `years`) for a bucket with object lock, sent with create and changed with `PUT .../object-lock`; read back from `GET .../object-lock`.
- `ibee_bucket_lifecycle`, `ibee_bucket_cors`, `ibee_bucket_notifications` are no longer deprecated: they use the contract's settings operations (GET, PUT, DELETE `/object-storage/buckets/{name}/{lifecycle,cors,notifications}`). CORS rules are written with the contract's snake_case keys; the API's CORS read currently answers with S3-cased keys (`AllowedOrigins`, ...), which the provider reads as they are. Create replaces whatever rules the bucket has.
- `ibee_block_volume`: `billing_catalog` (read-only, from the volume's metadata) for volume attachments; `replica_count` can be set; `sku_code` and `volume_class` are optional.
- `ibee_load_balancer_l4`, `ibee_load_balancer_l7`: `tls` (`mode`, `certificate_source`, `cert_pem`, `key_pem`), sent with create.
- `ibee_vm_power`: `force`.
- `ibee_images`: `site_id`.

### Changed

- `ibee_cloud_vm`, `ibee_gpu_vm`: `billing_interval` is `HOURLY` or `MONTHLY` (a one-month commitment; `YEARLY` no longer exists) and defaults to `HOURLY` for new VMs; an existing VM without a configured term keeps its recorded term, so upgrading never replaces a VM. Create sends the contract's `ComputeBillingSelection`: a copy of the plan's `billing_catalog` (keeping `price_currency`) with the whole matching `billing_options` entry merged in. When the plan lists no such entry the catalog is sent as listed and the API answers. The API refuses to delete or resize a committed VM (409 `VM_COMMITTED`).
- `ibee_cloud_vm`, `ibee_gpu_vm`: a `plan_id` change calls `POST .../actions/resize` with the new plan's `cpu`, `ram_mb` and `disk_gb` only (resize-plan and resize-root-disk are gone). `ssh_key_ids` and `tags` have no provider default; the API's values are recorded.
- `ibee_s3_credential`: destroy revokes the key (`POST /object-storage/credentials/{id}/revoke`) and then deletes it (`DELETE /object-storage/credentials/{id}`). A key revoked outside Terraform stays in state with `status = "revoked"` and destroy only deletes it. `name`, `permission_type`, `bucket_scope` and `allowed_buckets` are optional; the API's defaults apply. `permission_type` accepts the contract's values `admin_rw` (the API's default), `admin_ro`, `object_rw` and `object_ro`.
- `ibee_cloud_vm_backup_policy`, `ibee_gpu_vm_backup_policy`: destroy calls `backups/disable` with an empty JSON object (`{}`), as contract 0.7.1 declares it; the production virtualization engine refuses a request with no body. An update sends only the settings that changed.
- Compute requests no longer send `requested_by` (removed from the contract). `ibee_vm_power` sends `force` only when it is set; detach-volume and block-volume delete no longer send `force`.
- Removed client-side rules: attribute validators (except the contract enum above) and configuration checks (names, CIDRs, ports, enums, ranges, time zones, URLs, JSON shapes, scope combinations, purge targets), provider-chosen defaults (VPC, subnet, firewall rule, NAT, port-forwarding, CDN, load balancer, block volume, snapshot, bucket, secret store), the checks before create or destroy (existing configuration, attached volumes, NAT inventory and children, reserved IP ownership, bucket usage, secret rotation order), the VM power-state confirmation after a power operation, the response completeness checks that refused to save state, the token/endpoint environment check and the timeout range limits.
- Retries: only reads (GET, HEAD) are retried, on 429, 502, 503 and 504. Writes are never retried: after any error the write may already have been applied. The identity access read (`GET /secret-store/identities/{id}/access`) is never retried, because every call mints a new AppRole secret ID.
- `ibee_cloud_vm`, `ibee_gpu_vm`: `delete_public_ip_action` has no default; when it is unset the destroy sends no `public_ip_action` and the API answers (400 for a VM with an automatically assigned public IP).

### Development

- `contract/ibee-cloud.yaml` is contract 0.7.1. Every request the provider sends is an operation in it; the list of tolerated off-contract routes is now empty.

## 0.6.0 (2026-10-19)

Adds the VM recovery, VM access and Secret Store identity operations the public API contract (0.4.0) already has. Like the rest of the provider, these call the API and relay its answer.

### New actions (Terraform 1.14 or later)

- `ibee_vm_snapshot_restore`: restores a cloud or GPU VM snapshot set with `target_mode` `replace`, `new_vm` or `volume_only`, and waits for the restore to finish.
- `ibee_vm_backup_restore`: restores a backup recovery point the same way.
- `ibee_vm_backup_run`: runs a manual backup now and waits for the run to finish.
- `ibee_vm_access`: adds or removes inline SSH keys or Secret Store key IDs, resets the Linux user password, or turns SSH password login on or off. `ibee_cloud_vm` and `ibee_gpu_vm` still update `ssh_key_ids` in place.

### New resources

- `ibee_secret_identity`: an AppRole or Kubernetes application identity for a secret store. `token_policy_mode` and `enabled` change in place. The AppRole `role_id` and `secret_id` are read once, at creation, and kept in state (`secret_id` is sensitive).
- `ibee_secret_identity_scope`: grants an identity access to another store; permissions change in place.

### Fixes

- `ibee_s3_credential`: destroy now revokes the key with `DELETE /object-storage/credentials/{access_key_id}`, the contract's revoke operation. The previous `POST .../revoke` route is not served by the API gateway.
- `ibee_secret_store`: the archived-store warning no longer says the API cannot unarchive.

### Deprecated

The public API contract has no operation for these resources, so the API gateway does not serve the routes they call. They will be removed in a future release unless the API adds the operations.

- `ibee_bucket_cors`, `ibee_bucket_lifecycle`, `ibee_bucket_notifications` (`/object-storage/buckets/{bucket_name}/{cors,lifecycle,notifications}`)
- `ibee_bucket_retention` (`/object-storage/buckets/{bucket_name}/object-lock-configuration`)
- `ibee_cdn_origin` (`/cdn/origins`)

### Development

- The public API contract is vendored at `contract/ibee-cloud.yaml`. The test suite now checks that every request the provider sends is an operation in it, and fails when an API call site is neither exercised by a test nor checkable from its source.
- Every action page has an Example Usage section.

## 0.5.0 (2026-10-19)

The provider is now a thin layer over the IBEE API: resources call the API and relay its answer. Business rules (pricing, eligibility, lifecycle, state checks) are decided by the API, not by the provider.

### Breaking changes

- `ibee_secret_store`: the `force_archive` argument is removed. Destroy archives the store and the API decides whether that is allowed. Remove the argument from your configuration.
- `ibee_cloud_vm`, `ibee_gpu_vm`: `billing_interval` no longer defaults to `HOURLY`. Set it explicitly for new VMs; when omitted, the plan's catalog is sent unchanged and the API decides.
- `ibee_compute_plans`: `currency` and `billing_interval` no longer default to `INR` and `HOURLY`; omitted values are not sent and the API's defaults apply.

### Behaviour changes

- `ibee_cloud_vm`, `ibee_gpu_vm`: changing `plan_id` resizes the VM in place through the resize operation instead of replacing it. The API runs its own precheck, stops and starts the VM when it must, and refuses changes it cannot make. Changing `ssh_key_ids` updates access in place.
- `ibee_block_volume`: shrinking `size_gb` no longer replaces the volume. The resize is sent and the API's refusal is shown.
- VM refresh and import accept any billing term the API reports (for example three- or six-month commitments bought in the portal).
- Removed provider-side checks: plan "selectable and priced" gating, VM power-state table in `ibee_vm_power`, snapshot/backup/attachment `billing_catalog` content rules and the plan-time "missing catalog" error, and the eligibility data source's `billing_mode` and completeness checks.
- Error diagnostics show the HTTP status, server code, server message and request id. The provider's own guidance sentences are removed. Secret resources still show only the status.
- Retries: safe reads retry on 429, 502, 503 and 504. Writes, including VM create, retry only on 429 or 503 without a billing or admission answer, and never on 502 or 504.

### Temporary

- VM create and resize still compose the plan's `billing_catalog`, snapshots, backups and attachments still pass a `billing_catalog`, and VM delete still sends `public_ip_action`, until the API resolves these itself.
