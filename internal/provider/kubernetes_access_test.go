package provider

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Contract 0.20.0 on ibee_kubernetes_cluster: the tier upgrade, Optimize and
// the registries, then ibee_kubernetes_cluster_access and ibee_kubernetes_kubeconfigs.

func k8sStringSet(t *testing.T, values ...string) types.Set {
	t.Helper()
	if values == nil {
		values = []string{}
	}
	set, diags := types.SetValueFrom(context.Background(), types.StringType, values)
	computeNoErrors(t, diags)
	return set
}

// changesAfter is the change requests (not reads) the fixture saw after the first n.
func (f *k8sFixture) changesAfter(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, request := range f.requests[n:] {
		if !strings.HasPrefix(request, "GET ") {
			out = append(out, request)
		}
	}
	return out
}

func (f *k8sFixture) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func TestKubernetesClusterCreateSendsOptimizeAndRegistries(t *testing.T) {
	fixture := newK8sFixture(t)
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	plan := k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil))
	plan.Tier, plan.Optimize, plan.RegistryIDs = types.StringValue("ha"), types.BoolValue(true), k8sStringSet(t, "reg-2", "reg-1")
	created, state := k8sCreate(t, r, plan)
	computeNoErrors(t, created.Diagnostics)
	body := fixture.lastBody("POST /kubernetes/clusters")
	if body["optimize"] != true || !reflect.DeepEqual(body["registry_ids"], []any{"reg-1", "reg-2"}) {
		t.Fatalf("create must send optimize and registry_ids: %v", body)
	}
	if !state.Optimize.ValueBool() || !state.RegistryIDs.Equal(k8sStringSet(t, "reg-1", "reg-2")) || state.UpgradedFromStd.ValueBool() || state.UpgradedFromStd.IsNull() {
		t.Fatalf("state must read optimize, registries and upgraded_from_standard back: %+v", state)
	}
}

// A create that chooses none of them sends the body an API before contract
// 0.20.0 accepts, and the cluster reads back from such an API.
func TestKubernetesClusterWorksWithAnAPIBefore020(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	fixture.legacy = true
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	created, state := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	if body := fixture.lastBody("POST /kubernetes/clusters"); body["optimize"] != nil || body["registry_ids"] != nil {
		t.Fatalf("nothing new may be sent unless chosen: %v", body)
	}
	if state.Optimize.ValueBool() || !state.RegistryIDs.Equal(k8sStringSet(t)) || !state.UpgradedFromStd.IsNull() {
		t.Fatalf("an older API: optimize false, no registries, upgraded_from_standard null: %+v", state)
	}
	read := resource.ReadResponse{State: created.State}
	r.Read(ctx, resource.ReadRequest{State: created.State}, &read)
	computeNoErrors(t, read.Diagnostics)
}

func TestKubernetesClusterUpdatesTierRegistriesAndOptimizeInPlace(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	plan := k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil))
	plan.RegistryIDs = k8sStringSet(t, "reg-1")
	created, state := k8sCreate(t, r, plan)
	computeNoErrors(t, created.Diagnostics)
	if state.Tier.ValueString() != "standard" || !state.RegistryIDs.Equal(k8sStringSet(t, "reg-1")) {
		t.Fatalf("created: %+v", state)
	}

	// standard -> ha, Optimize on, reg-1 -> reg-2, all in one apply.
	next := state
	next.Tier, next.Optimize, next.RegistryIDs = types.StringValue("ha"), types.BoolValue(true), k8sStringSet(t, "reg-2")
	next.State, next.CustomerAPIEndpoint, next.UpgradedFromStd = types.StringUnknown(), types.StringUnknown(), types.BoolUnknown()
	modified := resource.ModifyPlanResponse{Plan: computePlanState(t, r, next)}
	r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: modified.Plan, State: created.State}, &modified)
	computeNoErrors(t, modified.Diagnostics)
	if modified.Plan.Raw.IsFullyKnown() {
		t.Fatal("an in-place change the API carries out must leave the cluster's state unknown")
	}
	var sku types.String
	computeNoErrors(t, modified.Plan.GetAttribute(ctx, path.Root("tier_sku_code"), &sku))
	if !sku.IsUnknown() {
		t.Fatalf("the tier upgrade must leave tier_sku_code unknown, got %v", sku)
	}
	before := fixture.requestCount()
	updated := resource.UpdateResponse{State: created.State}
	r.Update(ctx, resource.UpdateRequest{Plan: modified.Plan, State: created.State}, &updated)
	computeNoErrors(t, updated.Diagnostics)
	want := []string{
		"POST /kubernetes/clusters/c-1/tier",
		"DELETE /kubernetes/clusters/c-1/registries/reg-1",
		"POST /kubernetes/clusters/c-1/registries",
		"POST /kubernetes/clusters/c-1/optimize",
	}
	if got := fixture.changesAfter(before); !reflect.DeepEqual(got, want) {
		t.Fatalf("changes: got %v, want %v", got, want)
	}
	if body := fixture.lastBody("POST /kubernetes/clusters/c-1/tier"); !reflect.DeepEqual(body, map[string]any{"tier": "ha"}) {
		t.Fatalf("tier body: %v", body)
	}
	if body := fixture.lastBody("POST /kubernetes/clusters/c-1/registries"); !reflect.DeepEqual(body, map[string]any{"registry_ids": []any{"reg-2"}}) {
		t.Fatalf("attach body: %v", body)
	}
	for _, key := range want {
		if keys := fixture.keys[key]; len(keys) != 1 || keys[0] == "" {
			t.Fatalf("%s must carry one Idempotency-Key: %v", key, keys)
		}
	}
	var after kubernetesClusterModel
	computeNoErrors(t, updated.State.Get(ctx, &after))
	if after.Tier.ValueString() != "ha" || !after.UpgradedFromStd.ValueBool() || !after.Optimize.ValueBool() || !after.RegistryIDs.Equal(k8sStringSet(t, "reg-2")) || after.State.ValueString() != "running" {
		t.Fatalf("updated state: %+v", after)
	}

	// Optimize off is a DELETE.
	off := after
	off.Optimize = types.BoolValue(false)
	before = fixture.requestCount()
	again := resource.UpdateResponse{State: updated.State}
	r.Update(ctx, resource.UpdateRequest{Plan: computePlanState(t, r, off), State: updated.State}, &again)
	computeNoErrors(t, again.Diagnostics)
	if got := fixture.changesAfter(before); !reflect.DeepEqual(got, []string{"DELETE /kubernetes/clusters/c-1/optimize"}) {
		t.Fatalf("optimize off: %v", got)
	}
}

// A refused change is shown as the API answers it, and state records what the
// cluster is now.
func TestKubernetesClusterUpdateRelaysOptimizeRefusal(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	created, state := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	next := state
	next.Optimize = types.BoolValue(true)
	updated := resource.UpdateResponse{State: created.State}
	r.Update(ctx, resource.UpdateRequest{Plan: computePlanState(t, r, next), State: created.State}, &updated)
	if !updated.Diagnostics.HasError() || !strings.Contains(updated.Diagnostics.Errors()[0].Detail(), "optimize_requires_ha") {
		t.Fatalf("the API's refusal must be shown: %v", updated.Diagnostics)
	}
	var after kubernetesClusterModel
	computeNoErrors(t, updated.State.Get(ctx, &after))
	if after.Optimize.ValueBool() {
		t.Fatal("state must keep Optimize off")
	}
}

func TestKubernetesClusterTierPlan(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		state, plan string
		refused     bool
	}{
		{"standard", "ha", false},
		{"ha", "ha", false},
		{"ha", "standard", true},
		{"", "standard", false}, // create
	} {
		req := planmodifier.StringRequest{Path: path.Root("tier"), PlanValue: types.StringValue(tc.plan), StateValue: types.StringNull()}
		if tc.state != "" {
			req.StateValue = types.StringValue(tc.state)
		}
		resp := planmodifier.StringResponse{PlanValue: req.PlanValue}
		kubernetesTierChange{}.PlanModifyString(ctx, req, &resp)
		if resp.Diagnostics.HasError() != tc.refused || resp.RequiresReplace {
			t.Fatalf("%s -> %s: refused=%v replace=%v %v", tc.state, tc.plan, resp.Diagnostics.HasError(), resp.RequiresReplace, resp.Diagnostics)
		}
	}
	// The schema no longer replaces the cluster for a tier change.
	var sch resource.SchemaResponse
	(&kubernetesClusterResource{}).Schema(ctx, resource.SchemaRequest{}, &sch)
	for _, modifier := range sch.Schema.Attributes["tier"].(interface {
		StringPlanModifiers() []planmodifier.String
	}).StringPlanModifiers() {
		resp := planmodifier.StringResponse{PlanValue: types.StringValue("ha")}
		modifier.PlanModifyString(ctx, planmodifier.StringRequest{Path: path.Root("tier"), PlanValue: types.StringValue("ha"), StateValue: types.StringValue("standard"), ConfigValue: types.StringValue("ha")}, &resp)
		if resp.RequiresReplace {
			t.Fatal("standard to ha must not replace the cluster")
		}
	}
}

// A change that only records settings keeps upgraded_from_standard known.
func TestKubernetesClusterRecordedChangeKeepsUpgradedFromStandard(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	created, state := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	next := state
	next.DeleteVpc, next.DeleteNatGateway = types.BoolValue(true), types.BoolValue(true)
	next.State, next.CustomerAPIEndpoint, next.UpgradedFromStd = types.StringUnknown(), types.StringUnknown(), types.BoolUnknown()
	modified := resource.ModifyPlanResponse{Plan: computePlanState(t, r, next)}
	r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: modified.Plan, State: created.State}, &modified)
	computeNoErrors(t, modified.Diagnostics)
	var upgraded types.Bool
	computeNoErrors(t, modified.Plan.GetAttribute(ctx, path.Root("upgraded_from_standard"), &upgraded))
	if upgraded.IsUnknown() || upgraded.ValueBool() {
		t.Fatalf("upgraded_from_standard must stay known: %v", upgraded)
	}
}

// ---------------------------------------------------------------- ibee_kubernetes_cluster_access

func k8sAccessPlan(t *testing.T, mode string, members map[string]string) kubernetesAccessModel {
	t.Helper()
	m := kubernetesAccessModel{ClusterID: types.StringValue("c-1"), Mode: types.StringValue(mode), Members: types.SetNull(kubernetesAccessMemberType),
		OwnerUserID: types.StringUnknown(), RevokedOnLastChange: types.Int64Unknown()}
	if members != nil {
		values := []attr.Value{}
		for user, role := range members {
			values = append(values, types.ObjectValueMust(kubernetesAccessMemberType.AttrTypes, map[string]attr.Value{"user_id": types.StringValue(user), "role": types.StringValue(role)}))
		}
		m.Members = types.SetValueMust(kubernetesAccessMemberType, values)
	}
	return m
}

func TestKubernetesClusterAccessLifecycle(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	client := computeTestClient(t, fixture.ServeHTTP)
	created, _ := k8sCreate(t, &kubernetesClusterResource{client: client}, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	r := &kubernetesAccessResource{client: client}

	// Create: members mode with two people; the API reports one kubeconfig revoked.
	fixture.revokeOnChange = 1
	plan := k8sAccessPlan(t, "members", map[string]string{"user-b": "read", "user-a": "admin"})
	create := resource.CreateResponse{State: computeState(t, r, nil)}
	r.Create(ctx, resource.CreateRequest{Plan: computePlanState(t, r, plan)}, &create)
	computeNoErrors(t, create.Diagnostics)
	want := map[string]any{"mode": "members", "members": []any{
		map[string]any{"user_id": "user-a", "role": "admin"}, map[string]any{"user_id": "user-b", "role": "read"},
	}}
	if body := fixture.lastBody("PUT /kubernetes/clusters/c-1/access"); !reflect.DeepEqual(body, want) {
		t.Fatalf("create body: got %v, want %v", body, want)
	}
	if keys := fixture.keys["PUT /kubernetes/clusters/c-1/access"]; len(keys) != 0 {
		t.Fatalf("the access PUT takes no Idempotency-Key: %v", keys)
	}
	var state kubernetesAccessModel
	computeNoErrors(t, create.State.Get(ctx, &state))
	if state.Mode.ValueString() != "members" || len(state.Members.Elements()) != 2 || state.OwnerUserID.ValueString() != "user-owner" || state.RevokedOnLastChange.ValueInt64() != 1 {
		t.Fatalf("created state: %+v", state)
	}

	// Read keeps the last change's count.
	read := resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
	computeNoErrors(t, read.Diagnostics)
	computeNoErrors(t, read.State.Get(ctx, &state))
	if state.RevokedOnLastChange.ValueInt64() != 1 || !state.Members.Equal(func() types.Set {
		var s kubernetesAccessModel
		computeNoErrors(t, create.State.Get(ctx, &s))
		return s.Members
	}()) {
		t.Fatalf("read state: %+v", state)
	}

	// Update: workspace mode, and move ownership.
	fixture.revokeOnChange = 0
	next := k8sAccessPlan(t, "workspace", nil)
	next.OwnerUserID = types.StringValue("user-new")
	update := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{Plan: computePlanState(t, r, next), State: read.State}, &update)
	computeNoErrors(t, update.Diagnostics)
	if body := fixture.lastBody("PUT /kubernetes/clusters/c-1/access"); !reflect.DeepEqual(body, map[string]any{"mode": "workspace", "owner_user_id": "user-new"}) {
		t.Fatalf("update body: %v", body)
	}
	computeNoErrors(t, update.State.Get(ctx, &state))
	if state.Mode.ValueString() != "workspace" || !state.Members.IsNull() || state.OwnerUserID.ValueString() != "user-new" || state.RevokedOnLastChange.ValueInt64() != 0 {
		t.Fatalf("updated state: %+v", state)
	}

	// The same owner again is not sent.
	same := next
	same.Mode = types.StringValue("owner")
	again := resource.UpdateResponse{State: update.State}
	r.Update(ctx, resource.UpdateRequest{Plan: computePlanState(t, r, same), State: update.State}, &again)
	computeNoErrors(t, again.Diagnostics)
	if body := fixture.lastBody("PUT /kubernetes/clusters/c-1/access"); !reflect.DeepEqual(body, map[string]any{"mode": "owner"}) {
		t.Fatalf("an unchanged owner must not be sent: %v", body)
	}

	// Destroy sets it back to owner-only.
	del := resource.DeleteResponse{}
	r.Delete(ctx, resource.DeleteRequest{State: update.State}, &del)
	computeNoErrors(t, del.Diagnostics)
	if body := fixture.lastBody("PUT /kubernetes/clusters/c-1/access"); !reflect.DeepEqual(body, map[string]any{"mode": "owner"}) {
		t.Fatalf("delete body: %v", body)
	}

	// Import by cluster ID.
	imported := resource.ImportStateResponse{State: computeState(t, r, nil)}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "c-1"}, &imported)
	computeNoErrors(t, imported.Diagnostics)
	importRead := resource.ReadResponse{State: imported.State}
	r.Read(ctx, resource.ReadRequest{State: imported.State}, &importRead)
	computeNoErrors(t, importRead.Diagnostics)
	computeNoErrors(t, importRead.State.Get(ctx, &state))
	if state.ClusterID.ValueString() != "c-1" || state.Mode.ValueString() != "owner" || !state.Members.IsNull() {
		t.Fatalf("imported state: %+v", state)
	}
}

func TestKubernetesClusterAccessRelaysForbidden(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	client := computeTestClient(t, fixture.ServeHTTP)
	created, _ := k8sCreate(t, &kubernetesClusterResource{client: client}, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	fixture.accessForbidden = true
	r := &kubernetesAccessResource{client: client}
	create := resource.CreateResponse{State: computeState(t, r, nil)}
	r.Create(ctx, resource.CreateRequest{Plan: computePlanState(t, r, k8sAccessPlan(t, "workspace", nil))}, &create)
	if !create.Diagnostics.HasError() || !strings.Contains(create.Diagnostics.Errors()[0].Detail(), "access_forbidden") {
		t.Fatalf("the API's refusal must be shown: %v", create.Diagnostics)
	}
}

func TestKubernetesClusterAccessValidateConfig(t *testing.T) {
	ctx := context.Background()
	r := &kubernetesAccessResource{}
	for _, tc := range []struct {
		mode    string
		members map[string]string
		refused bool
	}{
		{"members", map[string]string{"user-a": "admin"}, false},
		{"members", nil, false},
		{"workspace", nil, false},
		{"workspace", map[string]string{"user-a": "read"}, true},
		{"owner", map[string]string{}, false},
	} {
		st := computePlanState(t, r, k8sAccessPlan(t, tc.mode, tc.members))
		resp := resource.ValidateConfigResponse{}
		r.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: st.Schema, Raw: st.Raw}}, &resp)
		if resp.Diagnostics.HasError() != tc.refused {
			t.Fatalf("%s %v: refused=%v %v", tc.mode, tc.members, resp.Diagnostics.HasError(), resp.Diagnostics)
		}
	}
}

// ---------------------------------------------------------------- ibee_kubernetes_kubeconfigs

func TestKubernetesKubeconfigsDataSource(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	client := computeTestClient(t, fixture.ServeHTTP)
	created, _ := k8sCreate(t, &kubernetesClusterResource{client: client}, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	resp := dataSourceRead(t, &kubernetesKubeconfigsDataSource{client: client}, map[string]attr.Value{"cluster_id": types.StringValue("c-1")})
	computeNoErrors(t, resp.Diagnostics)
	var m kubernetesKubeconfigsModel
	computeNoErrors(t, resp.State.Get(ctx, &m))
	if !m.CanManage.ValueBool() || len(m.Kubeconfigs) != 2 {
		t.Fatalf("kubeconfigs: %+v", m)
	}
	first, second := m.Kubeconfigs[0], m.Kubeconfigs[1]
	if first.ID.ValueString() != "kc-2" || first.Role.ValueString() != "read" || first.Status.ValueString() != "active" || !first.RevokedAt.IsNull() || !first.RevokeReason.IsNull() ||
		second.Status.ValueString() != "revoked" || second.RevokeReason.ValueString() != "user" || second.ExpiresAt.ValueString() != "2027-01-06T09:00:00Z" {
		t.Fatalf("kubeconfig mapping: %+v", m.Kubeconfigs)
	}
	if fixture.count("POST /kubernetes/clusters/c-1/kubeconfig") != 0 {
		t.Fatal("listing must never generate a kubeconfig")
	}
}
