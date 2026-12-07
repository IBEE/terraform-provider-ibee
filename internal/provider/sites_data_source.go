package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource              = (*sitesDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*sitesDataSource)(nil)
)

type sitesDataSource struct {
	client *Client
}

func NewSitesDataSource() datasource.DataSource { return &sitesDataSource{} }

type siteModel struct {
	SiteID    types.String `tfsdk:"site_id"`
	SiteCode  types.String `tfsdk:"site_code"`
	Name      types.String `tfsdk:"name"`
	Location  types.String `tfsdk:"location"`
	RegionID  types.String `tfsdk:"region_id"`
	CountryID types.String `tfsdk:"country_id"`
	Timezone  types.String `tfsdk:"timezone"`
}

type sitesModel struct {
	Sites []siteModel `tfsdk:"sites"`
}

func (d *sitesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_sites"
}

func (d *sitesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Compute placement sites for cloud and GPU VMs. Every listed site accepts VM creation. For VPC and reserved-IP availability, use ibee_network_sites.",
		Attributes: map[string]schema.Attribute{
			"sites": schema.ListNestedAttribute{
				Computed:    true,
				Description: "The sites, as GET /compute/sites lists them.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"site_id":    schema.StringAttribute{Computed: true, Description: "Placement ID accepted by VM creation. Copy it exactly; do not substitute site_code, region_id or name."},
						"site_code":  schema.StringAttribute{Computed: true, Description: "Short site code, when the catalog has one. ibee_kubernetes_plans lists site codes."},
						"name":       schema.StringAttribute{Computed: true, Description: "Display name of the site."},
						"location":   schema.StringAttribute{Computed: true, Description: "City or location label, as shown in the portal. Null when the catalog has none."},
						"region_id":  schema.StringAttribute{Computed: true, Description: "ID of the region the site belongs to. Null when the catalog has none."},
						"country_id": schema.StringAttribute{Computed: true, Description: "ID of the country the site is in. Null when the catalog has none."},
						"timezone":   schema.StringAttribute{Computed: true, Description: "IANA time zone of the site. Null when the catalog has none."},
					},
				},
			},
		},
	}
}

func (d *sitesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *sitesDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	var out struct {
		Sites *[]struct {
			SiteID    string  `json:"site_id"`
			SiteCode  *string `json:"site_code"`
			Name      string  `json:"name"`
			Location  *string `json:"location"`
			RegionID  *string `json:"region_id"`
			CountryID *string `json:"country_id"`
			Timezone  *string `json:"timezone"`
		} `json:"sites"`
	}
	if err := d.client.do(ctx, http.MethodGet, "/compute/sites", nil, &out); err != nil {
		resp.Diagnostics.AddError("Failed to list sites", err.Error())
		return
	}

	if out.Sites == nil {
		resp.Diagnostics.AddError("Invalid site catalog", "API omitted sites array.")
		return
	}
	state := sitesModel{Sites: make([]siteModel, 0, len(*out.Sites))}
	for _, s := range *out.Sites {
		state.Sites = append(state.Sites, siteModel{
			SiteID:    types.StringValue(s.SiteID),
			SiteCode:  types.StringPointerValue(s.SiteCode),
			Name:      types.StringValue(s.Name),
			Location:  types.StringPointerValue(s.Location),
			RegionID:  types.StringPointerValue(s.RegionID),
			CountryID: types.StringPointerValue(s.CountryID),
			Timezone:  types.StringPointerValue(s.Timezone),
		})
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
