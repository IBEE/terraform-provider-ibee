package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func vpuTestState(m cloudVmModel) vpuVmModel {
	return vpuVmModel{vmCommon: m.vmCommon, VpuCount: m.VpuCount, VpuModel: m.VpuModel}
}

func vpuTestPlans(w http.ResponseWriter) {
	var plans []any
	for _, p := range []struct {
		id             string
		cpu, ram, disk int
	}{{"vpu-plan", 4, 8192, 80}, {"vpu-plan-large", 8, 16384, 160}} {
		plans = append(plans, map[string]any{"plan_id": p.id, "name": "VPU plan", "code": strings.ToUpper(p.id), "cpu": p.cpu, "ram_mb": p.ram, "disk_gb": p.disk, "gpu_count": 0, "gpu_model": nil, "vpu_count": 1, "vpu_model": "quadra-t1u", "selectable": true, "pricing_status": "priced", "currency": "INR", "billing_interval": "HOURLY", "hourly_price_minor": 20, "billing_catalog": computeTestBillingCatalog(strings.ToUpper(p.id), 20)})
	}
	computeJSON(w, map[string]any{"plans": plans})
}

func vpuTestVM() map[string]any {
	return map[string]any{"_id": "vm-1", "name": "vm", "os_distro": "ubuntu", "os_type": "linux", "cpu": 4, "ram_mb": 8192, "disk_gb": 80, "gpu_count": 0, "gpu_model": nil, "vpu_count": 1, "vpu_model": "quadra-t1u", "status": "running", "public_ip": "192.0.2.1", "private_ip": "10.0.0.2", "ssh_key_ids": []string{"key-1"}, "tags": []string{"web"}, "billing_catalog": computeTestSelectedBillingTerm("HOURLY")}
}

func TestVpuVMSchema(t *testing.T) {
	r := NewVpuVmResource()
	var meta resource.MetadataResponse
	r.Metadata(context.Background(), resource.MetadataRequest{ProviderTypeName: "ibee"}, &meta)
	if meta.TypeName != "ibee_vpu_vm" {
		t.Fatalf("type name %q", meta.TypeName)
	}
	var sr resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
	computeNoErrors(t, sr.Diagnostics)
	for _, name := range []string{"vpu_count", "vpu_model"} {
		a, ok := sr.Schema.Attributes[name]
		if !ok || !a.IsComputed() || a.IsOptional() || a.IsRequired() {
			t.Errorf("%s must be computed only: %v", name, a)
		}
	}
	for _, name := range []string{"gpu_count", "gpu_model"} {
		if _, ok := sr.Schema.Attributes[name]; ok {
			t.Errorf("ibee_vpu_vm must not have %s", name)
		}
	}
	// The cloud and GPU schemas keep their attributes and gain no VPU ones.
	for _, r := range []resource.Resource{NewCloudVmResource(), NewGpuVmResource()} {
		var sr resource.SchemaResponse
		r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
		if _, ok := sr.Schema.Attributes["gpu_count"]; !ok {
			t.Error("cloud/GPU schema lost gpu_count")
		}
		if _, ok := sr.Schema.Attributes["vpu_model"]; ok {
			t.Error("cloud/GPU schema must not have vpu_model")
		}
	}
	for _, c := range []struct {
		r    resource.Resource
		name string
	}{{NewVpuVmBackupPolicyResource(), "ibee_vpu_vm_backup_policy"}, {NewVpuVmVolumeAttachmentResource(), "ibee_vpu_vm_volume_attachment"}} {
		var meta resource.MetadataResponse
		c.r.Metadata(context.Background(), resource.MetadataRequest{ProviderTypeName: "ibee"}, &meta)
		if meta.TypeName != c.name {
			t.Errorf("type name %q, want %q", meta.TypeName, c.name)
		}
	}
}

func TestVpuVMCreateSendsThePlansCard(t *testing.T) {
	var calls []string
	r := &cloudVmResource{vmType: "vpu"}
	r.client = computeTestClient(t, func(w http.ResponseWriter, req *http.Request) {
		calls = append(calls, req.Method+" "+req.URL.Path)
		switch req.Method + " " + req.URL.Path {
		case "GET /compute/plans":
			if q := req.URL.Query(); q.Get("vm_type") != "vpu" || q.Get("billing_interval") != "HOURLY" {
				t.Errorf("catalog query %v", q)
			}
			vpuTestPlans(w)
		case "POST /compute/vpu-vms":
			var b map[string]any
			_ = json.NewDecoder(req.Body).Decode(&b)
			if b["vpu_model"] != "quadra-t1u" || b["vpu_count"] != float64(1) || b["cpu"] != float64(4) || b["plan_id"] != "vpu-plan" {
				t.Errorf("create body does not carry the plan's VPU card and shape: %v", b)
			}
			if _, ok := b["gpu_model"]; ok {
				t.Errorf("VPU create sent GPU fields: %v", b)
			}
			if c, _ := b["billing_catalog"].(map[string]any); c["billing_interval"] != "HOURLY" {
				t.Errorf("create term %v", b["billing_catalog"])
			}
			computeJSON(w, operationAccepted{VmID: "vm-1", OperationID: "op-1", Status: "accepted"})
		case "GET /compute/operations/op-1":
			computeJSON(w, map[string]any{"status": "succeeded"})
		case "GET /compute/vpu-vms/vm-1":
			computeJSON(w, vpuTestVM())
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(500)
		}
	})
	plan := computeValidVMPlan()
	plan.PlanID = types.StringValue("vpu-plan")
	plan.BillingInterval = types.StringNull()
	plan.VpuCount, plan.VpuModel = types.Int64Unknown(), types.StringUnknown()
	resp := resource.CreateResponse{State: computeState(t, r, nil)}
	r.Create(context.Background(), resource.CreateRequest{Plan: computePlanState(t, r, vpuTestState(plan))}, &resp)
	computeNoErrors(t, resp.Diagnostics)
	var got vpuVmModel
	computeNoErrors(t, resp.State.Get(context.Background(), &got))
	if got.ID.ValueString() != "vm-1" || got.VpuCount.ValueInt64() != 1 || got.VpuModel.ValueString() != "quadra-t1u" || got.BillingInterval.ValueString() != "HOURLY" || got.PlanID.ValueString() != "vpu-plan" {
		t.Fatalf("bad VPU state: %+v", got)
	}
	if len(calls) != 4 || calls[1] != "POST /compute/vpu-vms" {
		t.Fatal(calls)
	}
}

// An imported VPU VM has no recorded plan. A configured plan of the VM's shape
// is only recorded; another plan is refused, because VPU VMs have no resize.
func TestVpuVMImportedPlanIsRecordedNeverResized(t *testing.T) {
	for _, c := range []struct {
		plan string
		ok   bool
	}{{"vpu-plan", true}, {"vpu-plan-large", false}} {
		t.Run(c.plan, func(t *testing.T) {
			r := &cloudVmResource{vmType: "vpu"}
			r.client = computeTestClient(t, func(w http.ResponseWriter, req *http.Request) {
				switch req.Method + " " + req.URL.Path {
				case "GET /compute/plans":
					vpuTestPlans(w)
				case "GET /compute/vpu-vms/vm-1":
					computeJSON(w, vpuTestVM())
				default:
					t.Errorf("unexpected request %s %s (a VPU VM is never resized)", req.Method, req.URL.Path)
					w.WriteHeader(500)
				}
			})
			state := computeValidVMPlan()
			state.ID, state.Cpu, state.RamMb, state.DiskGb = types.StringValue("vm-1"), types.Int64Value(4), types.Int64Value(8192), types.Int64Value(80)
			state.Status, state.PublicIP, state.PrivateIP = types.StringValue("running"), types.StringNull(), types.StringNull()
			state.PlanID, state.SiteID, state.TemplateID = types.StringNull(), types.StringNull(), types.StringNull()
			state.VpuCount, state.VpuModel = types.Int64Value(1), types.StringValue("quadra-t1u")
			plan := state
			plan.PlanID, plan.SiteID, plan.TemplateID = types.StringValue(c.plan), types.StringValue("site"), types.StringValue("image")
			prior := computeState(t, r, vpuTestState(state))
			resp := resource.UpdateResponse{State: prior}
			r.Update(context.Background(), resource.UpdateRequest{State: prior, Plan: computePlanState(t, r, vpuTestState(plan))}, &resp)
			var got vpuVmModel
			computeNoErrors(t, resp.State.Get(context.Background(), &got))
			if c.ok {
				computeNoErrors(t, resp.Diagnostics)
				if got.PlanID.ValueString() != "vpu-plan" || got.SiteID.ValueString() != "site" {
					t.Fatalf("plan not recorded: %+v", got)
				}
				return
			}
			if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "VPU VMs cannot be resized") {
				t.Fatalf("a plan of another shape must be refused before any request: %v", resp.Diagnostics)
			}
			if !got.PlanID.IsNull() {
				t.Fatalf("refused plan was recorded: %+v", got)
			}
		})
	}
}
