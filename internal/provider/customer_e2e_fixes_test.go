package provider

// Regression tests for the customer-style Terraform run of 29 Nov 2026
// (P1-P10): each test reproduces what the live API answers.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// liveVM is the VM read as the API answers it: no site_id, template_id,
// plan_id, billing_catalog or data_volumes.
func liveVM(cpu, ram, disk int) map[string]any {
	return map[string]any{"id": "vm-1", "name": "vm", "status": "running", "cpu": cpu, "ram_mb": ram, "disk_gb": disk, "os_type": "linux", "os_distro": "ubuntu", "plan_name": nil, "public_ip": "192.0.2.1", "private_ip": "10.0.0.2", "tags": []string{"web"}, "gpu_count": 1, "gpu_model": "A100"}
}

func liveVMState(cpu, ram, disk int64) cloudVmModel {
	m := computeValidVMPlan()
	m.ID, m.Cpu, m.RamMb, m.DiskGb, m.GpuCount = types.StringValue("vm-1"), types.Int64Value(cpu), types.Int64Value(ram), types.Int64Value(disk), types.Int64Value(1)
	m.GpuModel, m.Status, m.PublicIP, m.PrivateIP = types.StringValue("A100"), types.StringValue("running"), types.StringValue("192.0.2.1"), types.StringValue("10.0.0.2")
	m.SSHKeyIDs = types.SetNull(types.StringType)
	return m
}

func twoPlanCatalog(w http.ResponseWriter) {
	var plans []any
	for _, p := range []struct {
		id             string
		cpu, ram, disk int
	}{{"small", 2, 4096, 50}, {"large", 4, 8192, 80}} {
		plans = append(plans, map[string]any{"plan_id": p.id, "code": strings.ToUpper(p.id), "cpu": p.cpu, "ram_mb": p.ram, "disk_gb": p.disk, "gpu_count": 1, "gpu_model": "A100", "selectable": true, "pricing_status": "priced", "currency": "INR", "billing_catalog": computeTestBillingCatalog(strings.ToUpper(p.id), 20)})
	}
	computeJSON(w, map[string]any{"plans": plans})
}

// P1: the VM read has no plan_id, so a successful resize must record the
// planned plan (otherwise "inconsistent result after apply" and a 409 on every
// later apply); a refused resize keeps the old one.
func TestCustomerP1ResizeRecordsPlannedPlan(t *testing.T) {
	for _, kind := range []string{"cloud", "gpu"} {
		for _, refused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/refused=%t", kind, refused), func(t *testing.T) {
				resized := false
				r := &cloudVmResource{vmType: kind}
				r.client = computeTestClient(t, func(w http.ResponseWriter, req *http.Request) {
					switch req.Method + " " + req.URL.Path {
					case "GET /compute/plans":
						twoPlanCatalog(w)
					case "POST /compute/" + kind + "-vms/vm-1/actions/resize":
						if refused {
							w.WriteHeader(409)
							computeJSON(w, map[string]any{"error": "conflict", "message": "Requested values match current VM resources"})
							return
						}
						resized = true
						computeJSON(w, operationAccepted{OperationID: "op-1"})
					case "GET /compute/operations/op-1":
						computeJSON(w, map[string]any{"status": "succeeded"})
					case "GET /compute/" + kind + "-vms/vm-1":
						if resized {
							computeJSON(w, liveVM(4, 8192, 80))
						} else {
							computeJSON(w, liveVM(2, 4096, 50))
						}
					default:
						t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					}
				})
				state := liveVMState(2, 4096, 50)
				state.PlanID = types.StringValue("small")
				plan := state
				plan.PlanID = types.StringValue("large")
				plan.Cpu, plan.RamMb, plan.DiskGb, plan.Status = types.Int64Unknown(), types.Int64Unknown(), types.Int64Unknown(), types.StringUnknown()
				resp := computeVMUpdate(t, r, state, plan)
				var got cloudVmModel
				computeNoErrors(t, resp.State.Get(context.Background(), &got))
				if refused {
					if !resp.Diagnostics.HasError() || got.PlanID.ValueString() != "small" {
						t.Fatalf("a refused resize must keep the old plan: %v %v", got.PlanID, resp.Diagnostics)
					}
					return
				}
				computeNoErrors(t, resp.Diagnostics)
				if got.PlanID.ValueString() != "large" || got.Cpu.ValueInt64() != 4 {
					t.Fatalf("resize must record the planned plan: plan_id=%v cpu=%v", got.PlanID, got.Cpu)
				}
			})
		}
	}
}

// P2: after an import site_id, template_id and plan_id are null. The first
// apply records them; it resizes only when the configured plan's shape
// differs from the VM's.
func TestCustomerP2ImportedVMRecordsWithoutResize(t *testing.T) {
	for _, kind := range []string{"cloud", "gpu"} {
		for _, shapeMatches := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/match=%t", kind, shapeMatches), func(t *testing.T) {
				resizes := 0
				r := &cloudVmResource{vmType: kind}
				r.client = computeTestClient(t, func(w http.ResponseWriter, req *http.Request) {
					switch req.Method + " " + req.URL.Path {
					case "GET /compute/plans":
						if req.URL.Query().Get("site_id") != "site" {
							t.Errorf("the catalog lookup must use the configured site: %s", req.URL.RawQuery)
						}
						twoPlanCatalog(w)
					case "POST /compute/" + kind + "-vms/vm-1/actions/resize":
						resizes++
						computeJSON(w, operationAccepted{OperationID: "op-1"})
					case "GET /compute/operations/op-1":
						computeJSON(w, map[string]any{"status": "succeeded"})
					case "GET /compute/" + kind + "-vms/vm-1":
						computeJSON(w, liveVM(4, 8192, 80))
					default:
						t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					}
				})
				state := liveVMState(4, 8192, 80)
				if !shapeMatches {
					state.Cpu, state.RamMb, state.DiskGb = types.Int64Value(2), types.Int64Value(4096), types.Int64Value(50)
				}
				state.SiteID, state.TemplateID, state.PlanID, state.BillingInterval = types.StringNull(), types.StringNull(), types.StringNull(), types.StringNull()
				plan := state
				plan.SiteID, plan.TemplateID, plan.PlanID, plan.BillingInterval = types.StringValue("site"), types.StringValue("image"), types.StringValue("large"), types.StringValue("HOURLY")
				plan.SSHKeyIDs = types.SetUnknown(types.StringType)
				resp := computeVMUpdate(t, r, state, plan)
				computeNoErrors(t, resp.Diagnostics)
				var got cloudVmModel
				computeNoErrors(t, resp.State.Get(context.Background(), &got))
				want := map[bool]int{true: 0, false: 1}[shapeMatches]
				if resizes != want {
					t.Fatalf("resizes=%d, want %d", resizes, want)
				}
				if got.SiteID.ValueString() != "site" || got.TemplateID.ValueString() != "image" || got.PlanID.ValueString() != "large" || got.BillingInterval.ValueString() != "HOURLY" || !got.SSHKeyIDs.IsNull() {
					t.Fatalf("imported values not recorded: %+v", got)
				}
			})
		}
	}
}

// P2: site_id and template_id replace the VM only when a recorded value
// changes (or will change at apply); a value first set after an import is
// only recorded.
func TestCustomerP2CreateOnlyAttributesReplaceOnlyRecordedValues(t *testing.T) {
	for _, kind := range []string{"cloud", "gpu"} {
		r := &cloudVmResource{vmType: kind}
		var sr resource.SchemaResponse
		r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
		for _, name := range []string{"site_id", "template_id"} {
			modifier := sr.Schema.Attributes[name].(rschema.StringAttribute).PlanModifiers[0]
			for _, tc := range []struct {
				state, plan types.String
				replace     bool
			}{
				{types.StringNull(), types.StringValue("a"), false},
				{types.StringNull(), types.StringUnknown(), false},
				{types.StringValue("a"), types.StringValue("a"), false},
				{types.StringValue("a"), types.StringValue("b"), true},
				{types.StringValue("a"), types.StringUnknown(), true},
			} {
				vm := liveVMState(4, 8192, 80)
				st := computeState(t, r, vm)
				pl := computePlanState(t, r, vm)
				req := planmodifier.StringRequest{Path: path.Root(name), State: st, Plan: pl, StateValue: tc.state, PlanValue: tc.plan, ConfigValue: tc.plan}
				resp := &planmodifier.StringResponse{PlanValue: tc.plan}
				modifier.PlanModifyString(context.Background(), req, resp)
				if resp.RequiresReplace != tc.replace {
					t.Errorf("%s %s: state=%v plan=%v replace=%v, want %v", kind, name, tc.state, tc.plan, resp.RequiresReplace, tc.replace)
				}
			}
		}
	}
}

// P4: with nothing configured changed, the bucket plan keeps the read values;
// a real change still leaves them unknown for the provider to fill in.
func TestCustomerP4BucketPlanConverges(t *testing.T) {
	r := &bucketResource{}
	retention := types.ObjectValueMust(bucketRetentionTypes, map[string]attr.Value{"mode": types.StringValue("GOVERNANCE"), "days": types.Int64Value(1), "years": types.Int64Null()})
	state := bucketResourceModel{ID: types.StringValue("lock"), Name: types.StringValue("lock"), Region: types.StringValue("r"), IsPublic: types.BoolValue(false), ObjectLockEnabled: types.BoolValue(true), DefaultRetention: retention, Status: types.StringValue("active"), Plan: types.StringValue("Standard"), SiteID: types.StringValue("site"), ObjectCount: types.Int64Value(2), TotalSize: types.Int64Value(10)}
	for _, public := range []bool{false, true} {
		planned := state
		planned.IsPublic = types.BoolValue(public)
		planned.Status, planned.Plan, planned.SiteID, planned.ObjectCount, planned.TotalSize = types.StringUnknown(), types.StringUnknown(), types.StringUnknown(), types.Int64Unknown(), types.Int64Unknown()
		plan := computePlanState(t, r, planned)
		resp := resource.ModifyPlanResponse{Plan: plan}
		r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{State: computeState(t, r, state), Plan: plan}, &resp)
		computeNoErrors(t, resp.Diagnostics)
		var got bucketResourceModel
		computeNoErrors(t, resp.Plan.Get(context.Background(), &got))
		if !public && (got.Status.ValueString() != "active" || got.ObjectCount.ValueInt64() != 2 || !got.DefaultRetention.Equal(retention)) {
			t.Fatalf("unchanged bucket must plan its recorded values: %+v", got)
		}
		if public && (!got.Status.IsUnknown() || !got.ObjectCount.IsUnknown() || !got.IsPublic.ValueBool()) {
			t.Fatalf("a real change must leave read values unknown: %+v", got)
		}
	}
}

// P5: an import records the bucket name the API reports (bucket_name); the
// bucket name and the canonical ID of the same origin never replace it.
func TestCustomerP5CDNImportKeepsBucketName(t *testing.T) {
	r := NewCDNDistributionResource().(*cdnDistributionResource)
	read := func(recorded string, out map[string]any) any {
		v := networkValues{"origin_id": types.StringNull()}
		if recorded != "" {
			v["origin_id"] = types.StringValue(recorded)
		}
		got, err := r.readTransform(v, out)
		if err != nil {
			t.Fatal(err)
		}
		return got["origin_id"]
	}
	api := func() map[string]any {
		return map[string]any{"origin_type": "bucket", "origin_id": "canonical-7", "bucket_name": "my-bucket", "status": "active"}
	}
	if got := read("", api()); got != "my-bucket" {
		t.Fatalf("import recorded %v, want the bucket name", got)
	}
	if got := read("my-bucket", api()); got != "my-bucket" {
		t.Fatalf("configured bucket name lost: %v", got)
	}
	if got := read("canonical-7", api()); got != "canonical-7" {
		t.Fatalf("configured canonical ID lost: %v", got)
	}
	custom := map[string]any{"origin_type": "custom", "origin_id": "origin-1", "status": "active"}
	if got := read("", custom); got != "origin-1" {
		t.Fatalf("custom origin changed: %v", got)
	}
	var sr resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
	modifier := sr.Schema.Attributes["origin_id"].(rschema.StringAttribute).PlanModifiers[0]
	attributes := map[string]attr.Value{}
	for name, a := range sr.Schema.Attributes {
		attributes[name], _ = networkValue(a.GetType(), nil)
	}
	attributes["id"], attributes["origin_id"], attributes["canonical_origin_id"] = types.StringValue("cdn-1"), types.StringValue("my-bucket"), types.StringValue("canonical-7")
	st := tfsdk.State{Schema: sr.Schema}
	computeNoErrors(t, st.Set(context.Background(), types.ObjectValueMust(r.attributeTypes(), attributes)))
	for _, tc := range []struct {
		plan    types.String
		replace bool
	}{{types.StringValue("my-bucket"), false}, {types.StringValue("canonical-7"), false}, {types.StringValue("other-bucket"), true}, {types.StringUnknown(), true}} {
		req := planmodifier.StringRequest{Path: path.Root("origin_id"), State: st, Plan: tfsdk.Plan{Schema: st.Schema, Raw: st.Raw}, StateValue: types.StringValue("my-bucket"), PlanValue: tc.plan, ConfigValue: tc.plan}
		resp := &planmodifier.StringResponse{PlanValue: tc.plan}
		modifier.PlanModifyString(context.Background(), req, resp)
		if resp.RequiresReplace != tc.replace {
			t.Errorf("origin_id %v: replace=%v, want %v", tc.plan, resp.RequiresReplace, tc.replace)
		}
	}
}

// P6: after an import expires_in_days (and description, registry_ids) are
// null: setting them only records them, without a request; changing a
// recorded value replaces the token.
func TestCustomerP6RegistryTokenImportRecordsInputs(t *testing.T) {
	r := &containerRegistryAccessTokenResource{}
	r.client = computeTestClient(t, func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("recording imported inputs must not call the API: %s %s", req.Method, req.URL.Path)
	})
	state := containerRegistryAccessTokenModel{ID: types.StringValue("tok-1"), RegistryID: types.StringValue("reg-1"), Name: types.StringValue("tok"), Permission: types.StringValue("PULL"), ExpiresInDays: types.Int64Null(), Description: types.StringNull(), RegistryIDs: types.SetNull(types.StringType), Username: types.StringValue("robot$tok"), Secret: types.StringNull(), ExpiresAt: types.StringValue("2026-12-06T13:36:59Z")}
	plan := state
	plan.ExpiresInDays, plan.Description = types.Int64Value(7), types.StringValue("ci")
	prior := computeState(t, r, state)
	resp := resource.UpdateResponse{State: prior}
	r.Update(context.Background(), resource.UpdateRequest{State: prior, Plan: computePlanState(t, r, plan)}, &resp)
	computeNoErrors(t, resp.Diagnostics)
	var got containerRegistryAccessTokenModel
	computeNoErrors(t, resp.State.Get(context.Background(), &got))
	if got.ExpiresInDays.ValueInt64() != 7 || got.Description.ValueString() != "ci" || got.Username.ValueString() != "robot$tok" || got.ExpiresAt.IsNull() {
		t.Fatalf("inputs not recorded: %+v", got)
	}
	var sr resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
	modifier := sr.Schema.Attributes["expires_in_days"].(rschema.Int64Attribute).PlanModifiers[0]
	for _, tc := range []struct {
		state, plan types.Int64
		replace     bool
	}{{types.Int64Null(), types.Int64Value(7), false}, {types.Int64Value(7), types.Int64Value(7), false}, {types.Int64Value(7), types.Int64Value(30), true}, {types.Int64Value(7), types.Int64Unknown(), true}} {
		req := planmodifier.Int64Request{Path: path.Root("expires_in_days"), State: prior, Plan: computePlanState(t, r, state), StateValue: tc.state, PlanValue: tc.plan, ConfigValue: tc.plan}
		mr := &planmodifier.Int64Response{PlanValue: tc.plan}
		modifier.PlanModifyInt64(context.Background(), req, mr)
		if mr.RequiresReplace != tc.replace {
			t.Errorf("expires_in_days %v -> %v: replace=%v, want %v", tc.state, tc.plan, mr.RequiresReplace, tc.replace)
		}
	}
}

// P7: a validation answer's detail[] reaches the diagnostic as field errors;
// the echoed input (which can hold a secret) and the token never do.
func TestCustomerP7ValidationFieldErrors(t *testing.T) {
	live := []byte(`{"detail":[{"type":"enum","loc":["body","protocol"],"msg":"Input should be 'tcp', 'udp', 'icmp' or 'any'","input":"bogus-secret-input","ctx":{"expected":"'tcp', 'udp', 'icmp' or 'any'"}},{"type":"less_than_equal","loc":["body","port_start"],"msg":"Input should be less than or equal to 65535","input":70000,"ctx":{"le":65535}},{"type":"missing","loc":["body","rules",0,"port"],"msg":"Field required fixture-token"}],"error":"validation_error","message":"The request could not be validated","request_id":"req-1"}`)
	got := parseAPIError(422, live, "req-1", "fixture-token").Error()
	for _, want := range []string{"HTTP 422 validation_error: The request could not be validated (request req-1)", "Field errors: protocol: Input should be 'tcp', 'udp', 'icmp' or 'any'", "port_start: Input should be less than or equal to 65535", "rules.0.port: Field required [REDACTED]"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	for _, leak := range []string{"bogus-secret-input", "fixture-token", "70000"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q leaked into %q", leak, got)
		}
	}
	var many []map[string]any
	for i := 0; i < maxFieldErrors+5; i++ {
		many = append(many, map[string]any{"loc": []any{"body", fmt.Sprintf("f%d", i)}, "msg": "bad"})
	}
	body, _ := json.Marshal(map[string]any{"detail": many, "error": "validation_error", "message": "invalid"})
	if got := parseAPIError(422, body, "", "").Error(); !strings.Contains(got, "and 5 more") || strings.Contains(got, fmt.Sprintf("f%d:", maxFieldErrors)) {
		t.Errorf("field errors not bounded: %s", got)
	}
	// A string or object detail is not a field list.
	for _, other := range []string{`{"detail":"Forbidden","error":"forbidden","message":"no"}`, `{"detail":{"message":"x"},"error":"validation_error","message":"The request could not be validated"}`} {
		if got := parseAPIError(422, []byte(other), "", "").Error(); strings.Contains(got, "Field errors") {
			t.Errorf("unexpected field errors in %s", got)
		}
	}
}

// P8: an imported VPC records the subnet created with it as default_subnet_id
// (the earliest created; the API marks none), unless it was created without one.
func TestCustomerP8VPCImportDerivesDefaultSubnet(t *testing.T) {
	out := vpcAPI{VpcID: "vpc-1", Status: "available", Subnets: []subnetAPI{
		{SubnetID: "subnet-added", CreatedAt: "2026-11-29T14:00:00Z"},
		{SubnetID: "subnet-default", Name: "default", CreatedAt: "2026-11-29T13:36:52.795294Z"},
	}}
	imported := vpcResourceModel{ID: types.StringValue("vpc-1"), DefaultSubnetID: types.StringNull(), AutoCidr: types.BoolNull(), CreateDefaultSubnet: types.BoolNull()}
	out.apply(&imported)
	if imported.DefaultSubnetID.ValueString() != "subnet-default" {
		t.Fatalf("default_subnet_id = %v", imported.DefaultSubnetID)
	}
	without := vpcResourceModel{DefaultSubnetID: types.StringNull(), AutoCidr: types.BoolNull(), CreateDefaultSubnet: types.BoolValue(false)}
	out.apply(&without)
	if !without.DefaultSubnetID.IsNull() {
		t.Fatalf("a VPC created without a default subnet got %v", without.DefaultSubnetID)
	}
	recorded := vpcResourceModel{DefaultSubnetID: types.StringValue("subnet-recorded"), AutoCidr: types.BoolNull(), CreateDefaultSubnet: types.BoolNull()}
	out.apply(&recorded)
	if recorded.DefaultSubnetID.ValueString() != "subnet-recorded" {
		t.Fatalf("recorded default subnet replaced: %v", recorded.DefaultSubnetID)
	}
	untimed := vpcAPI{Subnets: []subnetAPI{{SubnetID: "first"}, {SubnetID: "second"}}}
	if got := untimed.defaultSubnetID(); got != "first" {
		t.Fatalf("without times the first listed subnet is the default, got %q", got)
	}
}

// P9: the policy read has no billing_catalog, so after an import the plan
// records it; that update sends nothing. A real change still sends a PATCH.
func TestCustomerP9BackupPolicyRecordOnlyUpdate(t *testing.T) {
	for _, retention := range []int64{7, 14} {
		t.Run(fmt.Sprint(retention), func(t *testing.T) {
			patches := 0
			r := &vmBackupPolicyResource{vmType: "cloud"}
			r.client = computeTestClient(t, func(w http.ResponseWriter, req *http.Request) {
				switch req.Method + " " + req.URL.Path {
				case "PATCH /compute/cloud-vms/vm-1/backups/policy":
					patches++
					if body := decodeBody(t, req); len(body) != 1 || fmt.Sprint(body["retention_days"]) != "14" {
						t.Errorf("patch body %v", body)
					}
					computeJSON(w, computeBackupResponse(true))
				case "GET /compute/cloud-vms/vm-1/backups/policy":
					policy := computeBackupResponse(true)
					policy["retention_days"] = retention
					computeJSON(w, policy)
				default:
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				}
			})
			state := vmBackupPolicyModel{ID: types.StringValue("vm-1"), VmID: types.StringValue("vm-1"), PolicyID: types.StringValue("policy"), Frequency: types.StringValue("daily"), Timezone: types.StringValue("UTC"), Hour: types.Int64Value(20), Minute: types.Int64Value(0), DayOfWeek: types.Int64Null(), WindowMinutes: types.Int64Value(30), RetentionDays: types.Int64Value(7), FullBackupIntervalDays: types.Int64Value(7), IncrementalEnabled: types.BoolValue(true), NextRunAt: types.StringNull(), BillingCatalog: types.StringNull()}
			plan := state
			plan.BillingCatalog = recoveryTestCatalog("backup_storage")
			plan.RetentionDays = types.Int64Value(retention)
			plan.NextRunAt = types.StringUnknown()
			prior := computeState(t, r, state)
			resp := resource.UpdateResponse{State: prior}
			r.Update(context.Background(), resource.UpdateRequest{State: prior, Plan: computePlanState(t, r, plan)}, &resp)
			computeNoErrors(t, resp.Diagnostics)
			want := map[int64]int{7: 0, 14: 1}[retention]
			if patches != want {
				t.Fatalf("patches=%d, want %d", patches, want)
			}
			var got vmBackupPolicyModel
			computeNoErrors(t, resp.State.Get(context.Background(), &got))
			if !recoveryCatalogEqual(got.BillingCatalog, recoveryTestCatalog("backup_storage")) {
				t.Fatalf("billing_catalog not recorded: %v", got.BillingCatalog)
			}
		})
	}
}

// P10: the object lock documentation says what the API does on destroy.
func TestCustomerP10ObjectLockDestroyDocumented(t *testing.T) {
	var sr resource.SchemaResponse
	(&bucketObjectLockResource{}).Schema(context.Background(), resource.SchemaRequest{}, &sr)
	if d := sr.Schema.Description; !strings.Contains(d, "Retention rule is required") || !strings.Contains(d, "terraform state rm") || strings.Contains(d, "destroy removes the default retention") {
		t.Fatalf("description does not match the API: %s", d)
	}
}
