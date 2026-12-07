package provider

// Managed Kubernetes (contract 0.16.0). Clusters and node pools change through
// operations: every change answers 202 with the operation and the cluster as it
// is now, and carries an Idempotency-Key. While another change runs on the
// cluster the API answers 409 operation_in_progress, and the provider sends the
// same request again, with the same key, until it is accepted or the timeout
// ends. The service and Billing decide sites, versions, SKUs, limits and prices;
// the provider sends what is configured and relays the answer (a refusal shows
// the API's error, billing_reason and message). The API has no cluster update:
// only a pool's size changes in place.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const kubernetesClustersPath = "/kubernetes/clusters"

// kubernetesDefaultTimeout is how long create, update and delete wait for their
// operation unless timeouts says otherwise.
const kubernetesDefaultTimeout = 30 * time.Minute

func kubernetesClusterPath(id string) string {
	return "/kubernetes/clusters/" + url.PathEscape(id)
}

func kubernetesNodePoolsPath(clusterID string) string {
	return "/kubernetes/clusters/" + url.PathEscape(clusterID) + "/node-pools"
}

func kubernetesNodePoolPath(clusterID, poolID string) string {
	return "/kubernetes/clusters/" + url.PathEscape(clusterID) + "/node-pools/" + url.PathEscape(poolID)
}

// ---------------------------------------------------------------- API answers

type kubernetesAutoscalingAPI struct {
	MinReplicas int64 `json:"min_replicas"`
	MaxReplicas int64 `json:"max_replicas"`
}

type kubernetesNodePoolAPI struct {
	ID          string                    `json:"id"`
	Name        string                    `json:"name"`
	State       string                    `json:"state"`
	SKUCode     string                    `json:"sku_code"`
	CPU         *int64                    `json:"cpu"`
	MemoryMiB   *int64                    `json:"memory_mib"`
	DiskGiB     *int64                    `json:"disk_gib"`
	Replicas    *int64                    `json:"replicas"`
	Autoscaling *kubernetesAutoscalingAPI `json:"autoscaling"`
	CreatedAt   string                    `json:"created_at"`
}

type kubernetesOperationAPI struct {
	ID              string  `json:"id"`
	Kind            string  `json:"kind"`
	State           string  `json:"state"`
	NodePoolID      *string `json:"node_pool_id"`
	Phase           *string `json:"phase"`
	ProgressMessage *string `json:"progress_message"`
	RetryingSince   *string `json:"retrying_since"`
	WaitingReason   *string `json:"waiting_reason"`
	WaitingSince    *string `json:"waiting_since"`
	ErrorCode       *string `json:"error_code"`
	ErrorMessage    *string `json:"error_message"`
}

type kubernetesClusterAPI struct {
	ID                  string                  `json:"id"`
	Name                string                  `json:"name"`
	State               string                  `json:"state"`
	SiteID              string                  `json:"site_id"`
	KubernetesVersion   string                  `json:"kubernetes_version"`
	Tier                string                  `json:"tier"`
	TierSKUCode         *string                 `json:"tier_sku_code"`
	NetworkMode         string                  `json:"network_mode"`
	Connectivity        string                  `json:"connectivity"`
	VpcID               *string                 `json:"vpc_id"`
	SubnetID            *string                 `json:"subnet_id"`
	NatGatewayID        *string                 `json:"nat_gateway_id"`
	FirewallGroupID     *string                 `json:"firewall_group_id"`
	CustomerAPIEndpoint *string                 `json:"customer_api_endpoint"`
	NodePools           []kubernetesNodePoolAPI `json:"node_pools"`
	// Contract 0.20.0. An API before it leaves them out.
	UpgradedFromStandard *bool                  `json:"upgraded_from_standard"`
	Optimize             *kubernetesOptimizeAPI `json:"optimize"`
}

type kubernetesOptimizeAPI struct {
	Enabled bool `json:"enabled"`
}

// kubernetesClusterRegistryAPI is one row of listKubernetesClusterRegistries.
type kubernetesClusterRegistryAPI struct {
	ID           string `json:"id"`
	RegistryID   string `json:"registry_id"`
	RegistryName string `json:"registry_name"`
	State        string `json:"state"`
}

// kubernetesAccepted is the 202 answer of every change (KubernetesOperationAccepted).
// A delete's answer also carries a deletion object; the provider follows the
// operation and then the cluster read instead.
type kubernetesAccepted struct {
	Operation kubernetesOperationAPI `json:"operation"`
	Cluster   kubernetesClusterAPI   `json:"cluster"`
}

func (out kubernetesClusterAPI) poolByID(id string) *kubernetesNodePoolAPI {
	for i := range out.NodePools {
		if out.NodePools[i].ID == id {
			return &out.NodePools[i]
		}
	}
	return nil
}

func (out kubernetesClusterAPI) poolByName(name string) *kubernetesNodePoolAPI {
	for i := range out.NodePools {
		if out.NodePools[i].Name == name {
			return &out.NodePools[i]
		}
	}
	return nil
}

// oldestPool is the pool created first: the one created with the cluster.
func (out kubernetesClusterAPI) oldestPool() *kubernetesNodePoolAPI {
	var oldest *kubernetesNodePoolAPI
	var oldestAt time.Time
	for i := range out.NodePools {
		at, err := time.Parse(time.RFC3339Nano, out.NodePools[i].CreatedAt)
		if oldest == nil || (err == nil && at.Before(oldestAt)) {
			oldest, oldestAt = &out.NodePools[i], at
		}
	}
	return oldest
}

// ---------------------------------------------------------------- client calls

// readKubernetesCluster reads a cluster; found is false once the API answers 404
// or lists it as deleted.
func (c *Client) readKubernetesCluster(ctx context.Context, id string) (kubernetesClusterAPI, bool, error) {
	var out kubernetesClusterAPI
	if err := c.do(ctx, http.MethodGet, kubernetesClusterPath(id), nil, &out); err != nil {
		if IsNotFound(err) {
			return out, false, nil
		}
		return out, false, err
	}
	return out, out.State != "deleted", nil
}

// kubernetesRefusal reports whether the API answered 409 with one of codes.
func kubernetesRefusal(err error, codes ...string) bool {
	var ae *apiError
	if !errors.As(err, &ae) || ae.Status != http.StatusConflict {
		return false
	}
	for _, code := range codes {
		if ae.Code == code {
			return true
		}
	}
	return false
}

// kubernetesChange sends one change with one Idempotency-Key. While another
// change runs on the cluster the API answers 409 operation_in_progress: nothing
// was accepted, so the same request is sent again, with the same key, until it
// is accepted or ctx ends. Every other answer is returned as it is.
func (c *Client) kubernetesChange(ctx context.Context, method, requestPath string, body any) (kubernetesAccepted, error) {
	headers := map[string]string{"Idempotency-Key": idempotencyKey()}
	for {
		var accepted kubernetesAccepted
		err := c.doH(ctx, method, requestPath, headers, body, &accepted)
		if !kubernetesRefusal(err, "operation_in_progress") {
			return accepted, err
		}
		if waitErr := waitContext(ctx, c.pollDelay()); waitErr != nil {
			return accepted, fmt.Errorf("%w (another change was still running when the timeout ended: %v)", err, waitErr)
		}
	}
}

// waitKubernetesOperation follows an operation until it succeeds, fails or is
// cancelled, or ctx ends. The error names the step it was on and why it waited.
func (c *Client) waitKubernetesOperation(ctx context.Context, op kubernetesOperationAPI) error {
	if op.ID == "" {
		return fmt.Errorf("the API accepted the change but returned no operation to follow")
	}
	id, kind := op.ID, op.Kind
	for {
		switch op.State {
		case "succeeded":
			return nil
		case "failed", "cancelled":
			return fmt.Errorf("Kubernetes operation %s (%s) %s%s", id, kind, op.State, kubernetesOperationDetail(op))
		}
		var next kubernetesOperationAPI
		err := c.do(ctx, http.MethodGet, "/kubernetes/operations/"+url.PathEscape(id), nil, &next)
		switch {
		case err == nil:
			op = next
			if op.Kind != "" {
				kind = op.Kind
			}
			if op.State == "succeeded" || op.State == "failed" || op.State == "cancelled" {
				continue
			}
		case ctx.Err() != nil:
		case !retryableComputeRead(err):
			return fmt.Errorf("read Kubernetes operation %s: %w", id, err)
		}
		if waitErr := waitContext(ctx, c.pollDelay()); waitErr != nil {
			return fmt.Errorf("Kubernetes operation %s (%s) did not finish before the timeout; it was %s%s. The API keeps working on it: %w", id, kind, op.State, kubernetesOperationDetail(op), waitErr)
		}
	}
}

// kubernetesOperationDetail is the step, progress and failure the operation reports.
func kubernetesOperationDetail(op kubernetesOperationAPI) string {
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return serverMessage(*value)
	}
	var parts []string
	if phase := text(op.Phase); phase != "" {
		parts = append(parts, "phase "+phase)
	}
	if progress := text(op.ProgressMessage); progress != "" {
		parts = append(parts, progress)
	}
	if reason := text(op.WaitingReason); reason != "" {
		waiting := "waiting for " + reason
		if since := text(op.WaitingSince); since != "" {
			waiting += " since " + since
		}
		parts = append(parts, waiting)
	}
	if since := text(op.RetryingSince); since != "" {
		parts = append(parts, "retrying since "+since)
	}
	if code := text(op.ErrorCode); code != "" {
		parts = append(parts, code)
	}
	if message := text(op.ErrorMessage); message != "" {
		parts = append(parts, message)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

// waitKubernetesClusterGone reads the cluster until the API answers 404 or lists
// it as deleted.
func (c *Client) waitKubernetesClusterGone(ctx context.Context, id string) error {
	for {
		out, found, err := c.readKubernetesCluster(ctx, id)
		switch {
		case err == nil && !found:
			return nil
		case err != nil && ctx.Err() == nil && !retryableComputeRead(err):
			return err
		}
		if waitErr := waitContext(ctx, c.pollDelay()); waitErr != nil {
			return fmt.Errorf("the API still lists Kubernetes cluster %s (state %q): %w", id, out.State, waitErr)
		}
	}
}

// resizeKubernetesNodePool sends a pool's new size and waits for its operation.
// The size the pool already has answers 409 replicas_unchanged or
// autoscaling_unchanged: the pool is already as configured.
func (c *Client) resizeKubernetesNodePool(ctx context.Context, clusterID, poolID string, replicas types.Int64, autoscaling types.Object) error {
	accepted, err := c.kubernetesChange(ctx, http.MethodPatch, kubernetesNodePoolPath(clusterID, poolID), kubernetesPoolSize(replicas, autoscaling))
	if kubernetesRefusal(err, "replicas_unchanged", "autoscaling_unchanged") {
		return nil
	}
	if err != nil {
		return err
	}
	return c.waitKubernetesOperation(ctx, accepted.Operation)
}

// upgradeKubernetesTier moves a cluster to tier (only ha is offered) and waits
// for its operation. 409 cluster_already_ha: the cluster is already as configured.
func (c *Client) upgradeKubernetesTier(ctx context.Context, clusterID, tier string) error {
	accepted, err := c.kubernetesChange(ctx, http.MethodPost, kubernetesClusterPath(clusterID)+"/tier", map[string]any{"tier": tier})
	if kubernetesRefusal(err, "cluster_already_ha") {
		return nil
	}
	if err != nil {
		return err
	}
	return c.waitKubernetesOperation(ctx, accepted.Operation)
}

// setKubernetesOptimize turns Optimize on (POST) or off (DELETE) and waits for
// its operation. 409 optimize_already_enabled or optimize_already_disabled: the
// cluster is already as configured.
func (c *Client) setKubernetesOptimize(ctx context.Context, clusterID string, enabled bool) error {
	method, already := http.MethodPost, "optimize_already_enabled"
	if !enabled {
		method, already = http.MethodDelete, "optimize_already_disabled"
	}
	accepted, err := c.kubernetesChange(ctx, method, kubernetesClusterPath(clusterID)+"/optimize", nil)
	if kubernetesRefusal(err, already) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.waitKubernetesOperation(ctx, accepted.Operation)
}

// kubernetesClusterRegistryIDs lists the registries attached to a cluster, as
// listKubernetesClusterRegistries answers: every row except those detaching.
// supported is false when the API answers 404 for the list, as an API before
// contract 0.20.0 does.
func (c *Client) kubernetesClusterRegistryIDs(ctx context.Context, clusterID string) (ids []string, supported bool, err error) {
	var out struct {
		Items []kubernetesClusterRegistryAPI `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, kubernetesClusterPath(clusterID)+"/registries", nil, &out); err != nil {
		if IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	ids = []string{}
	for _, item := range out.Items {
		if item.State != "detaching" && item.RegistryID != "" {
			ids = append(ids, item.RegistryID)
		}
	}
	sort.Strings(ids)
	return ids, true, nil
}

// attachKubernetesRegistries attaches registries in one operation and waits for it.
func (c *Client) attachKubernetesRegistries(ctx context.Context, clusterID string, registryIDs []string) error {
	accepted, err := c.kubernetesChange(ctx, http.MethodPost, kubernetesClusterPath(clusterID)+"/registries", map[string]any{"registry_ids": registryIDs})
	if err != nil {
		return err
	}
	return c.waitKubernetesOperation(ctx, accepted.Operation)
}

// detachKubernetesRegistry detaches one registry and waits for its operation.
// 404 registry_not_attached and 409 registry_detaching: it is already going.
func (c *Client) detachKubernetesRegistry(ctx context.Context, clusterID, registryID string) error {
	accepted, err := c.kubernetesChange(ctx, http.MethodDelete, kubernetesClusterPath(clusterID)+"/registries/"+url.PathEscape(registryID), nil)
	var ae *apiError
	if errors.As(err, &ae) && (ae.Code == "registry_not_attached" || ae.Code == "registry_detaching") {
		return nil
	}
	if err != nil {
		return err
	}
	return c.waitKubernetesOperation(ctx, accepted.Operation)
}

// ---------------------------------------------------------------- shared schema and values

var kubernetesAutoscalingType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"min_replicas": types.Int64Type,
	"max_replicas": types.Int64Type,
}}

func kubernetesAutoscalingAttribute() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional:    true,
		Description: "Autoscaling bounds: the cluster autoscaler keeps the pool's worker count between min_replicas and max_replicas, and owns the count. Set this or replicas, not both. Changing it, or switching between it and replicas, resizes the pool in place.",
		Attributes: map[string]schema.Attribute{
			"min_replicas": schema.Int64Attribute{Required: true, Description: "Fewest workers."},
			"max_replicas": schema.Int64Attribute{Required: true, Description: "Most workers. Billing and the plan's VM limit are checked for this many."},
		},
	}
}

func kubernetesAutoscalingValue(a *kubernetesAutoscalingAPI) types.Object {
	if a == nil {
		return types.ObjectNull(kubernetesAutoscalingType.AttrTypes)
	}
	return types.ObjectValueMust(kubernetesAutoscalingType.AttrTypes, map[string]attr.Value{
		"min_replicas": types.Int64Value(a.MinReplicas),
		"max_replicas": types.Int64Value(a.MaxReplicas),
	})
}

// kubernetesPoolSize is the KubernetesNodePoolSize the configuration gives: the
// configured replicas and autoscaling, whichever are set. The API decides
// whether the combination is valid.
func kubernetesPoolSize(replicas types.Int64, autoscaling types.Object) map[string]any {
	body := map[string]any{}
	if !replicas.IsNull() && !replicas.IsUnknown() {
		body["replicas"] = replicas.ValueInt64()
	}
	if !autoscaling.IsNull() && !autoscaling.IsUnknown() {
		bounds := map[string]any{}
		for name, value := range autoscaling.Attributes() {
			if number, ok := value.(types.Int64); ok && !number.IsNull() && !number.IsUnknown() {
				bounds[name] = number.ValueInt64()
			}
		}
		body["autoscaling"] = bounds
	}
	return body
}

// kubernetesPoolBody is the KubernetesNodePoolCreate the configuration gives.
func kubernetesPoolBody(name, skuCode types.String, replicas types.Int64, autoscaling types.Object) map[string]any {
	body := kubernetesPoolSize(replicas, autoscaling)
	body["name"] = name.ValueString()
	body["sku_code"] = skuCode.ValueString()
	return body
}

// kubernetesString records an API string; an empty or missing one is null.
func kubernetesString(value string) types.String {
	if value == "" {
		return types.StringNull()
	}
	return types.StringValue(value)
}

func knownString(value types.String) bool { return !value.IsNull() && !value.IsUnknown() }

// objectAttribute is one attribute of an object value, or nil when the object
// is null or unknown.
func objectAttribute(object types.Object, name string) attr.Value {
	if object.IsNull() || object.IsUnknown() {
		return nil
	}
	return object.Attributes()[name]
}

func objectString(object types.Object, name string) string {
	if value, ok := objectAttribute(object, name).(types.String); ok && knownString(value) {
		return value.ValueString()
	}
	return ""
}

func objectInt64(object types.Object, name string) types.Int64 {
	if value, ok := objectAttribute(object, name).(types.Int64); ok {
		return value
	}
	return types.Int64Null()
}

func objectObject(object types.Object, name string, attrTypes map[string]attr.Type) types.Object {
	if value, ok := objectAttribute(object, name).(types.Object); ok {
		return value
	}
	return types.ObjectNull(attrTypes)
}

// sizeChanged reports whether the planned replicas or autoscaling differ from state.
func kubernetesSizeChanged(planned, prior types.Object) bool {
	return !objectInt64(planned, "replicas").Equal(objectInt64(prior, "replicas")) ||
		!objectObject(planned, "autoscaling", kubernetesAutoscalingType.AttrTypes).Equal(objectObject(prior, "autoscaling", kubernetesAutoscalingType.AttrTypes))
}

// knownOrNull turns a value still unknown after apply into null.
func knownOrNull(ctx context.Context, value attr.Value) attr.Value {
	if value == nil || !value.IsUnknown() {
		return value
	}
	null, err := networkValue(value.Type(ctx), nil)
	if err != nil {
		return value
	}
	return null
}

// ---------------------------------------------------------------- timeouts

var kubernetesTimeoutsType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"create": types.StringType,
	"update": types.StringType,
	"delete": types.StringType,
}}

// goDuration checks that a configured value is a positive Go duration.
type goDuration struct{}

func (goDuration) Description(context.Context) string {
	return "must be a positive Go duration, such as 45m or 1h"
}
func (v goDuration) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (v goDuration) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if d, err := time.ParseDuration(req.ConfigValue.ValueString()); err != nil || d <= 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid duration", v.Description(ctx))
	}
}

func kubernetesTimeoutsAttribute() schema.SingleNestedAttribute {
	duration := func(change string) schema.StringAttribute {
		return schema.StringAttribute{Optional: true, Validators: []validator.String{goDuration{}}, Description: "How long " + change + " waits for its operation, as a Go duration such as 45m or 1h. Defaults to 30m."}
	}
	return schema.SingleNestedAttribute{
		Optional:    true,
		Description: "How long Terraform waits for each change's operation. These waits do not use the provider's operation_timeout. When a wait ends, the API keeps working on the operation.",
		Attributes: map[string]schema.Attribute{
			"create": duration("create"),
			"update": duration("an in-place resize"),
			"delete": duration("destroy"),
		},
	}
}

func kubernetesTimeout(timeouts types.Object, change string) time.Duration {
	if value, ok := objectAttribute(timeouts, change).(types.String); ok && knownString(value) {
		if d, err := time.ParseDuration(value.ValueString()); err == nil && d > 0 {
			return d
		}
	}
	return kubernetesDefaultTimeout
}

// ---------------------------------------------------------------- ibee_kubernetes_cluster

var (
	_ resource.ResourceWithConfigure   = (*kubernetesClusterResource)(nil)
	_ resource.ResourceWithImportState = (*kubernetesClusterResource)(nil)
)

type kubernetesClusterResource struct{ client *Client }

func NewKubernetesClusterResource() resource.Resource { return &kubernetesClusterResource{} }

type kubernetesClusterModel struct {
	ID                  types.String `tfsdk:"id"`
	Name                types.String `tfsdk:"name"`
	SiteID              types.String `tfsdk:"site_id"`
	KubernetesVersion   types.String `tfsdk:"kubernetes_version"`
	Tier                types.String `tfsdk:"tier"`
	TierSKUCode         types.String `tfsdk:"tier_sku_code"`
	NetworkMode         types.String `tfsdk:"network_mode"`
	VpcID               types.String `tfsdk:"vpc_id"`
	SubnetID            types.String `tfsdk:"subnet_id"`
	Connectivity        types.String `tfsdk:"connectivity"`
	NatGatewayID        types.String `tfsdk:"nat_gateway_id"`
	FirewallGroupID     types.String `tfsdk:"firewall_group_id"`
	State               types.String `tfsdk:"state"`
	CustomerAPIEndpoint types.String `tfsdk:"customer_api_endpoint"`
	NodePool            types.Object `tfsdk:"node_pool"`
	UpgradedFromStd     types.Bool   `tfsdk:"upgraded_from_standard"`
	Optimize            types.Bool   `tfsdk:"optimize"`
	RegistryIDs         types.Set    `tfsdk:"registry_ids"`
	DeleteVpc           types.Bool   `tfsdk:"delete_vpc"`
	DeleteNatGateway    types.Bool   `tfsdk:"delete_nat_gateway"`
	DeleteLBIDs         types.Set    `tfsdk:"delete_load_balancer_ids"`
	DeleteVolumeIDs     types.Set    `tfsdk:"delete_volume_ids"`
	DeleteAllCreated    types.Bool   `tfsdk:"delete_all_created_resources"`
	Timeouts            types.Object `tfsdk:"timeouts"`
}

var kubernetesClusterPoolType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"id":          types.StringType,
	"name":        types.StringType,
	"sku_code":    types.StringType,
	"replicas":    types.Int64Type,
	"autoscaling": kubernetesAutoscalingType,
	"state":       types.StringType,
}}

func (r *kubernetesClusterResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kubernetes_cluster"
}

func (r *kubernetesClusterResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keepOrReplace := []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "A Managed Kubernetes cluster with its first node pool (node_pool). Create sends the cluster and waits for its operation (timeouts.create, 30m by default). Before anything is created the API asks Billing about the tier, the pool's workers and, with network_mode create, the NAT gateway; a refusal is shown as the API answers it, for example 402 billing_denied with billing_reason. These change in place, each through its own API operation that the provider waits for: node_pool replicas and autoscaling (a pool resize), tier from standard to ha (an upgrade with no way back), optimize, and registry_ids. Every other change replaces the cluster. Add more pools with ibee_kubernetes_node_pool. While another change runs on the cluster the API answers 409 operation_in_progress, and the provider sends the same request again until it is accepted or the timeout ends. A cluster whose create fails or times out stays in state, marked tainted. Destroy deletes the cluster, its control plane and its workers, and waits until the API no longer lists it. Of what the cluster created, only what you choose goes with it: its VPC and NAT gateway (delete_vpc, delete_nat_gateway), the load balancers and volumes its delete preview lists (delete_load_balancer_ids, delete_volume_ids), or all of them (delete_all_created_resources). A load balancer not chosen is kept as your own load balancer, and a volume not chosen stays in Block Storage; both keep billing. This resource never holds the kubeconfig: read it with the ibee_kubernetes_kubeconfig data source. Import with the cluster ID; node_pool is then the cluster's oldest pool. Requires a token with kubernetes.read and kubernetes.write." + networkBillingDescription,
		Attributes: map[string]schema.Attribute{
			"id":                     schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "Cluster ID."},
			"name":                   schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "Lowercase letters, digits and hyphens, starting with a letter; unique in the workspace. Changing it replaces the cluster."},
			"site_id":                schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: keepOrReplace, Description: "The site_id (ibee_sites) of a site whose site_code is in ibee_kubernetes_plans site_codes. Left out, the API creates the cluster at the site the Kubernetes service runs in, and that site is recorded. Changing it replaces the cluster."},
			"kubernetes_version":     schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "An exact Kubernetes release, vMAJOR.MINOR.PATCH, such as v1.37.1; the API lists the versions it offers. The API has no upgrade, so changing it replaces the cluster."},
			"tier":                   schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), kubernetesTierChange{}}, Validators: []validator.String{contractEnum{"standard", "ha"}}, Description: "standard runs one control-plane replica; ha runs three and spreads every pool's workers across hosts. Each is billed per cluster-hour (ibee_kubernetes_plans). The API default (standard) applies when omitted. Changing standard to ha upgrades the running cluster in place (POST .../tier): its control plane grows to three replicas, no worker is replaced, and Billing is asked about the HA price first (402 billing_denied). There is no way back: the API refuses ha to standard (422 tier_downgrade_unsupported), so plan refuses it too instead of replacing the cluster. To run standard again, destroy the cluster and create a new one."},
			"upgraded_from_standard": schema.BoolAttribute{Computed: true, Description: "True when the cluster was moved from standard to ha. Null when the API doesn't report it."},
			"optimize":               schema.BoolAttribute{Optional: true, Computed: true, PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()}, Description: "Whether Optimize reads the cluster's pods and their CPU and memory use (read-only: no Secrets, no logs, no changes) and suggests requests, limits and node sizes in the portal and the API. HA clusters only: the API refuses it on standard (optimize_requires_ha). Not billed. Sent with the create when true; a change turns it on or off in place. Turning it off deletes the usage collected so far. Left out, the provider records what the API reports and changes nothing."},
			"registry_ids":           schema.SetAttribute{Optional: true, Computed: true, ElementType: types.StringType, PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()}, Description: "Container registries of the cluster's workspace (ibee_container_registry IDs) that every namespace of the cluster can pull from without image pull Secrets of your own. Sent with the create; a change attaches the added registries in one operation and detaches each removed one. Attaching is not billed. Read back from the cluster's registry list, leaving out registries being detached. Left out, the provider records what the API reports and changes nothing; an empty set detaches them all."},
			"tier_sku_code":          schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "The tier's cluster SKU."},
			"network_mode":           schema.StringAttribute{Required: true, PlanModifiers: replace, Validators: []validator.String{contractEnum{"create", "existing"}}, Description: "create makes a new NAT VPC, its default subnet and a NAT gateway (billed hourly) for the cluster. existing uses the NAT VPC and subnet in vpc_id and subnet_id. Changing it replaces the cluster."},
			"vpc_id":                 schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: keepOrReplace, Description: "With network_mode existing, the NAT VPC to use (required by the API). With create, leave it out: the VPC the API makes is recorded. Changing it replaces the cluster."},
			"subnet_id":              schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: keepOrReplace, Description: "With network_mode existing, the subnet of vpc_id to use (required by the API). With create, leave it out: the subnet the API makes is recorded. Changing it replaces the cluster."},
			"connectivity":           schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: keepOrReplace, Description: "How workers reach the internet. Left out, nat is sent, the only value the API accepts for new clusters: workers use the VPC's NAT gateway and have no public IPs. Changing it replaces the cluster."},
			"nat_gateway_id":         schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "The NAT gateway the workers use."},
			"firewall_group_id":      schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "The cluster's firewall group, when the API reports one."},
			"state":                  schema.StringAttribute{Computed: true, Description: "provisioning, running, failed, deleting or deleted."},
			"customer_api_endpoint":  schema.StringAttribute{Computed: true, Description: "The Kubernetes API URL the kubeconfig points at. Null until the cluster is running and its kubeconfig is ready."},
			"node_pool": schema.SingleNestedAttribute{
				Required:    true,
				Description: "The cluster's first node pool, created with it. Workers are cloud VMs, billed at their plan's price on top of the tier. replicas and autoscaling change in place; a new name or sku_code replaces the cluster (add pools with ibee_kubernetes_node_pool instead).",
				Attributes: map[string]schema.Attribute{
					"id":          schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "Node pool ID."},
					"name":        schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "Lowercase letters, digits and hyphens, starting with a letter; unique in the cluster."},
					"sku_code":    schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "The worker plan's SKU: the code of a cloud VM plan (ibee_compute_plans with vm_type = cloud) at the cluster's site. Every worker, autoscaled ones included, gets this plan."},
					"replicas":    schema.Int64Attribute{Optional: true, Description: "A fixed worker count. Set this or autoscaling, not both. Changing it resizes the pool in place."},
					"autoscaling": kubernetesAutoscalingAttribute(),
					"state":       schema.StringAttribute{Computed: true, Description: "provisioning, ready, failed, deleting or deleted."},
				},
			},
			"delete_vpc":                   schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: "Destroy also deletes the VPC the cluster created (network_mode create). It needs delete_nat_gateway too (422 vpc_needs_nat_gateway otherwise) and every load balancer the cluster created in delete_load_balancer_ids (422 vpc_has_load_balancers otherwise). A VPC that something besides the cluster's workers uses is kept anyway. Destroy uses the value saved in state, so apply a change before destroying. Changing it sends nothing to the API."},
			"delete_nat_gateway":           schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: "Destroy also deletes the NAT gateway the cluster created. A NAT gateway something else uses is kept anyway. Destroy uses the value saved in state, so apply a change before destroying. Changing it sends nothing to the API."},
			"delete_load_balancer_ids":     schema.SetAttribute{Optional: true, ElementType: types.StringType, Description: "Destroy also deletes these load balancers, which the cluster created for its LoadBalancer Services. Use the IDs the cluster's delete preview lists (getKubernetesClusterDeletePreview); an ID it doesn't list is refused (422 not_cluster_resource). A load balancer not named is kept as your own load balancer, with its address and no targets, and keeps billing. Destroy uses the value saved in state, so apply a change before destroying. Changing it sends nothing to the API."},
			"delete_volume_ids":            schema.SetAttribute{Optional: true, ElementType: types.StringType, Description: "Destroy also deletes these Block Storage volumes, which the cluster created for its PersistentVolumeClaims; their data is erased. Use the IDs the cluster's delete preview lists (getKubernetesClusterDeletePreview); an ID it doesn't list is refused (422 not_cluster_resource). A volume not named stays in Block Storage with its data and keeps billing. Destroy uses the value saved in state, so apply a change before destroying. Changing it sends nothing to the API."},
			"delete_all_created_resources": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: "Destroy also deletes everything the cluster created: its VPC and NAT gateway (when it created them), every load balancer and every volume, including ones created after you last looked. Volume data is erased. The API takes it alone, so leave delete_vpc, delete_nat_gateway, delete_load_balancer_ids and delete_volume_ids unset with it. A VPC or NAT gateway that something besides the cluster's workers uses is kept anyway. Destroy uses the value saved in state, so apply a change before destroying. Changing it sends nothing to the API."},
			"timeouts":                     kubernetesTimeoutsAttribute(),
		},
	}
}

var _ resource.ResourceWithValidateConfig = (*kubernetesClusterResource)(nil)

// ValidateConfig checks, at plan time, the request shape the API requires for
// the destroy choices: delete_all_created_resources is sent alone.
func (r *kubernetesClusterResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var all, vpc, nat types.Bool
	var lbs, volumes types.Set
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("delete_all_created_resources"), &all)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("delete_vpc"), &vpc)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("delete_nat_gateway"), &nat)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("delete_load_balancer_ids"), &lbs)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("delete_volume_ids"), &volumes)...)
	if resp.Diagnostics.HasError() || !known(all) || !all.ValueBool() {
		return
	}
	others := []string{}
	if known(vpc) && vpc.ValueBool() {
		others = append(others, "delete_vpc")
	}
	if known(nat) && nat.ValueBool() {
		others = append(others, "delete_nat_gateway")
	}
	if !lbs.IsNull() && (lbs.IsUnknown() || len(lbs.Elements()) > 0) {
		others = append(others, "delete_load_balancer_ids")
	}
	if !volumes.IsNull() && (volumes.IsUnknown() || len(volumes.Elements()) > 0) {
		others = append(others, "delete_volume_ids")
	}
	if len(others) > 0 {
		resp.Diagnostics.AddAttributeError(path.Root("delete_all_created_resources"), "Conflicting destroy choices",
			"delete_all_created_resources already deletes everything the cluster created, and the API takes it alone. Remove "+strings.Join(others, ", ")+", or set delete_all_created_resources = false.")
	}
}

func (r *kubernetesClusterResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = configureResourceClient(req, resp)
}

// apply records the cluster as the API answered it. The settings only Terraform
// keeps (the delete_* choices and timeouts) are left as they are.
func (m *kubernetesClusterModel) apply(ctx context.Context, out kubernetesClusterAPI) {
	m.ID = types.StringValue(out.ID)
	m.Name = kubernetesString(out.Name)
	m.SiteID = kubernetesString(out.SiteID)
	m.KubernetesVersion = kubernetesString(out.KubernetesVersion)
	m.Tier = kubernetesString(out.Tier)
	m.TierSKUCode = types.StringPointerValue(out.TierSKUCode)
	m.NetworkMode = kubernetesString(out.NetworkMode)
	m.VpcID = types.StringPointerValue(out.VpcID)
	m.SubnetID = types.StringPointerValue(out.SubnetID)
	m.Connectivity = kubernetesString(out.Connectivity)
	m.NatGatewayID = types.StringPointerValue(out.NatGatewayID)
	m.FirewallGroupID = types.StringPointerValue(out.FirewallGroupID)
	m.State = kubernetesString(out.State)
	m.CustomerAPIEndpoint = types.StringPointerValue(out.CustomerAPIEndpoint)
	m.NodePool = kubernetesClusterPoolValue(ctx, m.NodePool, out)
	m.UpgradedFromStd = types.BoolPointerValue(out.UpgradedFromStandard)
	if out.Optimize != nil {
		m.Optimize = types.BoolValue(out.Optimize.Enabled)
	} else if !known(m.Optimize) {
		m.Optimize = types.BoolValue(false)
	}
	// refresh reads registry_ids from the cluster's registry list.
	if m.RegistryIDs.IsUnknown() || m.RegistryIDs.IsNull() {
		m.RegistryIDs = types.SetValueMust(types.StringType, []attr.Value{})
	}
	if m.DeleteVpc.IsNull() || m.DeleteVpc.IsUnknown() {
		m.DeleteVpc = types.BoolValue(false)
	}
	if m.DeleteNatGateway.IsNull() || m.DeleteNatGateway.IsUnknown() {
		m.DeleteNatGateway = types.BoolValue(false)
	}
	if m.DeleteAllCreated.IsNull() || m.DeleteAllCreated.IsUnknown() {
		m.DeleteAllCreated = types.BoolValue(false)
	}
	if m.DeleteLBIDs.IsUnknown() {
		m.DeleteLBIDs = types.SetNull(types.StringType)
	}
	if m.DeleteVolumeIDs.IsUnknown() {
		m.DeleteVolumeIDs = types.SetNull(types.StringType)
	}
	if m.Timeouts.IsUnknown() {
		m.Timeouts = types.ObjectNull(kubernetesTimeoutsType.AttrTypes)
	}
}

// kubernetesClusterPoolValue is node_pool as the API lists it. The pool is the
// one with the recorded ID; before the ID is known (create) the one with the
// planned name; after an import, the oldest. A pool the cluster no longer lists
// keeps its recorded values with state deleted.
func kubernetesClusterPoolValue(ctx context.Context, prior types.Object, out kubernetesClusterAPI) types.Object {
	var pool *kubernetesNodePoolAPI
	switch id, name := objectString(prior, "id"), objectString(prior, "name"); {
	case id != "":
		pool = out.poolByID(id)
	case name != "":
		pool = out.poolByName(name)
	default:
		pool = out.oldestPool()
	}
	if pool == nil {
		if prior.IsNull() || prior.IsUnknown() {
			return types.ObjectNull(kubernetesClusterPoolType.AttrTypes)
		}
		values := map[string]attr.Value{}
		for name, value := range prior.Attributes() {
			values[name] = knownOrNull(ctx, value)
		}
		if objectString(prior, "id") != "" {
			values["state"] = types.StringValue("deleted")
		}
		return types.ObjectValueMust(kubernetesClusterPoolType.AttrTypes, values)
	}
	return types.ObjectValueMust(kubernetesClusterPoolType.AttrTypes, map[string]attr.Value{
		"id":          types.StringValue(pool.ID),
		"name":        kubernetesString(pool.Name),
		"sku_code":    kubernetesString(pool.SKUCode),
		"replicas":    types.Int64PointerValue(pool.Replicas),
		"autoscaling": kubernetesAutoscalingValue(pool.Autoscaling),
		"state":       kubernetesString(pool.State),
	})
}

// refresh reads the cluster and its registry list into m; found is false once
// it is gone.
func (r *kubernetesClusterResource) refresh(ctx context.Context, m *kubernetesClusterModel) (bool, error) {
	out, found, err := r.client.readKubernetesCluster(ctx, m.ID.ValueString())
	if err != nil || !found {
		return found, err
	}
	m.apply(ctx, out)
	ids, supported, err := r.client.kubernetesClusterRegistryIDs(ctx, out.ID)
	if err != nil {
		return true, fmt.Errorf("read the cluster's registries: %w", err)
	}
	if supported {
		set, diags := types.SetValueFrom(ctx, types.StringType, ids)
		if diags.HasError() {
			return true, fmt.Errorf("record the cluster's registries: %v", diags)
		}
		m.RegistryIDs = set
	}
	return true, nil
}

func (r *kubernetesClusterResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan kubernetesClusterModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, kubernetesTimeout(plan.Timeouts, "create"))
	defer cancel()
	network := map[string]any{"mode": plan.NetworkMode.ValueString()}
	if knownString(plan.VpcID) {
		network["vpc_id"] = plan.VpcID.ValueString()
	}
	if knownString(plan.SubnetID) {
		network["subnet_id"] = plan.SubnetID.ValueString()
	}
	connectivity := "nat"
	if knownString(plan.Connectivity) {
		connectivity = plan.Connectivity.ValueString()
	}
	pool := plan.NodePool
	body := map[string]any{
		"name":               plan.Name.ValueString(),
		"kubernetes_version": plan.KubernetesVersion.ValueString(),
		"network":            network,
		"connectivity":       connectivity,
		"node_pools": []any{kubernetesPoolBody(
			objectAttributeString(pool, "name"), objectAttributeString(pool, "sku_code"),
			objectInt64(pool, "replicas"), objectObject(pool, "autoscaling", kubernetesAutoscalingType.AttrTypes),
		)},
	}
	if knownString(plan.SiteID) {
		body["site_id"] = plan.SiteID.ValueString()
	}
	if knownString(plan.Tier) {
		body["tier"] = plan.Tier.ValueString()
	}
	// Contract 0.20.0. Sent only when they choose something, so a create without
	// them is the same as before.
	if known(plan.Optimize) && plan.Optimize.ValueBool() {
		body["optimize"] = true
	}
	if ids := kubernetesSetStrings(ctx, plan.RegistryIDs); len(ids) > 0 {
		body["registry_ids"] = ids
	}
	accepted, err := r.client.kubernetesChange(waitCtx, http.MethodPost, kubernetesClustersPath, body)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create Kubernetes cluster", err.Error())
		return
	}
	if accepted.Cluster.ID == "" {
		resp.Diagnostics.AddError("Invalid created Kubernetes cluster response", "The answer carried no cluster id.")
		return
	}
	plan.apply(ctx, accepted.Cluster)
	// Keep the cluster in state before waiting, so a failed or timed-out create can be destroyed.
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	waitErr := r.client.waitKubernetesOperation(waitCtx, accepted.Operation)
	if found, err := r.refresh(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Failed to read created Kubernetes cluster", err.Error())
	} else if found {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	} else if waitErr == nil {
		resp.Diagnostics.AddError("Kubernetes cluster disappeared", "The API no longer lists cluster "+plan.ID.ValueString()+" after its create succeeded.")
	}
	if waitErr != nil {
		resp.Diagnostics.AddError("Kubernetes cluster created but not ready", waitErr.Error())
	}
}

func (r *kubernetesClusterResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state kubernetesClusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, err := r.refresh(ctx, &state)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read Kubernetes cluster", err.Error())
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *kubernetesClusterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state kubernetesClusterModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, kubernetesTimeout(plan.Timeouts, "update"))
	defer cancel()
	id := state.ID.ValueString()
	// fail records what the cluster is now, so state shows the changes that
	// went through before the one that failed.
	fail := func(summary string, err error) {
		if found, readErr := r.refresh(ctx, &state); readErr != nil || !found {
			warnClusterNotReread(resp, readErr)
		}
		resp.Diagnostics.AddError(summary, err.Error())
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	}
	// Each change is its own API operation, in this order: the tier first (Optimize
	// needs HA), then the pool's size, the registries (detaches before attaches,
	// to stay within the registry limit) and Optimize. The delete_* choices and
	// timeouts are only recorded.
	sent := false
	if knownString(plan.Tier) && !plan.Tier.Equal(state.Tier) {
		if err := r.client.upgradeKubernetesTier(waitCtx, id, plan.Tier.ValueString()); err != nil {
			fail("Failed to upgrade the Kubernetes cluster's tier", err)
			return
		}
		sent = true
	}
	if kubernetesSizeChanged(plan.NodePool, state.NodePool) {
		err := r.client.resizeKubernetesNodePool(waitCtx, id, objectString(state.NodePool, "id"),
			objectInt64(plan.NodePool, "replicas"), objectObject(plan.NodePool, "autoscaling", kubernetesAutoscalingType.AttrTypes))
		if err != nil {
			fail("Failed to resize the cluster's node pool", err)
			return
		}
		sent = true
	}
	if known(plan.RegistryIDs) && !plan.RegistryIDs.Equal(state.RegistryIDs) {
		want, have := kubernetesSetStrings(ctx, plan.RegistryIDs), kubernetesSetStrings(ctx, state.RegistryIDs)
		for _, registryID := range have {
			if !slices.Contains(want, registryID) {
				if err := r.client.detachKubernetesRegistry(waitCtx, id, registryID); err != nil {
					fail("Failed to detach a registry from the Kubernetes cluster", err)
					return
				}
				sent = true
			}
		}
		var added []string
		for _, registryID := range want {
			if !slices.Contains(have, registryID) {
				added = append(added, registryID)
			}
		}
		if len(added) > 0 {
			if err := r.client.attachKubernetesRegistries(waitCtx, id, added); err != nil {
				fail("Failed to attach registries to the Kubernetes cluster", err)
				return
			}
			sent = true
		}
	}
	if known(plan.Optimize) && !plan.Optimize.Equal(state.Optimize) {
		if err := r.client.setKubernetesOptimize(waitCtx, id, plan.Optimize.ValueBool()); err != nil {
			fail("Failed to turn Optimize "+map[bool]string{true: "on", false: "off"}[plan.Optimize.ValueBool()]+" for the Kubernetes cluster", err)
			return
		}
		sent = true
	}
	if !sent && req.Plan.Raw.IsFullyKnown() {
		// Only recorded settings changed and ModifyPlan kept the service's
		// values: nothing to send or read.
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	found, err := r.refresh(ctx, &plan)
	if err != nil || !found {
		resp.Diagnostics.AddError("Failed to read updated Kubernetes cluster", fmt.Sprintf("cluster %s: found=%t %v", id, found, err))
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// warnClusterNotReread notes that the cluster could not be read after a failed change,
// so state keeps what it recorded before.
func warnClusterNotReread(resp *resource.UpdateResponse, err error) {
	detail := "The cluster was not found."
	if err != nil {
		detail = err.Error()
	}
	resp.Diagnostics.AddWarning("Kubernetes cluster not read after the failed change", "State keeps what it recorded before the apply: "+detail)
}

// kubernetesSetStrings is a known set's strings, sorted; nil for a null or
// unknown set.
func kubernetesSetStrings(ctx context.Context, set types.Set) []string {
	if !known(set) {
		return nil
	}
	var out []string
	set.ElementsAs(ctx, &out, false)
	sort.Strings(out)
	return out
}

// kubernetesTierChange plans standard to ha in place and refuses ha to
// standard: the API has no downgrade (422 tier_downgrade_unsupported), and
// replacing the cluster for it would delete everything running on it.
type kubernetesTierChange struct{}

func (kubernetesTierChange) Description(context.Context) string {
	return "standard to ha changes in place; ha to standard is refused."
}

func (m kubernetesTierChange) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (kubernetesTierChange) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || !knownString(req.PlanValue) {
		return
	}
	if req.StateValue.ValueString() == "ha" && req.PlanValue.ValueString() == "standard" {
		resp.Diagnostics.AddAttributeError(req.Path, "An HA cluster can't go back to standard",
			"The cluster's tier is ha, and the API has no way back to standard (422 tier_downgrade_unsupported). Set tier = \"ha\" (it may have been upgraded outside Terraform), or destroy the cluster and create a new one to run standard.")
	}
}

var _ resource.ResourceWithModifyPlan = (*kubernetesClusterResource)(nil)

// ModifyPlan keeps the service's values when a change only records settings
// Terraform keeps (the delete_* choices and timeouts), as the first apply
// after an import does. Without it the framework marks state,
// customer_api_endpoint, upgraded_from_standard and the pool's state unknown
// for an update that sends nothing. The other in-place changes (a pool
// resize, the tier upgrade, Optimize and the registries) move them on, and
// every other change replaces the cluster.
func (r *kubernetesClusterResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state kubernetesClusterModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	for _, pair := range [][2]types.String{
		{plan.Name, state.Name}, {plan.SiteID, state.SiteID}, {plan.KubernetesVersion, state.KubernetesVersion},
		{plan.NetworkMode, state.NetworkMode}, {plan.VpcID, state.VpcID}, {plan.SubnetID, state.SubnetID}, {plan.Connectivity, state.Connectivity},
		{objectAttributeString(plan.NodePool, "name"), objectAttributeString(state.NodePool, "name")},
		{objectAttributeString(plan.NodePool, "sku_code"), objectAttributeString(state.NodePool, "sku_code")},
	} {
		if !pair[0].Equal(pair[1]) {
			return // a replacement: the new cluster's values are unknown
		}
	}
	// The cluster stays. A tier that stays keeps upgraded_from_standard; the
	// upgrade moves tier_sku_code to the HA SKU, which the API names.
	if plan.Tier.Equal(state.Tier) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("upgraded_from_standard"), state.UpgradedFromStd)...)
	} else {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("tier_sku_code"), types.StringUnknown())...)
	}
	// An in-place change the API carries out moves the rest on.
	if kubernetesSizeChanged(plan.NodePool, state.NodePool) || !plan.Tier.Equal(state.Tier) ||
		(known(plan.Optimize) && !plan.Optimize.Equal(state.Optimize)) || (known(plan.RegistryIDs) && !plan.RegistryIDs.Equal(state.RegistryIDs)) {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("state"), state.State)...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("customer_api_endpoint"), state.CustomerAPIEndpoint)...)
	if poolState := objectAttribute(state.NodePool, "state"); poolState != nil && objectAttribute(plan.NodePool, "state") != nil {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("node_pool").AtName("state"), poolState)...)
	}
}

func (r *kubernetesClusterResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state kubernetesClusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, kubernetesTimeout(state.Timeouts, "delete"))
	defer cancel()
	id := state.ID.ValueString()
	// KubernetesClusterDelete: sent only when it chooses something, as configured.
	var body any
	if choice := kubernetesClusterDeleteBody(ctx, state); choice != nil {
		body = choice
	}
	accepted, err := r.client.kubernetesChange(waitCtx, http.MethodDelete, kubernetesClusterPath(id), body)
	if IsNotFound(err) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to delete Kubernetes cluster", err.Error())
		return
	}
	if accepted.Operation.ID != "" {
		if err := r.client.waitKubernetesOperation(waitCtx, accepted.Operation); err != nil {
			resp.Diagnostics.AddError("Kubernetes cluster deletion did not finish", err.Error())
			return
		}
	}
	if err := r.client.waitKubernetesClusterGone(waitCtx, id); err != nil {
		resp.Diagnostics.AddError("Kubernetes cluster deletion not confirmed", err.Error())
	}
}

// kubernetesClusterDeleteBody is the KubernetesClusterDelete body for the
// choices saved in state: nil when nothing is chosen, {"all": true} alone for
// delete_all_created_resources, and otherwise only the keys that choose
// something, so a destroy that names no load balancer or volume sends the same
// body as before contract 0.19.0.
func kubernetesClusterDeleteBody(ctx context.Context, state kubernetesClusterModel) map[string]any {
	if state.DeleteAllCreated.ValueBool() {
		return map[string]any{"delete": map[string]any{"all": true}}
	}
	ids := func(set types.Set) []string { return kubernetesSetStrings(ctx, set) }
	vpc, nat := state.DeleteVpc.ValueBool(), state.DeleteNatGateway.ValueBool()
	lbs, volumes := ids(state.DeleteLBIDs), ids(state.DeleteVolumeIDs)
	if !vpc && !nat && len(lbs) == 0 && len(volumes) == 0 {
		return nil
	}
	choice := map[string]any{"vpc": vpc, "nat_gateway": nat}
	if len(lbs) > 0 {
		choice["load_balancers"] = lbs
	}
	if len(volumes) > 0 {
		choice["volumes"] = volumes
	}
	return map[string]any{"delete": choice}
}

func (r *kubernetesClusterResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("delete_vpc"), false)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("delete_nat_gateway"), false)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("delete_all_created_resources"), false)...)
}

func objectAttributeString(object types.Object, name string) types.String {
	if value, ok := objectAttribute(object, name).(types.String); ok {
		return value
	}
	return types.StringNull()
}

// ---------------------------------------------------------------- ibee_kubernetes_node_pool

var (
	_ resource.ResourceWithConfigure   = (*kubernetesNodePoolResource)(nil)
	_ resource.ResourceWithImportState = (*kubernetesNodePoolResource)(nil)
)

type kubernetesNodePoolResource struct{ client *Client }

func NewKubernetesNodePoolResource() resource.Resource { return &kubernetesNodePoolResource{} }

type kubernetesNodePoolModel struct {
	ID          types.String `tfsdk:"id"`
	ClusterID   types.String `tfsdk:"cluster_id"`
	Name        types.String `tfsdk:"name"`
	SKUCode     types.String `tfsdk:"sku_code"`
	Replicas    types.Int64  `tfsdk:"replicas"`
	Autoscaling types.Object `tfsdk:"autoscaling"`
	State       types.String `tfsdk:"state"`
	CPU         types.Int64  `tfsdk:"cpu"`
	MemoryMiB   types.Int64  `tfsdk:"memory_mib"`
	DiskGiB     types.Int64  `tfsdk:"disk_gib"`
	Timeouts    types.Object `tfsdk:"timeouts"`
}

func (r *kubernetesNodePoolResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kubernetes_node_pool"
}

func (r *kubernetesNodePoolResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keepInt := []planmodifier.Int64{int64planmodifier.UseStateForUnknown()}
	resp.Schema = schema.Schema{
		Description: "An extra node pool of a Managed Kubernetes cluster (the first pool is the cluster's node_pool). Create adds the pool to a running cluster and waits for its operation; the API asks Billing about the pool's workers and the plan's VM limit first, and a refusal is shown as the API answers it (402 billing_denied with billing_reason). replicas and autoscaling change in place (a resize: only the workers a larger size adds go to Billing); a new name or sku_code replaces the pool. While another change runs on the cluster the API answers 409 operation_in_progress, and the provider sends the same request again until it is accepted or the timeout ends. Destroy deletes the pool and its workers and waits for the operation. Import with CLUSTER_ID/NODE_POOL_ID." + networkBillingDescription,
		Attributes: map[string]schema.Attribute{
			"id":          schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "Node pool ID."},
			"cluster_id":  schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "The cluster's ID (ibee_kubernetes_cluster.id). The cluster must be running."},
			"name":        schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "Lowercase letters, digits and hyphens, starting with a letter; unique in the cluster. Changing it replaces the pool."},
			"sku_code":    schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "The worker plan's SKU: the code of a cloud VM plan (ibee_compute_plans with vm_type = cloud) at the cluster's site. Every worker, autoscaled ones included, gets this plan. Changing it replaces the pool."},
			"replicas":    schema.Int64Attribute{Optional: true, Description: "A fixed worker count. Set this or autoscaling, not both. Changing it resizes the pool in place."},
			"autoscaling": kubernetesAutoscalingAttribute(),
			"state":       schema.StringAttribute{Computed: true, Description: "provisioning, ready, failed, deleting or deleted."},
			"cpu":         schema.Int64Attribute{Computed: true, PlanModifiers: keepInt, Description: "vCPUs of each worker, when the API reports them."},
			"memory_mib":  schema.Int64Attribute{Computed: true, PlanModifiers: keepInt, Description: "Memory of each worker in MiB, when the API reports it."},
			"disk_gib":    schema.Int64Attribute{Computed: true, PlanModifiers: keepInt, Description: "Disk of each worker in GiB."},
			"timeouts":    kubernetesTimeoutsAttribute(),
		},
	}
}

func (r *kubernetesNodePoolResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = configureResourceClient(req, resp)
}

// apply records the pool as the API lists it; with no pool, values still
// unknown become null.
func (m *kubernetesNodePoolModel) apply(pool *kubernetesNodePoolAPI) {
	if pool == nil {
		for _, value := range []*types.Int64{&m.Replicas, &m.CPU, &m.MemoryMiB, &m.DiskGiB} {
			if value.IsUnknown() {
				*value = types.Int64Null()
			}
		}
		if m.State.IsUnknown() {
			m.State = types.StringNull()
		}
		if m.Autoscaling.IsUnknown() {
			m.Autoscaling = types.ObjectNull(kubernetesAutoscalingType.AttrTypes)
		}
	} else {
		m.ID = types.StringValue(pool.ID)
		m.Name = kubernetesString(pool.Name)
		m.SKUCode = kubernetesString(pool.SKUCode)
		m.Replicas = types.Int64PointerValue(pool.Replicas)
		m.Autoscaling = kubernetesAutoscalingValue(pool.Autoscaling)
		m.State = kubernetesString(pool.State)
		m.CPU = types.Int64PointerValue(pool.CPU)
		m.MemoryMiB = types.Int64PointerValue(pool.MemoryMiB)
		m.DiskGiB = types.Int64PointerValue(pool.DiskGiB)
	}
	if m.Timeouts.IsUnknown() {
		m.Timeouts = types.ObjectNull(kubernetesTimeoutsType.AttrTypes)
	}
}

// refresh reads the pool from its cluster; found is false once the cluster or
// the pool is gone.
func (r *kubernetesNodePoolResource) refresh(ctx context.Context, m *kubernetesNodePoolModel) (bool, error) {
	cluster, found, err := r.client.readKubernetesCluster(ctx, m.ClusterID.ValueString())
	if err != nil || !found {
		return found, err
	}
	pool := cluster.poolByID(m.ID.ValueString())
	if pool == nil || pool.State == "deleted" {
		return false, nil
	}
	m.apply(pool)
	return true, nil
}

func (r *kubernetesNodePoolResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan kubernetesNodePoolModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, kubernetesTimeout(plan.Timeouts, "create"))
	defer cancel()
	clusterID := plan.ClusterID.ValueString()
	accepted, err := r.client.kubernetesChange(waitCtx, http.MethodPost, kubernetesNodePoolsPath(clusterID), kubernetesPoolBody(plan.Name, plan.SKUCode, plan.Replicas, plan.Autoscaling))
	if err != nil {
		resp.Diagnostics.AddError("Failed to create Kubernetes node pool", err.Error())
		return
	}
	poolID := ""
	if accepted.Operation.NodePoolID != nil {
		poolID = *accepted.Operation.NodePoolID
	}
	if poolID == "" {
		if pool := accepted.Cluster.poolByName(plan.Name.ValueString()); pool != nil {
			poolID = pool.ID
		}
	}
	if poolID == "" {
		resp.Diagnostics.AddError("Invalid created Kubernetes node pool response", "The answer carried no node pool id.")
		return
	}
	plan.ID = types.StringValue(poolID)
	plan.apply(accepted.Cluster.poolByID(poolID))
	// Keep the pool in state before waiting, so a failed or timed-out create can be destroyed.
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	waitErr := r.client.waitKubernetesOperation(waitCtx, accepted.Operation)
	if found, err := r.refresh(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Failed to read created Kubernetes node pool", err.Error())
	} else if found {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	} else if waitErr == nil {
		resp.Diagnostics.AddError("Kubernetes node pool disappeared", "The cluster no longer lists node pool "+poolID+" after its create succeeded.")
	}
	if waitErr != nil {
		resp.Diagnostics.AddError("Kubernetes node pool created but not ready", waitErr.Error())
	}
}

func (r *kubernetesNodePoolResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state kubernetesNodePoolModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, err := r.refresh(ctx, &state)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read Kubernetes node pool", err.Error())
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *kubernetesNodePoolResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state kubernetesNodePoolModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.Replicas.Equal(state.Replicas) || !plan.Autoscaling.Equal(state.Autoscaling) {
		waitCtx, cancel := context.WithTimeout(ctx, kubernetesTimeout(plan.Timeouts, "update"))
		defer cancel()
		if err := r.client.resizeKubernetesNodePool(waitCtx, state.ClusterID.ValueString(), state.ID.ValueString(), plan.Replicas, plan.Autoscaling); err != nil {
			resp.Diagnostics.AddError("Failed to resize Kubernetes node pool", err.Error())
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
			return
		}
	} else if req.Plan.Raw.IsFullyKnown() {
		// Only timeouts changed and ModifyPlan kept the service's values.
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	found, err := r.refresh(ctx, &plan)
	if err != nil || !found {
		resp.Diagnostics.AddError("Failed to read updated Kubernetes node pool", fmt.Sprintf("node pool %s: found=%t %v", state.ID.ValueString(), found, err))
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

var _ resource.ResourceWithModifyPlan = (*kubernetesNodePoolResource)(nil)

// ModifyPlan keeps the pool's state when only timeouts change, as the first
// apply after an import does; a resize moves it on and every other change
// replaces the pool.
func (r *kubernetesNodePoolResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state kubernetesNodePoolModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !plan.Replicas.Equal(state.Replicas) || !plan.Autoscaling.Equal(state.Autoscaling) ||
		!plan.ClusterID.Equal(state.ClusterID) || !plan.Name.Equal(state.Name) || !plan.SKUCode.Equal(state.SKUCode) {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("state"), state.State)...)
}

func (r *kubernetesNodePoolResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state kubernetesNodePoolModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, kubernetesTimeout(state.Timeouts, "delete"))
	defer cancel()
	accepted, err := r.client.kubernetesChange(waitCtx, http.MethodDelete, kubernetesNodePoolPath(state.ClusterID.ValueString(), state.ID.ValueString()), nil)
	if IsNotFound(err) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to delete Kubernetes node pool", err.Error())
		return
	}
	if accepted.Operation.ID != "" {
		if err := r.client.waitKubernetesOperation(waitCtx, accepted.Operation); err != nil {
			resp.Diagnostics.AddError("Kubernetes node pool deletion did not finish", err.Error())
		}
	}
}

func (r *kubernetesNodePoolResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	clusterID, poolID, ok := splitImportID(req.ID, "CLUSTER_ID/NODE_POOL_ID", resp)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("cluster_id"), clusterID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), poolID)...)
}
