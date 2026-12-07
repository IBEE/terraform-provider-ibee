package provider

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func k8sTestPool(replicas *int64, autoscaling *[2]int64) types.Object {
	values := map[string]attr.Value{
		"id": types.StringUnknown(), "name": types.StringValue("workers"), "sku_code": types.StringValue("PERFORMA-2-4-80"),
		"replicas": types.Int64PointerValue(replicas), "autoscaling": types.ObjectNull(kubernetesAutoscalingType.AttrTypes), "state": types.StringUnknown(),
	}
	if autoscaling != nil {
		values["autoscaling"] = types.ObjectValueMust(kubernetesAutoscalingType.AttrTypes, map[string]attr.Value{"min_replicas": types.Int64Value(autoscaling[0]), "max_replicas": types.Int64Value(autoscaling[1])})
	}
	return types.ObjectValueMust(kubernetesClusterPoolType.AttrTypes, values)
}

func k8sTestClusterPlan(name string, pool types.Object) kubernetesClusterModel {
	return kubernetesClusterModel{
		ID: types.StringUnknown(), Name: types.StringValue(name), SiteID: types.StringUnknown(), KubernetesVersion: types.StringValue("v1.37.1"),
		Tier: types.StringUnknown(), TierSKUCode: types.StringUnknown(), NetworkMode: types.StringValue("create"), VpcID: types.StringUnknown(),
		SubnetID: types.StringUnknown(), Connectivity: types.StringUnknown(), NatGatewayID: types.StringUnknown(), FirewallGroupID: types.StringUnknown(),
		State: types.StringUnknown(), CustomerAPIEndpoint: types.StringUnknown(), NodePool: pool,
		DeleteVpc: types.BoolValue(false), DeleteNatGateway: types.BoolValue(false), Timeouts: types.ObjectNull(kubernetesTimeoutsType.AttrTypes),
		DeleteAllCreated: types.BoolValue(false), DeleteLBIDs: types.SetNull(types.StringType), DeleteVolumeIDs: types.SetNull(types.StringType),
		UpgradedFromStd: types.BoolUnknown(), Optimize: types.BoolUnknown(), RegistryIDs: types.SetUnknown(types.StringType),
	}
}

func int64p(v int64) *int64 { return &v }

// k8sCreate creates a cluster through the resource and returns its state.
func k8sCreate(t *testing.T, r *kubernetesClusterResource, plan kubernetesClusterModel) (resource.CreateResponse, kubernetesClusterModel) {
	t.Helper()
	resp := resource.CreateResponse{State: computeState(t, r, nil)}
	r.Create(context.Background(), resource.CreateRequest{Plan: computePlanState(t, r, plan)}, &resp)
	var state kubernetesClusterModel
	if !resp.State.Raw.IsNull() {
		computeNoErrors(t, resp.State.Get(context.Background(), &state))
	}
	return resp, state
}

func TestKubernetesClusterCreateWaitsForTheOperation(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	fixture.pollsToFinish = 2
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	resp, state := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, resp.Diagnostics)

	want := map[string]any{
		"name": "web", "kubernetes_version": "v1.37.1", "network": map[string]any{"mode": "create"}, "connectivity": "nat",
		"node_pools": []any{map[string]any{"name": "workers", "sku_code": "PERFORMA-2-4-80", "replicas": float64(2)}},
	}
	if body := fixture.lastBody("POST /kubernetes/clusters"); !reflect.DeepEqual(body, want) {
		t.Fatalf("create must send the configured cluster and nothing unset:\n got %v\nwant %v", body, want)
	}
	if key := fixture.keys["POST /kubernetes/clusters"]; len(key) != 1 || !strings.HasPrefix(key[0], "tf-") {
		t.Fatalf("create must carry an Idempotency-Key: %v", key)
	}
	if n := fixture.count("GET /kubernetes/operations/op-3"); n != 3 {
		t.Fatalf("create must follow its operation until it succeeds: %d reads", n)
	}
	pool := state.NodePool.Attributes()
	if state.ID.ValueString() != "c-1" || state.State.ValueString() != "running" || state.Tier.ValueString() != "standard" ||
		state.TierSKUCode.ValueString() != "MK8S-CLUSTER-STANDARD" || state.VpcID.ValueString() != "vpc-c-1" || state.SubnetID.ValueString() != "subnet-c-1" ||
		state.NatGatewayID.ValueString() != "nat-c-1" || state.SiteID.ValueString() != "site-hyd" || state.Connectivity.ValueString() != "nat" ||
		state.CustomerAPIEndpoint.ValueString() != k8sTestHost || pool["id"].(types.String).ValueString() != "pool-2" || pool["state"].(types.String).ValueString() != "ready" ||
		!pool["autoscaling"].IsNull() || state.DeleteVpc.ValueBool() {
		t.Fatalf("unexpected state after create: %+v", state)
	}

	read := resource.ReadResponse{State: resp.State}
	r.Read(ctx, resource.ReadRequest{State: resp.State}, &read)
	computeNoErrors(t, read.Diagnostics)
	if !read.State.Raw.Equal(resp.State.Raw) {
		t.Fatal("refresh changed a settled cluster")
	}
}

func TestKubernetesClusterCreateExistingNetwork(t *testing.T) {
	fixture := newK8sFixture(t)
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	plan := k8sTestClusterPlan("web", k8sTestPool(nil, &[2]int64{1, 3}))
	plan.NetworkMode, plan.VpcID, plan.SubnetID = types.StringValue("existing"), types.StringValue("vpc-own"), types.StringValue("subnet-own")
	plan.SiteID, plan.Tier = types.StringValue("site-1"), types.StringValue("ha")
	resp, state := k8sCreate(t, r, plan)
	computeNoErrors(t, resp.Diagnostics)
	body := fixture.lastBody("POST /kubernetes/clusters")
	if !reflect.DeepEqual(body["network"], map[string]any{"mode": "existing", "vpc_id": "vpc-own", "subnet_id": "subnet-own"}) || body["site_id"] != "site-1" || body["tier"] != "ha" {
		t.Fatalf("create must send the configured network, site and tier: %v", body)
	}
	pool := body["node_pools"].([]any)[0].(map[string]any)
	if _, ok := pool["replicas"]; ok || !reflect.DeepEqual(pool["autoscaling"], map[string]any{"min_replicas": float64(1), "max_replicas": float64(3)}) {
		t.Fatalf("an autoscaling pool sends only its bounds: %v", pool)
	}
	if state.NatGatewayID.IsUnknown() || !state.NatGatewayID.IsNull() || state.VpcID.ValueString() != "vpc-own" || !state.NodePool.Attributes()["replicas"].IsNull() {
		t.Fatalf("unexpected state: %+v", state)
	}
}

func TestKubernetesClusterBillingRefusalShowsTheReason(t *testing.T) {
	fixture := newK8sFixture(t)
	fixture.deniedName = "web"
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	resp, _ := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	if !resp.Diagnostics.HasError() {
		t.Fatal("a billing refusal must fail the create")
	}
	detail := resp.Diagnostics.Errors()[0].Detail()
	for _, want := range []string{"HTTP 402", "billing_denied", "insufficient_balance", "Add funds to your wallet"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("the refusal must show %q: %s", want, detail)
		}
	}
	if !resp.State.Raw.IsNull() || fixture.count("POST /kubernetes/clusters") != 1 {
		t.Fatal("a refused create keeps nothing in state and is not retried")
	}
}

func TestKubernetesClusterFailedOperationKeepsTheCluster(t *testing.T) {
	fixture := newK8sFixture(t)
	fixture.failKind = "create_cluster"
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	resp, state := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	if !resp.Diagnostics.HasError() {
		t.Fatal("a failed operation must fail the create")
	}
	detail := resp.Diagnostics.Errors()[0].Detail()
	for _, want := range []string{"create_cluster", "failed", "phase workers", "worker_capacity_exhausted", "No worker capacity at HYD."} {
		if !strings.Contains(detail, want) {
			t.Fatalf("the failure must show %q: %s", want, detail)
		}
	}
	if state.ID.ValueString() != "c-1" || state.NodePool.Attributes()["id"].(types.String).ValueString() != "pool-2" {
		t.Fatalf("the cluster must stay in state so it can be destroyed: %+v", state)
	}
}

func TestKubernetesClusterTimeoutNamesTheWait(t *testing.T) {
	fixture := newK8sFixture(t)
	fixture.pollsToFinish = 1 << 30
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	plan := k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil))
	plan.Timeouts = types.ObjectValueMust(kubernetesTimeoutsType.AttrTypes, map[string]attr.Value{"create": types.StringValue("50ms"), "update": types.StringNull(), "delete": types.StringNull()})
	resp, state := k8sCreate(t, r, plan)
	if !resp.Diagnostics.HasError() || state.ID.ValueString() == "" {
		t.Fatal("a timed-out create must fail and keep the cluster in state")
	}
	detail := resp.Diagnostics.Errors()[0].Detail()
	for _, want := range []string{"did not finish before the timeout", "running", "phase workers", "waiting for worker_capacity"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("the timeout must say %q: %s", want, detail)
		}
	}
}

func TestKubernetesClusterResizesInPlace(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	created, _ := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	poolPath := "PATCH /kubernetes/clusters/c-1/node-pools/pool-2"

	update := func(prior resource.UpdateResponse, replicas *int64, autoscaling *[2]int64) resource.UpdateResponse {
		t.Helper()
		var current kubernetesClusterModel
		computeNoErrors(t, prior.State.Get(ctx, &current))
		plan := current
		values := k8sTestPool(replicas, autoscaling).Attributes()
		values["id"] = current.NodePool.Attributes()["id"]
		plan.NodePool = types.ObjectValueMust(kubernetesClusterPoolType.AttrTypes, values)
		plan.State = types.StringUnknown()
		resp := resource.UpdateResponse{State: prior.State}
		r.Update(ctx, resource.UpdateRequest{Plan: computePlanState(t, r, plan), State: prior.State}, &resp)
		computeNoErrors(t, resp.Diagnostics)
		return resp
	}
	first := update(resource.UpdateResponse{State: created.State}, int64p(3), nil)
	if body := fixture.lastBody(poolPath); !reflect.DeepEqual(body, map[string]any{"replicas": float64(3)}) {
		t.Fatalf("a replicas change must send only the new count: %v", body)
	}
	second := update(first, nil, &[2]int64{2, 5})
	if body := fixture.lastBody(poolPath); !reflect.DeepEqual(body, map[string]any{"autoscaling": map[string]any{"min_replicas": float64(2), "max_replicas": float64(5)}}) {
		t.Fatalf("switching to autoscaling must send only the bounds: %v", body)
	}
	var resized kubernetesClusterModel
	computeNoErrors(t, second.State.Get(ctx, &resized))
	pool := resized.NodePool.Attributes()
	if !pool["replicas"].IsNull() || pool["autoscaling"].IsNull() || pool["state"].(types.String).ValueString() != "ready" || fixture.count(poolPath) != 2 {
		t.Fatalf("unexpected pool after resize: %v", pool)
	}

	// A size the pool already has (409 replicas_unchanged) is not an error.
	fixture.mu.Lock()
	fixture.pool("c-1", "pool-2")["replicas"], fixture.pool("c-1", "pool-2")["autoscaling"] = float64(4), nil
	fixture.mu.Unlock()
	third := update(second, int64p(4), nil)
	var settled kubernetesClusterModel
	computeNoErrors(t, third.State.Get(ctx, &settled))
	if settled.NodePool.Attributes()["replicas"].(types.Int64).ValueInt64() != 4 || fixture.count(poolPath) != 3 {
		t.Fatal("replicas_unchanged must record the pool as it is")
	}

	// delete_vpc and delete_nat_gateway are only recorded: ModifyPlan keeps the
	// values the framework marks unknown for an update, and Update sends nothing.
	plan := settled
	plan.DeleteVpc, plan.DeleteNatGateway = types.BoolValue(true), types.BoolValue(true)
	plan.State, plan.CustomerAPIEndpoint = types.StringUnknown(), types.StringUnknown()
	poolValues := settled.NodePool.Attributes()
	poolValues["state"] = types.StringUnknown()
	plan.NodePool = types.ObjectValueMust(kubernetesClusterPoolType.AttrTypes, poolValues)
	modified := resource.ModifyPlanResponse{Plan: computePlanState(t, r, plan)}
	r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: modified.Plan, State: third.State}, &modified)
	computeNoErrors(t, modified.Diagnostics)
	if !modified.Plan.Raw.IsFullyKnown() {
		t.Fatal("a record-only change must keep the service's values in the plan")
	}
	before := len(fixture.requests)
	recorded := resource.UpdateResponse{State: third.State}
	r.Update(ctx, resource.UpdateRequest{Plan: modified.Plan, State: third.State}, &recorded)
	computeNoErrors(t, recorded.Diagnostics)
	var kept kubernetesClusterModel
	computeNoErrors(t, recorded.State.Get(ctx, &kept))
	if len(fixture.requests) != before || !kept.DeleteVpc.ValueBool() || !kept.State.Equal(settled.State) {
		t.Fatalf("recording delete options must send nothing: %v", fixture.requests[before:])
	}

	// A resize leaves them unknown: the operation moves them on.
	poolValues["replicas"] = types.Int64Value(5)
	plan.NodePool = types.ObjectValueMust(kubernetesClusterPoolType.AttrTypes, poolValues)
	resizing := resource.ModifyPlanResponse{Plan: computePlanState(t, r, plan)}
	r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: resizing.Plan, State: third.State}, &resizing)
	computeNoErrors(t, resizing.Diagnostics)
	if resizing.Plan.Raw.IsFullyKnown() {
		t.Fatal("a resize must leave the cluster's state unknown")
	}
}

func TestKubernetesClusterDeleteWithItsNetwork(t *testing.T) {
	ctx := context.Background()
	ids := func(values ...string) types.Set {
		if values == nil {
			return types.SetNull(types.StringType)
		}
		set, diags := types.SetValueFrom(ctx, types.StringType, values)
		computeNoErrors(t, diags)
		return set
	}
	for _, tc := range []struct {
		name          string
		vpc, nat, all bool
		lbs, volumes  types.Set
		want          map[string]any
	}{
		{"keep", false, false, false, ids(), ids(), nil},
		{"empty ID lists keep", false, false, false, ids([]string{}...), ids([]string{}...), nil},
		{"NAT only", false, true, false, ids(), ids(), map[string]any{"delete": map[string]any{"vpc": false, "nat_gateway": true}}},
		{"volumes only", false, false, false, ids(), ids("vol-1"), map[string]any{"delete": map[string]any{"vpc": false, "nat_gateway": false, "volumes": []any{"vol-1"}}}},
		{"vpc, NAT and load balancer", true, true, false, ids("lb-1"), ids(), map[string]any{"delete": map[string]any{"vpc": true, "nat_gateway": true, "load_balancers": []any{"lb-1"}}}},
		{"all", false, false, true, ids(), ids(), map[string]any{"delete": map[string]any{"all": true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newK8sFixture(t)
			fixture.made, fixture.madeLBs = []string{"lb-1", "vol-1"}, 1
			r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
			created, state := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
			computeNoErrors(t, created.Diagnostics)
			state.DeleteVpc, state.DeleteNatGateway = types.BoolValue(tc.vpc), types.BoolValue(tc.nat)
			state.DeleteAllCreated, state.DeleteLBIDs, state.DeleteVolumeIDs = types.BoolValue(tc.all), tc.lbs, tc.volumes
			fixture.busy = 1 // a node pool change is still running
			del := resource.DeleteResponse{}
			r.Delete(ctx, resource.DeleteRequest{State: computeState(t, r, state)}, &del)
			computeNoErrors(t, del.Diagnostics)
			if body := fixture.lastBody("DELETE /kubernetes/clusters/c-1"); !reflect.DeepEqual(body, tc.want) {
				t.Fatalf("delete body: got %v, want %v", body, tc.want)
			}
			keys := fixture.keys["DELETE /kubernetes/clusters/c-1"]
			if len(keys) != 2 || keys[0] != keys[1] {
				t.Fatalf("409 operation_in_progress must be retried with the same key: %v", keys)
			}
			if fixture.clusters["c-1"]["state"] != "deleted" || fixture.count("GET /kubernetes/clusters/c-1") == 0 {
				t.Fatal("destroy must wait until the cluster read answers 404")
			}
		})
	}
}

func TestKubernetesClusterDeleteRelaysVPCRefusal(t *testing.T) {
	fixture := newK8sFixture(t)
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	created, state := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	state.DeleteVpc = types.BoolValue(true)
	del := resource.DeleteResponse{}
	r.Delete(context.Background(), resource.DeleteRequest{State: computeState(t, r, state)}, &del)
	if !del.Diagnostics.HasError() || !strings.Contains(del.Diagnostics.Errors()[0].Detail(), "vpc_needs_nat_gateway") {
		t.Fatalf("the API's refusal must be shown: %v", del.Diagnostics)
	}
}

func TestKubernetesClusterDeleteRelaysLoadBalancerRefusals(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		lbs  []string
		want string
	}{
		{"VPC without its load balancers", nil, "vpc_has_load_balancers"},
		{"an ID the preview doesn't list", []string{"lb-other"}, "not_cluster_resource"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newK8sFixture(t)
			fixture.made, fixture.madeLBs = []string{"lb-1", "vol-1"}, 1
			r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
			created, state := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
			computeNoErrors(t, created.Diagnostics)
			state.DeleteVpc, state.DeleteNatGateway = types.BoolValue(true), types.BoolValue(true)
			state.DeleteLBIDs = types.SetNull(types.StringType)
			if tc.lbs != nil {
				set, diags := types.SetValueFrom(ctx, types.StringType, tc.lbs)
				computeNoErrors(t, diags)
				state.DeleteLBIDs = set
			}
			del := resource.DeleteResponse{}
			r.Delete(ctx, resource.DeleteRequest{State: computeState(t, r, state)}, &del)
			if !del.Diagnostics.HasError() || !strings.Contains(del.Diagnostics.Errors()[0].Detail(), tc.want) {
				t.Fatalf("the API's refusal %s must be shown: %v", tc.want, del.Diagnostics)
			}
		})
	}
}

func TestKubernetesClusterValidateConfigAllIsAlone(t *testing.T) {
	ctx := context.Background()
	r := &kubernetesClusterResource{}
	for _, tc := range []struct {
		name  string
		edit  func(*kubernetesClusterModel)
		error bool
	}{
		{"all alone", func(m *kubernetesClusterModel) { m.DeleteAllCreated = types.BoolValue(true) }, false},
		{"all with false others", func(m *kubernetesClusterModel) {
			m.DeleteAllCreated, m.DeleteVpc, m.DeleteNatGateway = types.BoolValue(true), types.BoolValue(false), types.BoolValue(false)
		}, false},
		{"all with the VPC", func(m *kubernetesClusterModel) {
			m.DeleteAllCreated, m.DeleteVpc = types.BoolValue(true), types.BoolValue(true)
		}, true},
		{"all with volumes", func(m *kubernetesClusterModel) {
			m.DeleteAllCreated = types.BoolValue(true)
			m.DeleteVolumeIDs, _ = types.SetValueFrom(ctx, types.StringType, []string{"vol-1"})
		}, true},
		{"choices without all", func(m *kubernetesClusterModel) {
			m.DeleteVpc, m.DeleteNatGateway = types.BoolValue(true), types.BoolValue(true)
			m.DeleteLBIDs, _ = types.SetValueFrom(ctx, types.StringType, []string{"lb-1"})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil))
			tc.edit(&m)
			st := computePlanState(t, r, m)
			resp := resource.ValidateConfigResponse{}
			r.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: st.Schema, Raw: st.Raw}}, &resp)
			if resp.Diagnostics.HasError() != tc.error {
				t.Fatalf("error = %v, want %v: %v", resp.Diagnostics.HasError(), tc.error, resp.Diagnostics)
			}
		})
	}
}

func TestKubernetesClusterImportPicksTheOldestPool(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	r := &kubernetesClusterResource{client: computeTestClient(t, fixture.ServeHTTP)}
	created, _ := k8sCreate(t, r, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	pools := &kubernetesNodePoolResource{client: r.client}
	extra := resource.CreateResponse{State: computeState(t, pools, nil)}
	pools.Create(ctx, resource.CreateRequest{Plan: computePlanState(t, pools, k8sTestNodePoolPlan("c-1", "batch"))}, &extra)
	computeNoErrors(t, extra.Diagnostics)

	imported := resource.ImportStateResponse{State: computeState(t, r, nil)}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "c-1"}, &imported)
	computeNoErrors(t, imported.Diagnostics)
	read := resource.ReadResponse{State: imported.State}
	r.Read(ctx, resource.ReadRequest{State: imported.State}, &read)
	computeNoErrors(t, read.Diagnostics)
	var state kubernetesClusterModel
	computeNoErrors(t, read.State.Get(ctx, &state))
	pool := state.NodePool.Attributes()
	if pool["id"].(types.String).ValueString() != "pool-2" || pool["name"].(types.String).ValueString() != "workers" ||
		state.DeleteVpc.IsNull() || state.DeleteVpc.ValueBool() || state.Name.ValueString() != "web" || state.NetworkMode.ValueString() != "create" {
		t.Fatalf("import must read the cluster with its first pool: %+v", state)
	}
	var createdState kubernetesClusterModel
	computeNoErrors(t, created.State.Get(ctx, &createdState))
	if !reflect.DeepEqual(state, createdState) {
		t.Fatalf("import must match the created state:\n%+v\n%+v", state, createdState)
	}
}

func k8sTestNodePoolPlan(clusterID, name string) kubernetesNodePoolModel {
	return kubernetesNodePoolModel{
		ID: types.StringUnknown(), ClusterID: types.StringValue(clusterID), Name: types.StringValue(name), SKUCode: types.StringValue("PERFORMA-4-8-160"),
		Replicas: types.Int64Value(1), Autoscaling: types.ObjectNull(kubernetesAutoscalingType.AttrTypes), State: types.StringUnknown(),
		CPU: types.Int64Unknown(), MemoryMiB: types.Int64Unknown(), DiskGiB: types.Int64Unknown(), Timeouts: types.ObjectNull(kubernetesTimeoutsType.AttrTypes),
	}
}

func TestKubernetesNodePoolLifecycle(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	client := computeTestClient(t, fixture.ServeHTTP)
	cluster := &kubernetesClusterResource{client: client}
	created, _ := k8sCreate(t, cluster, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)

	r := &kubernetesNodePoolResource{client: client}
	fixture.busy = 2 // the cluster is still busy with another change
	create := resource.CreateResponse{State: computeState(t, r, nil)}
	r.Create(ctx, resource.CreateRequest{Plan: computePlanState(t, r, k8sTestNodePoolPlan("c-1", "batch"))}, &create)
	computeNoErrors(t, create.Diagnostics)
	poolsPath := "POST /kubernetes/clusters/c-1/node-pools"
	if keys := fixture.keys[poolsPath]; len(keys) != 3 || keys[0] != keys[1] || keys[1] != keys[2] {
		t.Fatalf("409 operation_in_progress must be retried with the same Idempotency-Key: %v", keys)
	}
	if body := fixture.lastBody(poolsPath); !reflect.DeepEqual(body, map[string]any{"name": "batch", "sku_code": "PERFORMA-4-8-160", "replicas": float64(1)}) {
		t.Fatalf("pool create body: %v", body)
	}
	var pool kubernetesNodePoolModel
	computeNoErrors(t, create.State.Get(ctx, &pool))
	if pool.ID.ValueString() != "pool-4" || pool.State.ValueString() != "ready" || pool.CPU.ValueInt64() != 2 || pool.MemoryMiB.ValueInt64() != 4096 || pool.DiskGiB.ValueInt64() != 80 {
		t.Fatalf("unexpected pool state: %+v", pool)
	}

	plan := pool
	plan.Replicas, plan.State = types.Int64Value(3), types.StringUnknown()
	update := resource.UpdateResponse{State: create.State}
	r.Update(ctx, resource.UpdateRequest{Plan: computePlanState(t, r, plan), State: create.State}, &update)
	computeNoErrors(t, update.Diagnostics)
	if body := fixture.lastBody("PATCH /kubernetes/clusters/c-1/node-pools/pool-4"); !reflect.DeepEqual(body, map[string]any{"replicas": float64(3)}) {
		t.Fatalf("resize body: %v", body)
	}

	imported := resource.ImportStateResponse{State: computeState(t, r, nil)}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "c-1/pool-4"}, &imported)
	computeNoErrors(t, imported.Diagnostics)
	read := resource.ReadResponse{State: imported.State}
	r.Read(ctx, resource.ReadRequest{State: imported.State}, &read)
	computeNoErrors(t, read.Diagnostics)
	if !read.State.Raw.Equal(update.State.Raw) {
		t.Fatal("import must read the same pool")
	}

	// Adding timeouts after an import only records them.
	var timed kubernetesNodePoolModel
	computeNoErrors(t, read.State.Get(ctx, &timed))
	timed.State = types.StringUnknown()
	timed.Timeouts = types.ObjectValueMust(kubernetesTimeoutsType.AttrTypes, map[string]attr.Value{"create": types.StringValue("5m"), "update": types.StringNull(), "delete": types.StringNull()})
	modified := resource.ModifyPlanResponse{Plan: computePlanState(t, r, timed)}
	r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: modified.Plan, State: read.State}, &modified)
	computeNoErrors(t, modified.Diagnostics)
	before := len(fixture.requests)
	recorded := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{Plan: modified.Plan, State: read.State}, &recorded)
	computeNoErrors(t, recorded.Diagnostics)
	if !modified.Plan.Raw.IsFullyKnown() || len(fixture.requests) != before {
		t.Fatalf("a timeouts-only change must send nothing: %v", fixture.requests[before:])
	}
	bad := resource.ImportStateResponse{State: computeState(t, r, nil)}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "pool-4"}, &bad)
	if !bad.Diagnostics.HasError() {
		t.Fatal("an import ID without the cluster must be refused")
	}

	del := resource.DeleteResponse{}
	r.Delete(ctx, resource.DeleteRequest{State: update.State}, &del)
	computeNoErrors(t, del.Diagnostics)
	if fixture.pool("c-1", "pool-4") != nil {
		t.Fatal("destroy must wait until the pool is gone")
	}
	gone := resource.ReadResponse{State: update.State}
	r.Read(ctx, resource.ReadRequest{State: update.State}, &gone)
	computeNoErrors(t, gone.Diagnostics)
	if !gone.State.Raw.IsNull() {
		t.Fatal("a deleted pool must leave state")
	}
}

func TestKubernetesNodePoolBillingRefusal(t *testing.T) {
	ctx := context.Background()
	refused := computeTestClient(t, func(w http.ResponseWriter, req *http.Request) {
		k8sError(w, 402, map[string]any{"error": "billing_denied", "billing_reason": "resource_limit_reached", "message": "The plan's VM limit is reached."})
	})
	r := &kubernetesNodePoolResource{client: refused}
	create := resource.CreateResponse{State: computeState(t, r, nil)}
	r.Create(ctx, resource.CreateRequest{Plan: computePlanState(t, r, k8sTestNodePoolPlan("c-1", "batch"))}, &create)
	if !create.Diagnostics.HasError() || !strings.Contains(create.Diagnostics.Errors()[0].Detail(), "billing_denied (resource_limit_reached): The plan's VM limit is reached.") {
		t.Fatalf("the refusal must be relayed: %v", create.Diagnostics)
	}
	if !create.State.Raw.IsNull() {
		t.Fatal("a refused pool keeps nothing in state")
	}
}

func TestKubernetesKubeconfigWaitsWhilePending(t *testing.T) {
	ctx := context.Background()
	fixture := newK8sFixture(t)
	client := computeTestClient(t, fixture.ServeHTTP)
	client.operationTimeout = 0 // the default (20m): the fixture is ready after two answers
	created, _ := k8sCreate(t, &kubernetesClusterResource{client: client}, k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil)))
	computeNoErrors(t, created.Diagnostics)
	fixture.kubeconfigPending = 2
	resp := dataSourceRead(t, &kubernetesKubeconfigDataSource{client: client}, map[string]attr.Value{"cluster_id": types.StringValue("c-1")})
	computeNoErrors(t, resp.Diagnostics)
	if n := fixture.count("POST /kubernetes/clusters/c-1/kubeconfig"); n != 3 {
		t.Fatalf("409 kubeconfig_pending must be asked again: %d requests", n)
	}
	var m kubernetesKubeconfigModel
	computeNoErrors(t, resp.State.Get(ctx, &m))
	if m.RawConfig.ValueString() != k8sTestKubeconfig() || m.Filename.ValueString() != "web.kubeconfig" || m.Host.ValueString() != k8sTestHost ||
		m.ClusterCACertificate.ValueString() != k8sTestCA || m.ClientCertificate.ValueString() != k8sTestCert || m.ClientKey.ValueString() != k8sTestKey {
		t.Fatalf("unexpected kubeconfig values: %+v", m)
	}

	var sch datasource.SchemaResponse
	(&kubernetesKubeconfigDataSource{}).Schema(ctx, datasource.SchemaRequest{}, &sch)
	for name, sensitive := range map[string]bool{"raw_config": true, "client_certificate": true, "client_key": true, "host": false, "cluster_ca_certificate": false} {
		if sch.Schema.Attributes[name].IsSensitive() != sensitive {
			t.Errorf("%s sensitive = %v, want %v", name, !sensitive, sensitive)
		}
	}
	var clusterSchema resource.SchemaResponse
	(&kubernetesClusterResource{}).Schema(ctx, resource.SchemaRequest{}, &clusterSchema)
	for name := range clusterSchema.Schema.Attributes {
		if strings.Contains(name, "kubeconfig") || strings.Contains(name, "client_key") || strings.Contains(name, "certificate") {
			t.Errorf("the cluster resource must not carry the kubeconfig (%s)", name)
		}
	}
}

func TestKubernetesKubeconfigRelaysClusterNotRunning(t *testing.T) {
	fixture := newK8sFixture(t)
	client := computeTestClient(t, fixture.ServeHTTP)
	fixture.pollsToFinish = 1 << 30
	plan := k8sTestClusterPlan("web", k8sTestPool(int64p(2), nil))
	plan.Timeouts = types.ObjectValueMust(kubernetesTimeoutsType.AttrTypes, map[string]attr.Value{"create": types.StringValue("10ms"), "update": types.StringNull(), "delete": types.StringNull()})
	k8sCreate(t, &kubernetesClusterResource{client: client}, plan)
	resp := dataSourceRead(t, &kubernetesKubeconfigDataSource{client: client}, map[string]attr.Value{"cluster_id": types.StringValue("c-1")})
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "cluster_not_running") || fixture.count("POST /kubernetes/clusters/c-1/kubeconfig") != 1 {
		t.Fatalf("cluster_not_running must be shown, not retried: %v", resp.Diagnostics)
	}
}

func TestParseKubeconfig(t *testing.T) {
	credentials, err := parseKubeconfig(k8sTestKubeconfig())
	if err != nil || credentials.host != k8sTestHost || credentials.clusterCA != k8sTestCA || credentials.clientKey != k8sTestKey {
		t.Fatalf("current context: %+v %v", credentials, err)
	}
	single := "clusters:\n- name: a\n  cluster: {server: 'https://a.test', certificate-authority-data: " + "Q0E=" + "}\nusers:\n- name: u\n  user: {client-certificate-data: Q0VSVA==, client-key-data: S0VZ}\n"
	credentials, err = parseKubeconfig(single)
	if err != nil || credentials.host != "https://a.test" || credentials.clusterCA != "CA" || credentials.clientCertificate != "CERT" || credentials.clientKey != "KEY" {
		t.Fatalf("one cluster and user without a context: %+v %v", credentials, err)
	}
	for _, bad := range []string{"secret-value: [unclosed", "clusters: []\n", "clusters:\n- name: a\n  cluster: {server: x, certificate-authority-data: '%%%secret'}\nusers: []\n"} {
		_, err := parseKubeconfig(bad)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%q: an unreadable kubeconfig must fail without quoting it: %v", bad, err)
		}
	}
}

func TestKubernetesPlansDataSource(t *testing.T) {
	fixture := newK8sFixture(t)
	resp := dataSourceRead(t, &kubernetesPlansDataSource{client: computeTestClient(t, fixture.ServeHTTP)}, map[string]attr.Value{"currency": types.StringValue("INR")})
	computeNoErrors(t, resp.Diagnostics)
	var siteCodes []string
	computeNoErrors(t, resp.State.GetAttribute(context.Background(), path.Root("site_codes"), &siteCodes))
	var standard struct {
		SKUCode          types.String `tfsdk:"sku_code"`
		HourlyPriceMinor types.Int64  `tfsdk:"hourly_price_minor"`
		Currency         types.String `tfsdk:"currency"`
	}
	computeNoErrors(t, resp.State.GetAttribute(context.Background(), path.Root("tiers").AtName("standard"), &standard))
	var ha types.Object
	computeNoErrors(t, resp.State.GetAttribute(context.Background(), path.Root("tiers").AtName("ha"), &ha))
	if !reflect.DeepEqual(siteCodes, []string{"HYD"}) || standard.SKUCode.ValueString() != "MK8S-CLUSTER-STANDARD" || standard.HourlyPriceMinor.ValueInt64() != 1500 || standard.Currency.ValueString() != "INR" || !ha.IsNull() {
		t.Fatalf("plans: %v %+v %v", siteCodes, standard, ha)
	}
}

func TestKubernetesClusterDataSource(t *testing.T) {
	fixture := newK8sFixture(t)
	client := computeTestClient(t, fixture.ServeHTTP)
	created, _ := k8sCreate(t, &kubernetesClusterResource{client: client}, k8sTestClusterPlan("web", k8sTestPool(nil, &[2]int64{1, 4})))
	computeNoErrors(t, created.Diagnostics)
	resp := dataSourceRead(t, &kubernetesClusterDataSource{client: client}, map[string]attr.Value{"id": types.StringValue("c-1")})
	computeNoErrors(t, resp.Diagnostics)
	ctx := context.Background()
	var name, state, endpoint types.String
	var port types.Int64
	var pools []struct {
		ID          types.String `tfsdk:"id"`
		Name        types.String `tfsdk:"name"`
		State       types.String `tfsdk:"state"`
		SKUCode     types.String `tfsdk:"sku_code"`
		CPU         types.Int64  `tfsdk:"cpu"`
		MemoryMiB   types.Int64  `tfsdk:"memory_mib"`
		DiskGiB     types.Int64  `tfsdk:"disk_gib"`
		Replicas    types.Int64  `tfsdk:"replicas"`
		Autoscaling types.Object `tfsdk:"autoscaling"`
		Spread      types.Bool   `tfsdk:"spread_across_hosts"`
		CreatedAt   types.String `tfsdk:"created_at"`
		UpdatedAt   types.String `tfsdk:"updated_at"`
	}
	var kind types.String
	computeNoErrors(t, resp.State.GetAttribute(ctx, path.Root("name"), &name))
	computeNoErrors(t, resp.State.GetAttribute(ctx, path.Root("state"), &state))
	computeNoErrors(t, resp.State.GetAttribute(ctx, path.Root("customer_api_endpoint"), &endpoint))
	computeNoErrors(t, resp.State.GetAttribute(ctx, path.Root("endpoint").AtName("api_port"), &port))
	computeNoErrors(t, resp.State.GetAttribute(ctx, path.Root("node_pools"), &pools))
	computeNoErrors(t, resp.State.GetAttribute(ctx, path.Root("last_operation").AtName("kind"), &kind))
	if name.ValueString() != "web" || state.ValueString() != "running" || endpoint.ValueString() != k8sTestHost || port.ValueInt64() != 6443 ||
		len(pools) != 1 || !pools[0].Replicas.IsNull() || pools[0].Autoscaling.Attributes()["max_replicas"].(types.Int64).ValueInt64() != 4 || kind.ValueString() != "create_cluster" {
		t.Fatalf("cluster data source: %s %s %s %v %+v %s", name, state, endpoint, port, pools, kind)
	}
	missing := dataSourceRead(t, &kubernetesClusterDataSource{client: client}, map[string]attr.Value{"id": types.StringValue("nope")})
	if !missing.Diagnostics.HasError() || !strings.Contains(missing.Diagnostics.Errors()[0].Detail(), "HTTP 404") {
		t.Fatalf("a missing cluster must be an error: %v", missing.Diagnostics)
	}
}

func TestKubernetesTimeoutsValidation(t *testing.T) {
	for value, ok := range map[string]bool{"45m": true, "1h30m": true, "0s": false, "-1m": false, "soon": false} {
		var resp validator.StringResponse
		goDuration{}.ValidateString(context.Background(), validator.StringRequest{ConfigValue: types.StringValue(value)}, &resp)
		if resp.Diagnostics.HasError() == ok {
			t.Errorf("%q: valid = %v, want %v", value, !ok, ok)
		}
	}
	if kubernetesTimeout(types.ObjectNull(kubernetesTimeoutsType.AttrTypes), "create") != kubernetesDefaultTimeout {
		t.Fatal("the default wait is 30m")
	}
}
