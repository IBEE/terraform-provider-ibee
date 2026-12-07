package provider

// Kubeconfig access for Managed Kubernetes clusters (contract 0.20.0): who may
// generate kubeconfigs for a cluster (ibee_kubernetes_cluster_access), and the
// kubeconfigs that exist, without their files (ibee_kubernetes_kubeconfigs).
// Both relay the API's answers; no kubeconfig file passes through them.

import (
	"context"
	"net/http"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func kubernetesAccessPath(clusterID string) string {
	return kubernetesClusterPath(clusterID) + "/access"
}

// ---------------------------------------------------------------- ibee_kubernetes_cluster_access

var (
	_ resource.ResourceWithConfigure      = (*kubernetesAccessResource)(nil)
	_ resource.ResourceWithImportState    = (*kubernetesAccessResource)(nil)
	_ resource.ResourceWithValidateConfig = (*kubernetesAccessResource)(nil)
)

type kubernetesAccessResource struct{ client *Client }

func NewKubernetesAccessResource() resource.Resource { return &kubernetesAccessResource{} }

type kubernetesAccessModel struct {
	ClusterID           types.String `tfsdk:"cluster_id"`
	Mode                types.String `tfsdk:"mode"`
	Members             types.Set    `tfsdk:"members"`
	OwnerUserID         types.String `tfsdk:"owner_user_id"`
	RevokedOnLastChange types.Int64  `tfsdk:"revoked_on_last_change"`
}

var kubernetesAccessMemberType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"user_id": types.StringType,
	"role":    types.StringType,
}}

type kubernetesAccessMemberAPI struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

// kubernetesAccessAPI is KubernetesClusterAccess, as GET and PUT .../access answer.
type kubernetesAccessAPI struct {
	Mode        string                      `json:"mode"`
	Members     []kubernetesAccessMemberAPI `json:"members"`
	OwnerUserID *string                     `json:"owner_user_id"`
	Revoked     int64                       `json:"revoked"`
}

func (r *kubernetesAccessResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kubernetes_cluster_access"
}

func (r *kubernetesAccessResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Who may generate kubeconfigs for a Managed Kubernetes cluster (GET and PUT /kubernetes/clusters/{cluster_id}/access). " +
			"The cluster's owner (its creator unless ownership was moved) and the organization's admins may always generate admin kubeconfigs. Other people with write access to the workspace may as mode allows; people with read access never may. " +
			"Only the owner and organization admins may change it: anyone else's token is refused (403 access_forbidden). Each change revokes, at once, the kubeconfigs the new setting no longer allows (revoked_on_last_change counts them); the owner's and organization admins' kubeconfigs are kept. " +
			"A cluster has exactly one access setting, which always exists: create and update set it, and destroy sets it back to owner-only (mode owner, no members), which revokes everyone else's kubeconfigs. Destroying the cluster needs nothing from this resource. Import with the cluster ID. Requires a token with kubernetes.read and kubernetes.write.",
		Attributes: map[string]schema.Attribute{
			"cluster_id": schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}, Description: "The cluster's ID (ibee_kubernetes_cluster.id). Changing it moves management to another cluster: this one is set back to owner-only."},
			"mode": schema.StringAttribute{Required: true, Validators: []validator.String{contractEnum{"owner", "members", "workspace"}},
				Description: "owner: only the owner and organization admins. members: also the people in members, each up to their role. workspace: also every person with write access to the workspace."},
			"members": schema.SetNestedAttribute{
				Optional:    true,
				Description: "With mode members, the people who may generate kubeconfigs, each once, and the most theirs may do (at most 200). The API keeps members in members mode only, so set it only with mode = \"members\".",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"user_id": schema.StringAttribute{Required: true, Description: "The person's user ID in the organization."},
					"role":    schema.StringAttribute{Required: true, Validators: []validator.String{contractEnum{"admin", "read"}}, Description: "admin (cluster-admin) or read (view: no changes, no Secrets)."},
				}},
			},
			"owner_user_id": schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Description: "The cluster's owner. Set it to move ownership to this person; left out, the owner stays and is recorded as the API reports it. Destroy doesn't move ownership back."},
			"revoked_on_last_change": schema.Int64Attribute{Computed: true, Description: "How many kubeconfigs the last create or update revoked, as the API counted them."},
		},
	}
}

func (r *kubernetesAccessResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = configureResourceClient(req, resp)
}

// ValidateConfig checks, at plan time, the shape the API keeps: members in
// members mode only.
func (r *kubernetesAccessResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var mode types.String
	var members types.Set
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("mode"), &mode)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("members"), &members)...)
	if resp.Diagnostics.HasError() || !knownString(mode) || mode.ValueString() == "members" {
		return
	}
	if !members.IsNull() && (members.IsUnknown() || len(members.Elements()) > 0) {
		resp.Diagnostics.AddAttributeError(path.Root("members"), "members needs mode = \"members\"",
			"The API keeps members in members mode only, and drops them for mode "+mode.ValueString()+". Remove members, or set mode = \"members\".")
	}
}

// members is the PUT body's members: nil when none are configured.
func (m kubernetesAccessModel) members(ctx context.Context) []kubernetesAccessMemberAPI {
	if !known(m.Members) {
		return nil
	}
	var rows []struct {
		UserID types.String `tfsdk:"user_id"`
		Role   types.String `tfsdk:"role"`
	}
	m.Members.ElementsAs(ctx, &rows, false)
	out := make([]kubernetesAccessMemberAPI, 0, len(rows))
	for _, row := range rows {
		out = append(out, kubernetesAccessMemberAPI{UserID: row.UserID.ValueString(), Role: row.Role.ValueString()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	return out
}

// apply records the setting as the API answered it. No members and none
// configured stays null.
func (m *kubernetesAccessModel) apply(ctx context.Context, out kubernetesAccessAPI) {
	m.Mode = types.StringValue(out.Mode)
	m.OwnerUserID = types.StringPointerValue(out.OwnerUserID)
	if len(out.Members) == 0 && (m.Members.IsNull() || m.Members.IsUnknown()) {
		m.Members = types.SetNull(kubernetesAccessMemberType)
		return
	}
	values := make([]attr.Value, 0, len(out.Members))
	for _, member := range out.Members {
		values = append(values, types.ObjectValueMust(kubernetesAccessMemberType.AttrTypes, map[string]attr.Value{
			"user_id": types.StringValue(member.UserID), "role": types.StringValue(member.Role),
		}))
	}
	m.Members = types.SetValueMust(kubernetesAccessMemberType, values)
}

// put sends the access setting. owner_user_id goes only when it moves
// ownership: configured and not the owner recorded before.
func (r *kubernetesAccessResource) put(ctx context.Context, plan kubernetesAccessModel, prior types.String) (kubernetesAccessAPI, error) {
	body := map[string]any{"mode": plan.Mode.ValueString()}
	if members := plan.members(ctx); plan.Mode.ValueString() == "members" && members != nil {
		body["members"] = members
	}
	if knownString(plan.OwnerUserID) && !plan.OwnerUserID.Equal(prior) {
		body["owner_user_id"] = plan.OwnerUserID.ValueString()
	}
	var out kubernetesAccessAPI
	err := r.client.do(ctx, http.MethodPut, kubernetesAccessPath(plan.ClusterID.ValueString()), body, &out)
	return out, err
}

func (r *kubernetesAccessResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan kubernetesAccessModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	out, err := r.put(ctx, plan, types.StringNull())
	if err != nil {
		resp.Diagnostics.AddError("Failed to set Kubernetes cluster access", err.Error())
		return
	}
	plan.apply(ctx, out)
	plan.RevokedOnLastChange = types.Int64Value(out.Revoked)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *kubernetesAccessResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state kubernetesAccessModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var out kubernetesAccessAPI
	if err := r.client.do(ctx, http.MethodGet, kubernetesAccessPath(state.ClusterID.ValueString()), nil, &out); err != nil {
		if IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to read Kubernetes cluster access", err.Error())
		return
	}
	state.apply(ctx, out)
	// A read revokes nothing (revoked is 0): keep the last change's count.
	if !known(state.RevokedOnLastChange) {
		state.RevokedOnLastChange = types.Int64Value(0)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *kubernetesAccessResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state kubernetesAccessModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	out, err := r.put(ctx, plan, state.OwnerUserID)
	if err != nil {
		resp.Diagnostics.AddError("Failed to change Kubernetes cluster access", err.Error())
		return
	}
	plan.apply(ctx, out)
	plan.RevokedOnLastChange = types.Int64Value(out.Revoked)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete sets the cluster back to owner-only. A cluster that is gone has no
// access setting left to reset.
func (r *kubernetesAccessResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state kubernetesAccessModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.do(ctx, http.MethodPut, kubernetesAccessPath(state.ClusterID.ValueString()), map[string]any{"mode": "owner"}, nil)
	if err != nil && !IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to set Kubernetes cluster access back to owner-only", err.Error())
	}
}

func (r *kubernetesAccessResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("cluster_id"), req, resp)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("members"), types.SetNull(kubernetesAccessMemberType))...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("revoked_on_last_change"), types.Int64Value(0))...)
}

// ---------------------------------------------------------------- ibee_kubernetes_kubeconfigs

var _ datasource.DataSourceWithConfigure = (*kubernetesKubeconfigsDataSource)(nil)

type kubernetesKubeconfigsDataSource struct{ client *Client }

func NewKubernetesKubeconfigsDataSource() datasource.DataSource {
	return &kubernetesKubeconfigsDataSource{}
}

type kubernetesKubeconfigItemModel struct {
	ID           types.String `tfsdk:"id"`
	Name         types.String `tfsdk:"name"`
	UserID       types.String `tfsdk:"user_id"`
	Role         types.String `tfsdk:"role"`
	Status       types.String `tfsdk:"status"`
	CreatedAt    types.String `tfsdk:"created_at"`
	ExpiresAt    types.String `tfsdk:"expires_at"`
	RevokedAt    types.String `tfsdk:"revoked_at"`
	RevokeReason types.String `tfsdk:"revoke_reason"`
	Removing     types.Bool   `tfsdk:"removing"`
}

type kubernetesKubeconfigsModel struct {
	ClusterID   types.String                    `tfsdk:"cluster_id"`
	CanManage   types.Bool                      `tfsdk:"can_manage"`
	Kubeconfigs []kubernetesKubeconfigItemModel `tfsdk:"kubeconfigs"`
}

type kubernetesKubeconfigItemAPI struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	UserID       string  `json:"user_id"`
	Role         string  `json:"role"`
	Status       string  `json:"status"`
	CreatedAt    string  `json:"created_at"`
	ExpiresAt    string  `json:"expires_at"`
	RevokedAt    *string `json:"revoked_at"`
	RevokeReason *string `json:"revoke_reason"`
	Removing     bool    `json:"removing"`
}

func (d *kubernetesKubeconfigsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kubernetes_kubeconfigs"
}

func (d *kubernetesKubeconfigsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	text := func(description string) dschema.StringAttribute {
		return dschema.StringAttribute{Computed: true, Description: description}
	}
	resp.Schema = dschema.Schema{
		Description: "A Managed Kubernetes cluster's kubeconfigs, newest first, without their files (GET /kubernetes/clusters/{cluster_id}/kubeconfigs): everyone's for someone who may manage the cluster's access (can_manage), the token owner's own otherwise. " +
			"Nothing secret is read or stored: a kubeconfig file is returned only once, when it is generated. Revoke one in the portal's Access tab or with the API (revokeKubernetesKubeconfig). Requires a token with kubernetes.read.",
		Attributes: map[string]dschema.Attribute{
			"cluster_id": dschema.StringAttribute{Required: true, Description: "The cluster's ID (ibee_kubernetes_cluster.id)."},
			"can_manage": dschema.BoolAttribute{Computed: true, Description: "True when the list holds everyone's kubeconfigs; false when only the token owner's own."},
			"kubeconfigs": dschema.ListNestedAttribute{
				Computed:    true,
				Description: "The kubeconfigs, newest first, as the API lists them.",
				NestedObject: dschema.NestedAttributeObject{Attributes: map[string]dschema.Attribute{
					"id":            text("The kubeconfig's ID. Inside the cluster it signs in as the user ibee:kubeconfig:<id>."),
					"name":          text("Its label."),
					"user_id":       text("The person it belongs to."),
					"role":          text("admin (cluster-admin) or read (view)."),
					"status":        text("active, expired or revoked."),
					"created_at":    text("When it was generated (RFC 3339)."),
					"expires_at":    text("When it expires (RFC 3339)."),
					"revoked_at":    text("When it was revoked; null unless revoked."),
					"revoke_reason": text("Why it was revoked, for example user, manager, access_changed or member_removed; null unless revoked."),
					"removing":      dschema.BoolAttribute{Computed: true, Description: "True while a revoke is still being applied in the cluster."},
				}},
			},
		},
	}
}

func (d *kubernetesKubeconfigsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configureDataSource(req, resp)
}

func (d *kubernetesKubeconfigsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m kubernetesKubeconfigsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var out struct {
		CanManage bool                          `json:"can_manage"`
		Items     []kubernetesKubeconfigItemAPI `json:"items"`
	}
	if err := d.client.do(ctx, http.MethodGet, kubernetesClusterPath(m.ClusterID.ValueString())+"/kubeconfigs", nil, &out); err != nil {
		resp.Diagnostics.AddError("Failed to list Kubernetes kubeconfigs", err.Error())
		return
	}
	m.CanManage = types.BoolValue(out.CanManage)
	m.Kubeconfigs = make([]kubernetesKubeconfigItemModel, 0, len(out.Items))
	for _, item := range out.Items {
		m.Kubeconfigs = append(m.Kubeconfigs, kubernetesKubeconfigItemModel{
			ID: types.StringValue(item.ID), Name: types.StringValue(item.Name), UserID: types.StringValue(item.UserID),
			Role: types.StringValue(item.Role), Status: types.StringValue(item.Status),
			CreatedAt: types.StringValue(item.CreatedAt), ExpiresAt: types.StringValue(item.ExpiresAt),
			RevokedAt: types.StringPointerValue(item.RevokedAt), RevokeReason: types.StringPointerValue(item.RevokeReason),
			Removing: types.BoolValue(item.Removing),
		})
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
