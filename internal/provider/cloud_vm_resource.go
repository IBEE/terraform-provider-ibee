package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.ResourceWithImportState    = (*cloudVmResource)(nil)
	_ resource.ResourceWithValidateConfig = (*cloudVmResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*cloudVmResource)(nil)
)

type cloudVmResource struct {
	client *Client
	vmType string
}

func NewCloudVmResource() resource.Resource { return &cloudVmResource{vmType: "cloud"} }
func NewGpuVmResource() resource.Resource   { return &cloudVmResource{vmType: "gpu"} }

// NewVpuVmResource is a VM with one video processing unit (VPU) card: the
// cloud VM operations without resize, billed hourly, Linux only.
func NewVpuVmResource() resource.Resource { return &cloudVmResource{vmType: "vpu"} }
func (r *cloudVmResource) kind() string {
	if r.vmType == "gpu" || r.vmType == "vpu" {
		return r.vmType
	}
	return "cloud"
}
func (r *cloudVmResource) route(id string) string {
	p := "/compute/" + r.kind() + "-vms"
	if id != "" {
		p += "/" + url.PathEscape(id)
	}
	return p
}

// vmCommon is every VM kind's settings; each kind adds its card fields.
type vmCommon struct {
	ID              types.String `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	SiteID          types.String `tfsdk:"site_id"`
	PlanID          types.String `tfsdk:"plan_id"`
	BillingInterval types.String `tfsdk:"billing_interval"`
	TemplateID      types.String `tfsdk:"template_id"`
	OsDistro        types.String `tfsdk:"os_distro"`
	OsType          types.String `tfsdk:"os_type"`
	Cpu             types.Int64  `tfsdk:"cpu"`
	RamMb           types.Int64  `tfsdk:"ram_mb"`
	DiskGb          types.Int64  `tfsdk:"disk_gb"`
	Status          types.String `tfsdk:"status"`
	PublicIP        types.String `tfsdk:"public_ip"`
	PrivateIP       types.String `tfsdk:"private_ip"`
	PublicIPAction  types.String `tfsdk:"delete_public_ip_action"`
	// ReservedIPCatalog is sent as reserved_ip_billing_catalog with public_ip_action reserve.
	ReservedIPCatalog types.String `tfsdk:"delete_reserved_ip_billing_catalog"`
	SSHKeyIDs         types.Set    `tfsdk:"ssh_key_ids"`
	Tags              types.Set    `tfsdk:"tags"`
}

// cloudVmModel is the state of ibee_cloud_vm and ibee_gpu_vm, and the working
// model of every kind: a VPU VM's card fields ride along untagged.
type cloudVmModel struct {
	vmCommon
	GpuCount types.Int64  `tfsdk:"gpu_count"`
	GpuModel types.String `tfsdk:"gpu_model"`
	VpuCount types.Int64  `tfsdk:"-"`
	VpuModel types.String `tfsdk:"-"`
}

// vpuVmModel is the state of ibee_vpu_vm.
type vpuVmModel struct {
	vmCommon
	VpuCount types.Int64  `tfsdk:"vpu_count"`
	VpuModel types.String `tfsdk:"vpu_model"`
}

// vmModelSource is a plan or state the model is read from.
type vmModelSource interface {
	Get(context.Context, any) diag.Diagnostics
}

// get reads this kind's state shape into the working model.
func (r *cloudVmResource) get(ctx context.Context, src vmModelSource, m *cloudVmModel) diag.Diagnostics {
	if r.kind() != "vpu" {
		return src.Get(ctx, m)
	}
	var v vpuVmModel
	d := src.Get(ctx, &v)
	*m = cloudVmModel{vmCommon: v.vmCommon, GpuCount: types.Int64Null(), GpuModel: types.StringNull(), VpuCount: v.VpuCount, VpuModel: v.VpuModel}
	return d
}

// set writes the working model in this kind's state shape.
func (r *cloudVmResource) set(ctx context.Context, state *tfsdk.State, m *cloudVmModel) diag.Diagnostics {
	if r.kind() != "vpu" {
		return state.Set(ctx, m)
	}
	return state.Set(ctx, &vpuVmModel{vmCommon: m.vmCommon, VpuCount: m.VpuCount, VpuModel: m.VpuModel})
}

type cloudVmAPI struct {
	VmID           string              `json:"vm_id"`
	ID             string              `json:"id"`
	MongoID        string              `json:"_id"`
	Name           string              `json:"name"`
	Status         string              `json:"status"`
	PublicIP       *string             `json:"public_ip"`
	PrivateIP      *string             `json:"private_ip"`
	SiteID         *string             `json:"site_id"`
	PlanID         *string             `json:"plan_id"`
	TemplateID     *string             `json:"template_id"`
	OsDistro       string              `json:"os_distro"`
	OsType         string              `json:"os_type"`
	Cpu            int64               `json:"cpu"`
	RamMb          int64               `json:"ram_mb"`
	DiskGb         int64               `json:"disk_gb"`
	GpuCount       int64               `json:"gpu_count"`
	GpuModel       *string             `json:"gpu_model"`
	VpuCount       int64               `json:"vpu_count"`
	VpuModel       *string             `json:"vpu_model"`
	SSHKeyIDs      *[]string           `json:"ssh_key_ids"`
	Tags           *[]string           `json:"tags"`
	BillingCatalog *computeBillingTerm `json:"billing_catalog"`
}

func (v *cloudVmAPI) identifier() string {
	if v.VmID != "" {
		return v.VmID
	}
	if v.ID != "" {
		return v.ID
	}
	return v.MongoID
}
func (r *cloudVmResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_" + r.kind() + "_vm"
}
func (r *cloudVmResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	required := func(description string) schema.StringAttribute {
		return schema.StringAttribute{Required: true, Description: description, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}}
	}
	// The VM read does not return site_id or template_id: an import leaves
	// them null and the next apply only records them.
	createOnly := func(description string) schema.StringAttribute {
		return schema.StringAttribute{Required: true, Description: description + " A change replaces the VM. The VM read does not return it, so after an import the next apply only records it.", PlanModifiers: []planmodifier.String{recordedOrReplace()}}
	}
	attributes := map[string]schema.Attribute{
		"id":   schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
		"name": required("VM name."), "site_id": createOnly("Placement site from ibee_sites."), "template_id": createOnly("Image template from ibee_images."), "os_distro": required("Image OS distribution."), "os_type": required("Operating system family, such as linux or windows."),
		"plan_id":          schema.StringAttribute{Required: true, Description: "Plan from ibee_compute_plans. Create sends the plan's cpu, ram_mb and disk_gb. A change resizes the VM in place through the resize operation, which sends the new plan's cpu, ram_mb, disk_gb and billing_catalog with the VM's billing_interval term merged in; the API refuses changes it cannot make. The VM read does not return plan_id, so the provider records the plan of the last successful create or resize. After an import the first apply records the configured plan, resizing only when its cpu, ram_mb or disk_gb differ from the VM's."},
		"billing_interval": schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: []planmodifier.String{billingIntervalDefault(), billingIntervalReplace()}, Description: "Billing term: HOURLY (default for new VMs) or MONTHLY, a one-month commitment. Create copies the plan's billing_catalog and merges in the matching entry of its billing_options; the API checks the selection. Omitting it on an existing VM keeps the recorded term. No API operation changes the term, so changing it replaces the VM; the API refuses to delete or resize a committed VM (409 VM_COMMITTED) and deleting a VM does not cancel contractual charges."},
		"cpu":              schema.Int64Attribute{Computed: true}, "ram_mb": schema.Int64Attribute{Computed: true}, "disk_gb": schema.Int64Attribute{Computed: true}, "gpu_count": schema.Int64Attribute{Computed: true}, "gpu_model": schema.StringAttribute{Computed: true},
		"status": schema.StringAttribute{Computed: true}, "public_ip": schema.StringAttribute{Computed: true}, "private_ip": schema.StringAttribute{Computed: true},
		"delete_public_ip_action":            schema.StringAttribute{Optional: true, Description: "What destroy does with the VM's public IP. release and reserve are sent as public_ip_action for an automatically assigned public IP: release (the address goes with the VM) or reserve (it becomes a Reserved IP in the workspace, which keeps billing until you release it; needs delete_reserved_ip_billing_catalog). keep sends no IP choice (the delete has no body): the VM's IP is already a Reserved IP and stays reserved, or the VM has no automatically assigned public IP; the API refuses release and reserve for such a VM with 400, and refuses keep (no choice) for a VM with an automatically assigned public IP. A kept Reserved IP keeps billing until you release it from Reserved IPs. There is no default: the choice is yours, and destroy (or a change that replaces the VM) fails before calling the API while it is unset. Destroy uses the value saved in state, so set it and apply before destroying; changing it sends nothing to the API. An import leaves it unset; adding it then is an in-place change that only records it."},
		"delete_reserved_ip_billing_catalog": schema.StringAttribute{Optional: true, Description: "Billing catalog entry of the Reserved IP that delete_public_ip_action = \"reserve\" creates, as a JSON object with its sku_id, copied unchanged from the IBEE Billing catalog (the provider never makes up prices or SKUs). Sent as reserved_ip_billing_catalog on destroy; required with reserve and checked at plan time. The API decides whether it is valid. Changing it sends nothing to the API."},
		"ssh_key_ids":                        schema.SetAttribute{Optional: true, Computed: true, ElementType: types.StringType, PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()}, Description: "Existing SSH key IDs, as the portal lists them. Changes are applied in place through the VM access operation (keys are added before others are removed)."},
		"tags":                               schema.SetAttribute{Optional: true, Computed: true, ElementType: types.StringType, PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown(), setplanmodifier.RequiresReplace()}, Description: "VM tags. Changes replace the VM because the public API has no tag update operation."},
	}
	description := "A " + r.kind() + " VM. A plan_id change resizes the VM in place and an ssh_key_ids change updates its access in place; the API decides whether a change is allowed. Other configuration changes replace the VM. Imports use the VM ID; the VM read does not return site_id, template_id, plan_id or (for older VMs) billing_interval, so the first apply after an import records them without changing the VM (it resizes only when the configured plan's cpu, ram_mb and disk_gb differ from the VM's)."
	if r.kind() == "vpu" {
		description = "A VPU VM: a Linux VM with one dedicated video processing unit (VPU) card of its plan's model, billed hourly. VPU VMs cannot be resized, so a plan_id change replaces the VM; an ssh_key_ids change updates its access in place. Other configuration changes replace the VM too. Imports use the VM ID; the VM read does not return site_id, template_id, plan_id or (for older VMs) billing_interval, so the first apply after an import records them without changing the VM (it fails if the configured plan's cpu, ram_mb and disk_gb differ from the VM's)."
		delete(attributes, "gpu_count")
		delete(attributes, "gpu_model")
		attributes["vpu_count"] = schema.Int64Attribute{Computed: true, Description: "VPU cards on the VM: always 1."}
		attributes["vpu_model"] = schema.StringAttribute{Computed: true, Description: "The plan's VPU card model, such as quadra-t1u or t408-u2."}
		attributes["plan_id"] = schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{recordedOrReplace()}, Description: "VPU plan from ibee_compute_plans with vm_type = \"vpu\". Create sends the plan's cpu, ram_mb, disk_gb, vpu_model and billing_catalog. VPU VMs cannot be resized, so a change replaces the VM. The VM read does not return plan_id; after an import the first apply records the configured plan."}
		attributes["billing_interval"] = schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: []planmodifier.String{billingIntervalDefault(), billingIntervalReplace()}, Description: "Billing term. VPU VMs are billed hourly only: HOURLY is the default and the API refuses any other term."}
		attributes["os_type"] = schema.StringAttribute{Required: true, Description: "Operating system family: linux (VPU VMs run Linux only).", PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}}
		attributes["template_id"] = createOnly("VPU image template from ibee_images with vm_type = \"vpu\".")
	}
	resp.Schema = schema.Schema{Description: description, Attributes: attributes}
}

// defaultBillingInterval is the term a new VM is created with when none is configured.
const defaultBillingInterval = "HOURLY"

// missingPublicIPAction explains why a destroy stops before calling the API.
const missingPublicIPAction = "Set delete_public_ip_action to \"release\" (the address goes with the VM), \"reserve\" (it becomes a Reserved IP that keeps billing; also set delete_reserved_ip_billing_catalog) or \"keep\" (send no IP choice: the VM's IP is already a Reserved IP and stays reserved), run terraform apply to record it, then destroy again. The provider has no default because the choice decides whether you keep a billable IP; nothing was sent to the API."

// keepPublicIP is the delete_public_ip_action that sends no public_ip_action:
// the contract's delete with no body, for a VM whose IP is already a Reserved IP.
const keepPublicIP = "keep"

// ValidateConfig checks, at plan time, that reserve comes with the Reserved
// IP's billing catalog: the API requires reserved_ip_billing_catalog with it.
func (r *cloudVmResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var action, catalog types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("delete_public_ip_action"), &action)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("delete_reserved_ip_billing_catalog"), &catalog)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if known(catalog) {
		if _, err := decodeRecoveryCatalog(catalog.ValueString()); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("delete_reserved_ip_billing_catalog"), "Invalid delete_reserved_ip_billing_catalog", "delete_reserved_ip_billing_catalog must be one JSON object, such as jsonencode({ sku_id = \"...\" }), copied from the Billing catalog.")
		}
	}
	if known(action) && action.ValueString() == "reserve" && catalog.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("delete_reserved_ip_billing_catalog"), "Missing delete_reserved_ip_billing_catalog", "delete_public_ip_action = \"reserve\" turns the VM's public IP into a billed Reserved IP, and the API requires that Reserved IP's billing catalog (reserved_ip_billing_catalog with its sku_id). Copy it from the IBEE Billing catalog into delete_reserved_ip_billing_catalog, or use \"release\".")
	}
}

// ModifyPlan stops a destroy plan for a VM without a recorded
// delete_public_ip_action, so nothing (not even its dependents) is destroyed
// before the customer chooses. Delete checks again for other paths, such as
// a replacement.
func (r *cloudVmResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || !req.Plan.Raw.IsNull() {
		return
	}
	var action types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("delete_public_ip_action"), &action)...)
	if !resp.Diagnostics.HasError() && !known(action) {
		resp.Diagnostics.AddAttributeError(path.Root("delete_public_ip_action"), "Missing delete_public_ip_action", missingPublicIPAction)
	}
}

// billingIntervalDefault plans HOURLY for a new VM without a configured term.
// An existing VM without one keeps its recorded term, so a VM created before
// the default existed is never replaced for it.
func billingIntervalDefault() planmodifier.String {
	return billingIntervalDefaultModifier{}
}

type billingIntervalDefaultModifier struct{}

func (billingIntervalDefaultModifier) Description(context.Context) string {
	return "Defaults to HOURLY for a new VM; an existing VM keeps its recorded term."
}
func (m billingIntervalDefaultModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}
func (billingIntervalDefaultModifier) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if !req.ConfigValue.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	if req.State.Raw.IsNull() {
		resp.PlanValue = types.StringValue(defaultBillingInterval)
		return
	}
	resp.PlanValue = req.StateValue
}

// A term the API never reported (legacy or imported VM) only records the
// configured value; a change to a known term replaces the VM.
func billingIntervalReplace() planmodifier.String {
	return stringplanmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
		resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown() && !req.PlanValue.Equal(req.StateValue)
	}, "Changing a known billing term replaces the VM.", "Changing a known billing term replaces the VM.")
}
func (r *cloudVmResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("expected *Client, got %T", req.ProviderData))
		return
	}
	r.client = c
}
func (r *cloudVmResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan cloudVmModel
	resp.Diagnostics.Append(r.get(ctx, req.Plan, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.BillingInterval.ValueString() == "" {
		plan.BillingInterval = types.StringValue(defaultBillingInterval)
	}
	p, err := r.targetPlan(ctx, plan.SiteID.ValueString(), plan.PlanID.ValueString(), plan.BillingInterval.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to resolve compute plan", err.Error())
		return
	}
	body := map[string]any{"name": plan.Name.ValueString(), "site_id": plan.SiteID.ValueString(), "os_distro": plan.OsDistro.ValueString(), "os_type": plan.OsType.ValueString(), "template_id": plan.TemplateID.ValueString(), "cpu": p.Cpu, "ram_mb": p.RamMb, "disk_gb": p.DiskGb, "plan_id": p.PlanID, "billing_catalog": p.BillingCatalog}
	for key, set := range map[string]types.Set{"ssh_key_ids": plan.SSHKeyIDs, "tags": plan.Tags} {
		if set.IsNull() || set.IsUnknown() {
			continue
		}
		var values []string
		resp.Diagnostics.Append(set.ElementsAs(ctx, &values, false)...)
		body[key] = values
	}
	if resp.Diagnostics.HasError() {
		return
	}
	switch r.kind() {
	case "gpu":
		body["gpu_count"] = p.GpuCount
		body["gpu_model"] = p.GpuModel
	case "vpu":
		body["vpu_count"] = p.VpuCount
		body["vpu_model"] = p.VpuModel
	}
	var accepted operationAccepted
	if err := r.client.doH(ctx, http.MethodPost, r.route(""), map[string]string{"X-Idempotency-Key": idempotencyKey()}, body, &accepted); err != nil {
		resp.Diagnostics.AddError("Failed to create VM", err.Error())
		return
	}
	if accepted.VmID == "" {
		resp.Diagnostics.AddError("Invalid VM create response", "API returned no vm_id. Check the portal before retrying to avoid duplicate infrastructure.")
		return
	}
	plan.ID = types.StringValue(accepted.VmID)
	plan.Cpu = types.Int64Value(p.Cpu)
	plan.RamMb = types.Int64Value(p.RamMb)
	plan.DiskGb = types.Int64Value(p.DiskGb)
	plan.GpuCount = types.Int64Value(p.GpuCount)
	plan.GpuModel = types.StringValue(p.GpuModel)
	plan.VpuCount = types.Int64Value(p.VpuCount)
	plan.VpuModel = types.StringValue(p.VpuModel)
	plan.Status = types.StringValue(accepted.Status)
	plan.PublicIP = types.StringNull()
	plan.PrivateIP = types.StringNull()
	if plan.SSHKeyIDs.IsUnknown() {
		plan.SSHKeyIDs = types.SetNull(types.StringType)
	}
	if plan.Tags.IsUnknown() {
		plan.Tags = types.SetNull(types.StringType)
	}
	resp.Diagnostics.Append(r.set(ctx, &resp.State, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if accepted.OperationID == "" {
		resp.Diagnostics.AddError("Invalid VM create response", "API returned no operation_id; VM identity is retained for recovery.")
		return
	}
	if err := r.client.waitOperation(ctx, accepted.OperationID, 0); err != nil {
		resp.Diagnostics.AddError("VM create did not complete", err.Error())
		return
	}
	if err := r.refresh(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Failed to refresh created VM", err.Error())
		return
	}
	resp.Diagnostics.Append(r.set(ctx, &resp.State, &plan)...)
}

// targetPlan reads the plan from the compute catalog and builds the
// ComputeBillingSelection VM create sends: the plan's billing_catalog with the
// chosen billing_options entry merged in.
func (r *cloudVmResource) targetPlan(ctx context.Context, siteID, planID, interval string) (*computePlan, error) {
	p, err := r.client.findPlanForTerm(ctx, r.kind(), siteID, planID, "", interval)
	if err != nil {
		return nil, err
	}
	if err := p.selectBillingTerm(interval); err != nil {
		return nil, err
	}
	return p, nil
}

// submit sends one VM action and waits for its operation.
func (r *cloudVmResource) submit(ctx context.Context, method, id, action string, body map[string]any) error {
	var accepted operationAccepted
	if err := r.client.doH(ctx, method, r.route(id)+"/actions/"+action, map[string]string{"X-Idempotency-Key": idempotencyKey()}, body, &accepted); err != nil {
		return err
	}
	if accepted.OperationID == "" {
		return fmt.Errorf("API accepted the %s request but returned no operation_id", action)
	}
	return r.client.waitOperation(ctx, accepted.OperationID, 0)
}

// resize moves the VM to another plan in place. The resize operation takes the
// target plan's cpu, ram_mb and disk_gb and its billing_catalog with the VM's
// billing term merged in, as create does (contract 0.10.0); the compute engine
// refuses a resize without the catalog. The API runs its own precheck, stops and
// starts the VM when it must, and answers with an error otherwise.
func (r *cloudVmResource) resize(ctx context.Context, state cloudVmModel, planID string) error {
	interval := state.BillingInterval.ValueString()
	if interval == "" {
		interval = defaultBillingInterval
	}
	p, err := r.targetPlan(ctx, state.SiteID.ValueString(), planID, interval)
	if err != nil {
		return err
	}
	body := map[string]any{"cpu": p.Cpu, "ram_mb": p.RamMb, "disk_gb": p.DiskGb, "billing_catalog": p.BillingCatalog}
	return r.submit(ctx, http.MethodPost, state.ID.ValueString(), "resize", body)
}

// changePlan resizes the VM to planID. An imported VM has no recorded plan:
// when the VM already has the plan's cpu, ram_mb and disk_gb there is nothing
// to resize (the API refuses a resize to the current values with 409), so the
// plan is only recorded.
func (r *cloudVmResource) changePlan(ctx context.Context, state cloudVmModel, planID string) error {
	if state.PlanID.IsNull() && known(state.Cpu) && known(state.RamMb) && known(state.DiskGb) {
		interval := state.BillingInterval.ValueString()
		if interval == "" {
			interval = defaultBillingInterval
		}
		p, err := r.targetPlan(ctx, state.SiteID.ValueString(), planID, interval)
		if err != nil {
			return err
		}
		if p.Cpu == state.Cpu.ValueInt64() && p.RamMb == state.RamMb.ValueInt64() && p.DiskGb == state.DiskGb.ValueInt64() {
			return nil
		}
	}
	if r.kind() == "vpu" {
		// The plan modifier replaces a VPU VM whose recorded plan changes; this
		// is an imported VM whose configured plan is not its size.
		return fmt.Errorf("plan %q does not match the VM's cpu, ram_mb and disk_gb, and VPU VMs cannot be resized: set plan_id to the VM's plan; nothing was sent to the API", planID)
	}
	return r.resize(ctx, state, planID)
}

// updateSSHKeys adds new keys before removing old ones through the access operation.
func (r *cloudVmResource) updateSSHKeys(ctx context.Context, id string, from, to types.Set) error {
	var before, after []string
	if d := from.ElementsAs(ctx, &before, false); d.HasError() {
		return fmt.Errorf("invalid SSH key state")
	}
	if d := to.ElementsAs(ctx, &after, false); d.HasError() {
		return fmt.Errorf("invalid SSH key configuration")
	}
	for _, change := range []struct {
		mode string
		ids  []string
	}{{"add", setDifference(after, before)}, {"remove", setDifference(before, after)}} {
		if len(change.ids) == 0 {
			continue
		}
		if err := r.submit(ctx, http.MethodPatch, id, "access", map[string]any{"ssh_key_mode": change.mode, "ssh_key_ids": change.ids}); err != nil {
			return fmt.Errorf("%s SSH keys: %w", change.mode, err)
		}
	}
	return nil
}

func setDifference(values, minus []string) []string {
	skip := make(map[string]bool, len(minus))
	for _, v := range minus {
		skip[v] = true
	}
	var out []string
	for _, v := range values {
		if !skip[v] {
			out = append(out, v)
		}
	}
	return out
}
func (r *cloudVmResource) refresh(ctx context.Context, state *cloudVmModel) error {
	var vm cloudVmAPI
	if err := r.client.do(ctx, http.MethodGet, r.route(state.ID.ValueString()), nil, &vm); err != nil {
		return err
	}
	if vm.identifier() == "" {
		return fmt.Errorf("VM response has no id")
	}
	// The term is whatever the API reports; a read without one keeps the recorded value.
	if vm.BillingCatalog != nil && vm.BillingCatalog.BillingInterval != "" {
		state.BillingInterval = types.StringValue(vm.BillingCatalog.BillingInterval)
	} else if state.BillingInterval.IsUnknown() {
		state.BillingInterval = types.StringNull()
	}
	// Fields the read omits keep their recorded value.
	keep := func(target *types.String, value *string) {
		if value != nil {
			*target = types.StringValue(*value)
		} else if target.IsUnknown() {
			*target = types.StringNull()
		}
	}
	keep(&state.Name, &vm.Name)
	keep(&state.SiteID, vm.SiteID)
	keep(&state.PlanID, vm.PlanID)
	keep(&state.TemplateID, vm.TemplateID)
	if vm.OsType != "" {
		state.OsType = types.StringValue(vm.OsType)
	}
	if vm.OsDistro != "" {
		state.OsDistro = types.StringValue(vm.OsDistro)
	}
	state.Cpu = types.Int64Value(vm.Cpu)
	state.RamMb = types.Int64Value(vm.RamMb)
	state.DiskGb = types.Int64Value(vm.DiskGb)
	state.GpuCount = types.Int64Value(vm.GpuCount)
	state.GpuModel = types.StringPointerValue(vm.GpuModel)
	state.VpuCount = types.Int64Value(vm.VpuCount)
	state.VpuModel = types.StringPointerValue(vm.VpuModel)
	state.Status = types.StringValue(vm.Status)
	state.PublicIP = types.StringPointerValue(vm.PublicIP)
	state.PrivateIP = types.StringPointerValue(vm.PrivateIP)
	for _, field := range []struct {
		target *types.Set
		value  *[]string
	}{{&state.SSHKeyIDs, vm.SSHKeyIDs}, {&state.Tags, vm.Tags}} {
		if field.value == nil {
			if field.target.IsUnknown() {
				*field.target = types.SetNull(types.StringType)
			}
			continue
		}
		values, d := types.SetValueFrom(ctx, types.StringType, *field.value)
		if d.HasError() {
			return fmt.Errorf("invalid list in VM response: %v", d)
		}
		*field.target = values
	}
	return nil
}
func (r *cloudVmResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state cloudVmModel
	resp.Diagnostics.Append(r.get(ctx, req.State, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.refresh(ctx, &state); err != nil {
		if IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to read VM", err.Error())
		return
	}
	resp.Diagnostics.Append(r.set(ctx, &resp.State, &state)...)
}
func (r *cloudVmResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state cloudVmModel
	resp.Diagnostics.Append(r.get(ctx, req.Plan, &plan)...)
	resp.Diagnostics.Append(r.get(ctx, req.State, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.BillingInterval.IsUnknown() {
		state.BillingInterval = plan.BillingInterval
	}
	state.PublicIPAction = plan.PublicIPAction
	state.ReservedIPCatalog = plan.ReservedIPCatalog
	// Values the VM read does not return are null after an import; the plan
	// can only change them here when nothing was recorded (any other change
	// replaces the VM), so record them.
	for _, field := range []struct{ state, plan *types.String }{{&state.SiteID, &plan.SiteID}, {&state.TemplateID, &plan.TemplateID}} {
		if field.state.IsNull() {
			*field.state = *field.plan
		}
	}
	// Each completed change is saved before the next one starts.
	save := func(summary string, err error) bool {
		if err != nil {
			resp.Diagnostics.AddError(summary, err.Error())
			return false
		}
		if err := r.refresh(ctx, &state); err != nil {
			resp.Diagnostics.AddError("Failed to refresh VM", err.Error())
			return false
		}
		resp.Diagnostics.Append(r.set(ctx, &resp.State, &state)...)
		return !resp.Diagnostics.HasError()
	}
	if !plan.PlanID.Equal(state.PlanID) {
		// The VM read has no plan_id: record the plan once the resize (or,
		// after an import, the check that the VM already has its shape) succeeds.
		err := r.changePlan(ctx, state, plan.PlanID.ValueString())
		if err == nil {
			state.PlanID = plan.PlanID
		}
		if !save("Failed to resize VM", err) {
			return
		}
	}
	if known(plan.SSHKeyIDs) && !plan.SSHKeyIDs.Equal(state.SSHKeyIDs) && !save("Failed to update VM SSH keys", r.updateSSHKeys(ctx, state.ID.ValueString(), state.SSHKeyIDs, plan.SSHKeyIDs)) {
		return
	}
	save("Failed to refresh VM", nil)
}
func (r *cloudVmResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state cloudVmModel
	resp.Diagnostics.Append(r.get(ctx, req.State, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// The customer's choice is required; without it nothing is sent.
	action := state.PublicIPAction.ValueString()
	if action == "" {
		resp.Diagnostics.AddAttributeError(path.Root("delete_public_ip_action"), "Missing delete_public_ip_action", missingPublicIPAction)
		return
	}
	// keep: the VM's IP is already a Reserved IP (or it has none), so the
	// delete carries no body, as the contract says; the address stays reserved.
	var body any
	if action != keepPublicIP {
		body = map[string]any{"public_ip_action": action}
	}
	if catalog, err := recoveryCatalogBody(state.ReservedIPCatalog); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("delete_reserved_ip_billing_catalog"), "Invalid delete_reserved_ip_billing_catalog", err.Error()+"; nothing was sent to the API.")
		return
	} else if action == "reserve" {
		if catalog == nil {
			resp.Diagnostics.AddAttributeError(path.Root("delete_reserved_ip_billing_catalog"), "Missing delete_reserved_ip_billing_catalog", "delete_public_ip_action = \"reserve\" needs the Reserved IP's billing catalog: set delete_reserved_ip_billing_catalog and apply, then destroy again. Nothing was sent to the API.")
			return
		}
		body.(map[string]any)["reserved_ip_billing_catalog"] = catalog
	}
	var accepted operationAccepted
	err := r.client.doH(ctx, http.MethodDelete, r.route(state.ID.ValueString()), map[string]string{"X-Idempotency-Key": idempotencyKey()}, body, &accepted)
	if IsNotFound(err) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to delete VM", err.Error())
		return
	}
	if accepted.OperationID == "" {
		resp.Diagnostics.AddError("Invalid VM delete response", "API returned no operation_id; VM remains tracked until deletion can be confirmed.")
		return
	}
	if err := r.client.waitOperation(ctx, accepted.OperationID, 0); err != nil {
		resp.Diagnostics.AddError("VM delete did not complete", err.Error())
	}
}
func (r *cloudVmResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
