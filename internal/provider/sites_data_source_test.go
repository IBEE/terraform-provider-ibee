package provider

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

// ibee_sites maps GET /compute/sites (ComputeSite) as the API answers it: the
// nullable fields stay null when the catalog has none, and nothing is derived.
func TestSitesDataSourceMapsComputeSites(t *testing.T) {
	d := NewSitesDataSource().(*sitesDataSource)
	d.client = networkTestClient(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/compute/sites" {
			t.Errorf("wrong compute sites request %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, `{"sites":[{"site_id":"68b99bd78a8eda32ff3f16ea","site_code":"VGA","name":"AP, IN","location":"Amaravati","region_id":"region-1","country_id":"country-1","timezone":"Asia/Kolkata"},{"site_id":"site-2","name":"Bare"}],"count":2}`)
	})
	var sch datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &sch)
	if _, ok := sch.Schema.Attributes["sites"]; !ok {
		t.Fatal("sites attribute missing")
	}
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: sch.Schema}}
	d.Read(context.Background(), datasource.ReadRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	var actual sitesModel
	if diagnostics := resp.State.Get(context.Background(), &actual); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	if len(actual.Sites) != 2 {
		t.Fatalf("want 2 sites, got %+v", actual.Sites)
	}
	first, bare := actual.Sites[0], actual.Sites[1]
	if first.SiteID.ValueString() != "68b99bd78a8eda32ff3f16ea" || first.SiteCode.ValueString() != "VGA" || first.Name.ValueString() != "AP, IN" ||
		first.Location.ValueString() != "Amaravati" || first.RegionID.ValueString() != "region-1" || first.CountryID.ValueString() != "country-1" || first.Timezone.ValueString() != "Asia/Kolkata" {
		t.Fatalf("incorrect site mapping: %+v", first)
	}
	if bare.SiteID.ValueString() != "site-2" || !bare.SiteCode.IsNull() || !bare.Location.IsNull() || !bare.RegionID.IsNull() || !bare.CountryID.IsNull() || !bare.Timezone.IsNull() {
		t.Fatalf("missing catalog fields must stay null: %+v", bare)
	}
}
