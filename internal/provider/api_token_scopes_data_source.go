package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ datasource.DataSourceWithConfigure = (*apiTokenScopesDataSource)(nil)

type apiTokenScopesDataSource struct{ client *Client }

func NewApiTokenScopesDataSource() datasource.DataSource { return &apiTokenScopesDataSource{} }

type apiTokenScopeModel struct {
	Scope       types.String `tfsdk:"scope"`
	Description types.String `tfsdk:"description"`
}

type apiTokenScopesModel struct {
	Scopes []apiTokenScopeModel `tfsdk:"scopes"`
}

func (d *apiTokenScopesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_api_token_scopes"
}

func (d *apiTokenScopesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "The scopes an API token can grant, as the API lists them. ibee_api_token can only grant scopes the provider's own token holds.",
		Attributes: map[string]schema.Attribute{
			"scopes": schema.ListNestedAttribute{
				Computed:    true,
				Description: "Every scope, in the API's order.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"scope":       schema.StringAttribute{Computed: true, Description: "Scope name, such as vm.read."},
						"description": schema.StringAttribute{Computed: true, Description: "What the scope allows."},
					},
				},
			},
		},
	}
}

func (d *apiTokenScopesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("expected *Client, got %T", req.ProviderData))
		return
	}
	d.client = client
}

func (d *apiTokenScopesDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	var out struct {
		Items *[]struct {
			Scope       string `json:"scope"`
			Description string `json:"description"`
		} `json:"items"`
	}
	if err := d.client.do(ctx, http.MethodGet, "/api-token-scopes", nil, &out); err != nil {
		resp.Diagnostics.AddError("Failed to list API token scopes", err.Error())
		return
	}
	if out.Items == nil {
		resp.Diagnostics.AddError("Invalid API token scopes response", "The response omitted the items array.")
		return
	}
	state := apiTokenScopesModel{Scopes: []apiTokenScopeModel{}}
	for _, item := range *out.Items {
		state.Scopes = append(state.Scopes, apiTokenScopeModel{Scope: types.StringValue(item.Scope), Description: types.StringValue(item.Description)})
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
