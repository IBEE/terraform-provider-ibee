package provider

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.ResourceWithConfigure   = (*apiTokenResource)(nil)
	_ resource.ResourceWithImportState = (*apiTokenResource)(nil)
)

const apiTokensPath = "/api-tokens"

func apiTokenPath(tokenID string) string { return "/api-tokens/" + url.PathEscape(tokenID) }

type apiTokenResource struct{ client *Client }

func NewApiTokenResource() resource.Resource { return &apiTokenResource{} }

type apiTokenModel struct {
	ID             types.String `tfsdk:"id"`
	Name           types.String `tfsdk:"name"`
	Description    types.String `tfsdk:"description"`
	Scopes         types.Set    `tfsdk:"scopes"`
	WorkspaceIDs   types.Set    `tfsdk:"workspace_ids"`
	ExpiresAt      types.String `tfsdk:"expires_at"`
	Token          types.String `tfsdk:"token"`
	Status         types.String `tfsdk:"status"`
	TokenPrefix    types.String `tfsdk:"token_prefix"`
	WorkspaceScope types.String `tfsdk:"workspace_scope"`
	CreatedAt      types.String `tfsdk:"created_at"`
	LastUsedAt     types.String `tfsdk:"last_used_at"`
}

// apiTokenAPI is the public API's ApiToken object; only the create answer
// carries token.
type apiTokenAPI struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Description    *string  `json:"description"`
	Scopes         []string `json:"scopes"`
	WorkspaceScope string   `json:"workspace_scope"`
	WorkspaceIDs   []string `json:"workspace_ids"`
	Status         string   `json:"status"`
	TokenPrefix    string   `json:"token_prefix"`
	ExpiresAt      *string  `json:"expires_at"`
	LastUsedAt     *string  `json:"last_used_at"`
	CreatedAt      string   `json:"created_at"`
	Token          string   `json:"token"`
}

func (r *apiTokenResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_api_token"
}

func (r *apiTokenResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	keepOrReplace := []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "An IBEE API token, created with the provider's own API token (which needs the api-tokens.write scope). The new token never gets more access than the token that creates it: its scopes must be ones the calling token holds, its workspaces ones the calling token can use, and its expiry no later than the calling token's; the API refuses anything else with 403 (scope_not_held, workspace_not_held or expiry_exceeds_parent). The API has no token update, so every argument change replaces the token (the old one is revoked). The token value is returned once, at creation, and kept in Terraform state: it is sensitive (hidden in plan output) but stored in plain text in the state file, so keep state in a remote backend that encrypts it at rest and limits who can read it. Reads never return the value; imports leave it null. A token deleted or revoked outside Terraform leaves state. Destroy revokes the token. Import with the token ID.",
		Attributes: map[string]schema.Attribute{
			"id":          schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "Token ID (cred_...)."},
			"name":        schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "Token name, 1 to 100 characters."},
			"description": schema.StringAttribute{Optional: true, PlanModifiers: replace, Description: "Description, up to 500 characters."},
			"scopes": schema.SetAttribute{Required: true, ElementType: types.StringType, PlanModifiers: []planmodifier.Set{setplanmodifier.RequiresReplace()},
				Description: "Scopes the token grants, such as vm.read. Each must be a scope the calling token holds; the ibee_api_token_scopes data source lists them."},
			"workspace_ids": schema.SetAttribute{Optional: true, Computed: true, ElementType: types.StringType, PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown(), setplanmodifier.RequiresReplace()}, Validators: []validator.Set{nonEmptySet{}},
				Description: "Workspaces the token may use. When omitted, the token gets the calling token's workspaces, and the API's answer is recorded (empty when workspace_scope is all)."},
			"expires_at": schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: keepOrReplace, Validators: []validator.String{rfc3339String{}},
				Description: "Expiry time in RFC 3339 format, such as 2027-06-30T00:00:00Z. When omitted, the token gets the calling token's expiry (or none), and the API's answer is recorded."},
			"token":           schema.StringAttribute{Computed: true, Sensitive: true, PlanModifiers: keep, Description: "The token value (ibee_...), returned once at creation and stored in state. Null after import."},
			"status":          schema.StringAttribute{Computed: true, Description: "active or expired."},
			"token_prefix":    schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "The start of the token value, shown in the portal to recognise the token."},
			"workspace_scope": schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "all (every workspace in the organization) or selected (workspace_ids)."},
			"created_at":      schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "Creation time."},
			"last_used_at":    schema.StringAttribute{Computed: true, Description: "Time the token was last used, or null."},
		},
	}
}

func (r *apiTokenResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = configureResourceClient(req, resp)
}

// apply records the API's answer. Recorded description and expires_at text is
// kept when the API answers the same value in another form, so a refresh never
// plans a replacement (and revocation) for formatting alone.
func (out apiTokenAPI) apply(state *apiTokenModel) {
	state.ID = types.StringValue(out.ID)
	state.Name = types.StringValue(out.Name)
	switch {
	case out.Description != nil && *out.Description != "":
		state.Description = types.StringValue(*out.Description)
	case state.Description.IsUnknown() || state.Description.ValueString() != "":
		state.Description = types.StringNull()
	}
	scopes := append([]string{}, out.Scopes...)
	sort.Strings(scopes)
	state.Scopes = stringSet(scopes)
	ids := append([]string{}, out.WorkspaceIDs...)
	sort.Strings(ids)
	state.WorkspaceIDs = stringSet(ids)
	switch {
	case out.ExpiresAt == nil || *out.ExpiresAt == "":
		state.ExpiresAt = types.StringNull()
	case !sameInstant(state.ExpiresAt, *out.ExpiresAt):
		state.ExpiresAt = types.StringValue(*out.ExpiresAt)
	}
	state.Status = types.StringValue(out.Status)
	state.TokenPrefix = types.StringValue(out.TokenPrefix)
	state.WorkspaceScope = types.StringValue(out.WorkspaceScope)
	if state.WorkspaceScope.ValueString() == "" {
		state.WorkspaceScope = types.StringValue("all")
	}
	state.CreatedAt = types.StringValue(out.CreatedAt)
	state.LastUsedAt = types.StringPointerValue(out.LastUsedAt)
	if out.LastUsedAt != nil && *out.LastUsedAt == "" {
		state.LastUsedAt = types.StringNull()
	}
}

func stringSet(values []string) types.Set {
	elements := make([]types.String, 0, len(values))
	for _, value := range values {
		elements = append(elements, types.StringValue(value))
	}
	set, _ := types.SetValueFrom(context.Background(), types.StringType, elements)
	return set
}

// sameInstant reports whether a recorded time and the API's time are the same
// instant, written differently (for example Z and +00:00).
func sameInstant(recorded types.String, answer string) bool {
	if recorded.IsNull() || recorded.IsUnknown() {
		return false
	}
	a, errA := time.Parse(time.RFC3339Nano, recorded.ValueString())
	b, errB := time.Parse(time.RFC3339Nano, answer)
	return errA == nil && errB == nil && a.Equal(b)
}

func (r *apiTokenResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan apiTokenModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var scopes []string
	resp.Diagnostics.Append(plan.Scopes.ElementsAs(ctx, &scopes, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	sort.Strings(scopes)
	body := map[string]any{"name": plan.Name.ValueString(), "scopes": scopes}
	if !plan.Description.IsNull() && !plan.Description.IsUnknown() {
		body["description"] = plan.Description.ValueString()
	}
	if !plan.WorkspaceIDs.IsNull() && !plan.WorkspaceIDs.IsUnknown() {
		var ids []string
		resp.Diagnostics.Append(plan.WorkspaceIDs.ElementsAs(ctx, &ids, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
		sort.Strings(ids)
		body["workspace_ids"] = ids
	}
	if !plan.ExpiresAt.IsNull() && !plan.ExpiresAt.IsUnknown() {
		body["expires_at"] = plan.ExpiresAt.ValueString()
	}
	var out apiTokenAPI
	if err := r.client.do(ctx, http.MethodPost, apiTokensPath, body, &out); err != nil {
		resp.Diagnostics.AddError("Failed to create API token", err.Error())
		return
	}
	if out.ID == "" || out.Token == "" {
		resp.Diagnostics.AddError("Invalid created API token response", "The response omitted id or token. If a token was created, revoke it in the portal.")
		return
	}
	out.apply(&plan)
	plan.Token = types.StringValue(out.Token)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *apiTokenResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state apiTokenModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var out apiTokenAPI
	if err := r.client.do(ctx, http.MethodGet, apiTokenPath(state.ID.ValueString()), nil, &out); err != nil {
		if IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to read API token", err.Error())
		return
	}
	// A revoked token cannot be used again; leaving state lets the next apply create a new one.
	if out.Status == "revoked" {
		resp.State.RemoveResource(ctx)
		return
	}
	out.apply(&state)
	// Reads never return the value: the one recorded at creation is kept.
	if state.Token.IsUnknown() {
		state.Token = types.StringNull()
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update sends nothing: every argument replaces the token, and the API has no
// token update.
func (r *apiTokenResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan apiTokenModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *apiTokenResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state apiTokenModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.do(ctx, http.MethodDelete, apiTokenPath(state.ID.ValueString()), nil, nil); err != nil && !IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to revoke API token", err.Error())
	}
}

func (r *apiTokenResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		resp.Diagnostics.AddError("Invalid import ID", "Import with the token ID.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("token"), types.StringNull())...)
}

// rfc3339String checks a configured time is RFC 3339, the format the API takes.
type rfc3339String struct{}

func (rfc3339String) Description(context.Context) string {
	return "must be an RFC 3339 time, such as 2027-06-30T00:00:00Z"
}
func (v rfc3339String) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (v rfc3339String) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid time", v.Description(ctx)+".")
	}
}

// nonEmptySet refuses an empty set: the API reads an empty list as omitted
// and answers with other values, which Terraform would see as a new plan
// every run.
type nonEmptySet struct{}

func (nonEmptySet) Description(context.Context) string {
	return "must list at least one value; omit the attribute for the API's default"
}
func (v nonEmptySet) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (v nonEmptySet) ValidateSet(ctx context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if len(req.ConfigValue.Elements()) == 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Empty set", v.Description(ctx)+".")
	}
}
