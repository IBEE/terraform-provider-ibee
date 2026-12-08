package provider

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
)

// k8sFixture is a loopback stand-in for the Managed Kubernetes API of contract
// 0.16.0. It refuses request fields the contract does not define, answers every
// change with 202 {operation, cluster}, and finishes an operation after
// pollsToFinish reads of it.
type k8sFixture struct {
	t  *testing.T
	mu sync.Mutex

	clusters map[string]map[string]any
	ops      map[string]*k8sOperation
	seq      int

	pollsToFinish     int      // operation reads before it ends
	failKind          string   // an operation of this kind fails
	busy              int      // changes to refuse with 409 operation_in_progress
	kubeconfigPending int      // kubeconfig requests to answer 409 kubeconfig_pending
	deniedName        string   // a cluster create with this name is refused with 402
	made              []string // load balancer and volume IDs every cluster's delete preview lists
	madeLBs           int      // how many of made, from the start, are load balancers
	legacy            bool     // answer as an API before contract 0.20.0
	revokeOnChange    int      // kubeconfigs an access change reports revoked
	accessForbidden   bool     // an access change is refused with 403 access_forbidden

	registries map[string][]map[string]any // cluster ID -> attached registry rows
	access     map[string]map[string]any   // cluster ID -> access setting

	requests []string
	bodies   map[string][]map[string]any
	keys     map[string][]string
}

type k8sOperation struct {
	object map[string]any
	polls  int
	effect func()
}

const (
	k8sTestCA   = "-----BEGIN CERTIFICATE-----\nfixture-cluster-ca\n-----END CERTIFICATE-----\n"
	k8sTestCert = "-----BEGIN CERTIFICATE-----\nfixture-admin-certificate\n-----END CERTIFICATE-----\n"
	k8sTestKey  = "-----BEGIN EC PRIVATE KEY-----\nfixture-admin-key-never-shown\n-----END EC PRIVATE KEY-----\n"
	k8sTestHost = "https://k8s.fixture.test:6443"
)

func newK8sFixture(t *testing.T) *k8sFixture {
	return &k8sFixture{t: t, clusters: map[string]map[string]any{}, ops: map[string]*k8sOperation{}, bodies: map[string][]map[string]any{}, keys: map[string][]string{},
		registries: map[string][]map[string]any{}, access: map[string]map[string]any{}}
}

func k8sTestKubeconfig() string {
	b := func(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: other
  cluster:
    server: https://other.fixture.test:6443
- name: web
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: web-admin@web
  context:
    cluster: web
    user: web-admin
current-context: web-admin@web
preferences: {}
users:
- name: web-admin
  user:
    client-certificate-data: %s
    client-key-data: %s
`, k8sTestHost, b(k8sTestCA), b(k8sTestCert), b(k8sTestKey))
}

func (f *k8sFixture) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, request := range f.requests {
		if request == key {
			n++
		}
	}
	return n
}

func (f *k8sFixture) lastBody(key string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	bodies := f.bodies[key]
	if len(bodies) == 0 {
		return nil
	}
	return bodies[len(bodies)-1]
}

func (f *k8sFixture) pool(clusterID, poolID string) map[string]any {
	cluster := f.clusters[clusterID]
	if cluster == nil {
		return nil
	}
	for _, raw := range cluster["node_pools"].([]any) {
		if pool := raw.(map[string]any); pool["id"] == poolID {
			return pool
		}
	}
	return nil
}

func k8sAllowed(body map[string]any, keys ...string) error {
	allowed := map[string]bool{}
	for _, key := range keys {
		allowed[key] = true
	}
	var extra []string
	for key := range body {
		if !allowed[key] {
			extra = append(extra, key)
		}
	}
	sort.Strings(extra)
	if len(extra) > 0 {
		return fmt.Errorf("unexpected fields %v", extra)
	}
	return nil
}

func (f *k8sFixture) newPool(body map[string]any, tier string) (map[string]any, error) {
	if err := k8sAllowed(body, "name", "sku_code", "replicas", "autoscaling"); err != nil {
		return nil, err
	}
	if body["name"] == nil || body["sku_code"] == nil {
		return nil, fmt.Errorf("name and sku_code are required")
	}
	if (body["replicas"] == nil) == (body["autoscaling"] == nil) {
		return nil, fmt.Errorf("set exactly one of replicas or autoscaling")
	}
	f.seq++
	return map[string]any{
		"id": fmt.Sprintf("pool-%d", f.seq), "name": body["name"], "state": "provisioning", "worker_profile_id": "wp-1",
		"sku_code": body["sku_code"], "cpu": 2, "memory_mib": 4096, "disk_gib": 80,
		"replicas": body["replicas"], "autoscaling": body["autoscaling"], "spread_across_hosts": tier == "ha",
		"created_at": fmt.Sprintf("2026-12-03T10:%02d:00Z", f.seq), "updated_at": "2026-12-03T10:00:00Z",
	}, nil
}

// operation starts an operation whose effect applies when it succeeds.
func (f *k8sFixture) operation(kind, clusterID string, poolID any, effect func()) map[string]any {
	f.seq++
	op := map[string]any{"id": fmt.Sprintf("op-%d", f.seq), "kind": kind, "state": "pending", "cluster_id": clusterID, "node_pool_id": poolID, "phase": nil, "progress_message": nil, "retrying_since": nil, "waiting_reason": nil, "waiting_since": nil, "error_code": nil, "error_message": nil, "created_at": "2026-12-03T10:00:00Z", "updated_at": "2026-12-03T10:00:00Z", "completed_at": nil}
	f.ops[op["id"].(string)] = &k8sOperation{object: op, effect: effect}
	if cluster := f.clusters[clusterID]; cluster != nil {
		cluster["last_operation"] = op
	}
	return op
}

func (f *k8sFixture) accepted(w http.ResponseWriter, op map[string]any, clusterID string, extra map[string]any) {
	answer := map[string]any{"operation": op, "cluster": f.clusters[clusterID]}
	for key, value := range extra {
		answer[key] = value
	}
	w.WriteHeader(http.StatusAccepted)
	computeJSON(w, answer)
}

func k8sError(w http.ResponseWriter, status int, body map[string]any) {
	w.WriteHeader(status)
	computeJSON(w, body)
}

func (f *k8sFixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.Method + " " + req.URL.Path
	f.requests = append(f.requests, key)
	if req.URL.Query().Get("workspace_id") == "" || !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
		k8sError(w, http.StatusForbidden, map[string]any{"error": "fixture_scope_mismatch"})
		return
	}
	var body map[string]any
	raw, _ := io.ReadAll(req.Body)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			k8sError(w, http.StatusBadRequest, map[string]any{"error": "bad_json"})
			return
		}
	}
	f.bodies[key] = append(f.bodies[key], body)
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	// Every change but a kubeconfig and the access setting (a PUT) takes a key.
	change := req.Method != http.MethodGet && !strings.HasSuffix(req.URL.Path, "/kubeconfig") && !strings.HasSuffix(req.URL.Path, "/access")
	if change {
		idempotency := req.Header.Get("Idempotency-Key")
		if idempotency == "" {
			k8sError(w, http.StatusBadRequest, map[string]any{"error": "idempotency_key_required"})
			return
		}
		f.keys[key] = append(f.keys[key], idempotency)
		if f.busy > 0 {
			f.busy--
			k8sError(w, http.StatusConflict, map[string]any{"error": "operation_in_progress", "message": "Another change is running on this cluster.", "request_id": "req-busy"})
			return
		}
	}
	invalid := func(err error) {
		k8sError(w, http.StatusUnprocessableEntity, map[string]any{"error": "validation_error", "message": err.Error()})
	}
	notFound := func() {
		k8sError(w, http.StatusNotFound, map[string]any{"error": "not_found", "message": "Not found."})
	}
	switch {
	case key == "GET /kubernetes/plans":
		computeJSON(w, map[string]any{"siteCodes": []string{"HYD"}, "tiers": map[string]any{
			"standard": map[string]any{"skuCode": "MK8S-CLUSTER-STANDARD", "hourlyPriceMinor": 1500, "currency": req.URL.Query().Get("currency")},
			"ha":       nil,
		}})
	case key == "POST /kubernetes/clusters":
		f.createCluster(w, body, invalid)
	case len(parts) == 3 && parts[1] == "clusters":
		cluster := f.clusters[parts[2]]
		if cluster == nil || cluster["state"] == "deleted" {
			notFound()
			return
		}
		switch req.Method {
		case http.MethodGet:
			computeJSON(w, cluster)
		case http.MethodDelete:
			if body != nil {
				if err := k8sAllowed(body, "delete"); err != nil {
					invalid(err)
					return
				}
				choice, _ := body["delete"].(map[string]any)
				if err := k8sAllowed(choice, "all", "vpc", "nat_gateway", "load_balancers", "volumes"); err != nil {
					invalid(err)
					return
				}
				if choice["all"] == true && len(choice) > 1 {
					invalid(fmt.Errorf("all is sent alone"))
					return
				}
				if choice["vpc"] == true && choice["nat_gateway"] != true {
					k8sError(w, http.StatusUnprocessableEntity, map[string]any{"error": "vpc_needs_nat_gateway", "message": "Deleting the VPC needs its NAT gateway deleted too."})
					return
				}
				// f.made is what the cluster's delete preview lists: its first
				// f.madeLBs entries are load balancers, the rest volumes.
				lbs, volumes := f.made[:f.madeLBs], f.made[f.madeLBs:]
				named := func(key string) map[any]bool {
					list, _ := choice[key].([]any)
					out := map[any]bool{}
					for _, item := range list {
						out[item] = true
					}
					return out
				}
				for key, listed := range map[string][]string{"load_balancers": lbs, "volumes": volumes} {
					for item := range named(key) {
						if !slices.Contains(listed, fmt.Sprint(item)) {
							k8sError(w, http.StatusUnprocessableEntity, map[string]any{"error": "not_cluster_resource", "message": "The delete preview doesn't list it."})
							return
						}
					}
				}
				if choice["vpc"] == true {
					for _, lb := range lbs {
						if !named("load_balancers")[lb] {
							k8sError(w, http.StatusUnprocessableEntity, map[string]any{"error": "vpc_has_load_balancers", "message": "Deleting the VPC needs every load balancer the cluster created deleted too."})
							return
						}
					}
				}
			}
			cluster["state"] = "deleting"
			op := f.operation("delete_cluster", parts[2], nil, func() { cluster["state"] = "deleted" })
			f.accepted(w, op, parts[2], map[string]any{"deletion": map[string]any{"resource_id": parts[2], "state": "deleting", "operation_id": op["id"], "check": "GET /v1/kubernetes/clusters/" + parts[2]}})
		default:
			k8sError(w, http.StatusMethodNotAllowed, nil)
		}
	case len(parts) == 4 && parts[3] == "kubeconfig" && req.Method == http.MethodPost:
		cluster := f.clusters[parts[2]]
		if cluster == nil || cluster["state"] == "deleted" {
			notFound()
			return
		}
		if cluster["state"] != "running" {
			k8sError(w, http.StatusConflict, map[string]any{"error": "cluster_not_running", "message": "The cluster is not running."})
			return
		}
		if f.kubeconfigPending > 0 {
			f.kubeconfigPending--
			k8sError(w, http.StatusConflict, map[string]any{"error": "kubeconfig_pending", "message": "The kubeconfig is being prepared. Retry shortly."})
			return
		}
		computeJSON(w, map[string]any{"filename": cluster["name"].(string) + ".kubeconfig", "kubeconfig": k8sTestKubeconfig()})
	case len(parts) == 4 && parts[3] == "node-pools" && req.Method == http.MethodPost:
		cluster := f.clusters[parts[2]]
		if cluster == nil || cluster["state"] == "deleted" {
			notFound()
			return
		}
		if cluster["state"] != "running" {
			k8sError(w, http.StatusConflict, map[string]any{"error": "cluster_not_running"})
			return
		}
		pool, err := f.newPool(body, cluster["tier"].(string))
		if err != nil {
			invalid(err)
			return
		}
		cluster["node_pools"] = append(cluster["node_pools"].([]any), pool)
		op := f.operation("create_node_pool", parts[2], pool["id"], func() { pool["state"] = "ready" })
		f.accepted(w, op, parts[2], nil)
	case len(parts) == 5 && parts[3] == "node-pools":
		pool := f.pool(parts[2], parts[4])
		if pool == nil || f.clusters[parts[2]]["state"] == "deleted" {
			notFound()
			return
		}
		switch req.Method {
		case http.MethodPatch:
			if err := k8sAllowed(body, "replicas", "autoscaling"); err != nil {
				invalid(err)
				return
			}
			if (body["replicas"] == nil) == (body["autoscaling"] == nil) {
				invalid(fmt.Errorf("set exactly one of replicas or autoscaling"))
				return
			}
			if body["replicas"] != nil && pool["replicas"] == body["replicas"] {
				k8sError(w, http.StatusConflict, map[string]any{"error": "replicas_unchanged", "message": "The pool already has this many workers."})
				return
			}
			if body["autoscaling"] != nil && fmt.Sprint(pool["autoscaling"]) == fmt.Sprint(body["autoscaling"]) {
				k8sError(w, http.StatusConflict, map[string]any{"error": "autoscaling_unchanged"})
				return
			}
			pool["replicas"], pool["autoscaling"], pool["state"] = body["replicas"], body["autoscaling"], "provisioning"
			op := f.operation("scale_node_pool", parts[2], parts[4], func() { pool["state"] = "ready" })
			f.accepted(w, op, parts[2], nil)
		case http.MethodDelete:
			cluster := f.clusters[parts[2]]
			pool["state"] = "deleting"
			op := f.operation("delete_node_pool", parts[2], parts[4], func() {
				kept := []any{}
				for _, raw := range cluster["node_pools"].([]any) {
					if raw.(map[string]any)["id"] != parts[4] {
						kept = append(kept, raw)
					}
				}
				cluster["node_pools"] = kept
			})
			f.accepted(w, op, parts[2], map[string]any{"deletion": map[string]any{"resource_id": parts[4], "state": "deleting", "operation_id": op["id"]}})
		default:
			k8sError(w, http.StatusMethodNotAllowed, nil)
		}
	case len(parts) >= 4 && parts[1] == "clusters" && (parts[3] == "tier" || parts[3] == "optimize" || parts[3] == "registries" || parts[3] == "access" || parts[3] == "kubeconfigs"):
		f.contract020(w, req.Method, parts, body, invalid, notFound)
	case len(parts) == 3 && parts[1] == "operations" && req.Method == http.MethodGet:
		op := f.ops[parts[2]]
		if op == nil {
			notFound()
			return
		}
		op.polls++
		if state := op.object["state"]; state == "pending" || state == "running" {
			if op.polls > f.pollsToFinish {
				if op.object["kind"] == f.failKind {
					op.object["state"], op.object["phase"] = "failed", "workers"
					op.object["error_code"], op.object["error_message"] = "worker_capacity_exhausted", "No worker capacity at HYD."
				} else {
					op.object["state"] = "succeeded"
					op.effect()
				}
			} else {
				op.object["state"], op.object["phase"], op.object["waiting_reason"] = "running", "workers", "worker_capacity"
			}
		}
		computeJSON(w, op.object)
	default:
		f.t.Errorf("unexpected request %s", key)
		k8sError(w, http.StatusNotFound, nil)
	}
}

func (f *k8sFixture) createCluster(w http.ResponseWriter, body map[string]any, invalid func(error)) {
	allowed := []string{"name", "site_id", "kubernetes_version", "tier", "network", "connectivity", "node_pools"}
	if !f.legacy {
		allowed = append(allowed, "registry_ids", "optimize")
	}
	if err := k8sAllowed(body, allowed...); err != nil {
		invalid(err)
		return
	}
	for _, required := range []string{"name", "kubernetes_version", "network", "connectivity", "node_pools"} {
		if body[required] == nil {
			invalid(fmt.Errorf("%s is required", required))
			return
		}
	}
	if body["name"] == f.deniedName {
		k8sError(w, http.StatusPaymentRequired, map[string]any{"error": "billing_denied", "billing_reason": "insufficient_balance", "message": "Add funds to your wallet to create this cluster.", "request_id": "req-billing"})
		return
	}
	network, _ := body["network"].(map[string]any)
	switch network["mode"] {
	case "create":
		if err := k8sAllowed(network, "mode"); err != nil {
			invalid(err)
			return
		}
	case "existing":
		if err := k8sAllowed(network, "mode", "vpc_id", "subnet_id"); err != nil || network["vpc_id"] == nil || network["subnet_id"] == nil {
			invalid(fmt.Errorf("existing needs vpc_id and subnet_id"))
			return
		}
	default:
		invalid(fmt.Errorf("network.mode must be create or existing"))
		return
	}
	tier, _ := body["tier"].(string)
	if tier == "" {
		tier = "standard"
	}
	if body["optimize"] == true && tier != "ha" {
		k8sError(w, http.StatusUnprocessableEntity, map[string]any{"error": "optimize_requires_ha", "message": "Optimize needs an HA cluster."})
		return
	}
	site, _ := body["site_id"].(string)
	if site == "" {
		site = "site-hyd"
	}
	f.seq++
	id := fmt.Sprintf("c-%d", f.seq)
	pools := []any{}
	for _, raw := range body["node_pools"].([]any) {
		poolBody, _ := raw.(map[string]any)
		pool, err := f.newPool(poolBody, tier)
		if err != nil {
			invalid(err)
			return
		}
		pools = append(pools, pool)
	}
	vpc, subnet, nat := network["vpc_id"], network["subnet_id"], any(nil)
	if network["mode"] == "create" {
		vpc, subnet, nat = "vpc-"+id, "subnet-"+id, "nat-"+id
	}
	cluster := map[string]any{
		"id": id, "name": body["name"], "state": "provisioning", "site_id": site, "kubernetes_version": body["kubernetes_version"],
		"tier": tier, "tier_sku_code": "MK8S-CLUSTER-" + strings.ToUpper(tier), "network_mode": network["mode"], "connectivity": body["connectivity"],
		"vpc_id": vpc, "subnet_id": subnet, "nat_gateway_id": nat, "firewall_group_id": "fw-" + id,
		"endpoint": map[string]any{"address": "10.20.0.5", "api_port": 6443}, "customer_api_endpoint": nil,
		"node_pools": pools, "last_operation": nil, "created_at": "2026-12-03T10:00:00Z", "updated_at": "2026-12-03T10:00:00Z",
	}
	if !f.legacy {
		cluster["upgraded_from_standard"] = false
		cluster["optimize"] = map[string]any{"enabled": body["optimize"] == true, "changed_at": nil}
		f.access[id] = map[string]any{"mode": "owner", "members": []any{}, "owner_user_id": "user-owner", "caller": map[string]any{"can_manage": true, "max_role": "admin", "user_id": "user-owner"}, "revoked": 0}
	}
	rows := []map[string]any{}
	ids, _ := body["registry_ids"].([]any)
	for _, raw := range ids {
		rows = append(rows, map[string]any{"id": fmt.Sprintf("attach-%v", raw), "registry_id": raw, "registry_name": fmt.Sprintf("name-%v", raw), "state": "attaching", "created_at": "2026-12-03T10:00:00Z", "updated_at": "2026-12-03T10:00:00Z"})
	}
	f.registries[id] = rows
	f.clusters[id] = cluster
	op := f.operation("create_cluster", id, nil, func() {
		cluster["state"], cluster["customer_api_endpoint"] = "running", k8sTestHost
		for _, raw := range cluster["node_pools"].([]any) {
			raw.(map[string]any)["state"] = "ready"
		}
		for _, row := range rows {
			row["state"] = "attached"
		}
	})
	f.accepted(w, op, id, nil)
}

// contract020 answers the cluster routes contract 0.20.0 adds: the tier upgrade,
// Optimize, the registries, the access setting and the kubeconfig list. An API
// before it (legacy) has none of them.
func (f *k8sFixture) contract020(w http.ResponseWriter, method string, parts []string, body map[string]any, invalid func(error), notFound func()) {
	cluster := f.clusters[parts[2]]
	if f.legacy || cluster == nil || cluster["state"] == "deleted" {
		notFound()
		return
	}
	id := parts[2]
	running := func() bool {
		if cluster["state"] != "running" {
			k8sError(w, http.StatusConflict, map[string]any{"error": "cluster_not_running", "message": "The cluster is not running."})
			return false
		}
		return true
	}
	switch {
	case parts[3] == "tier" && len(parts) == 4 && method == http.MethodPost:
		if err := k8sAllowed(body, "tier"); err != nil || body["tier"] == nil {
			invalid(fmt.Errorf("tier is required"))
			return
		}
		if body["tier"] == "standard" {
			k8sError(w, http.StatusUnprocessableEntity, map[string]any{"error": "tier_downgrade_unsupported", "message": "A cluster can't move back to standard."})
			return
		}
		if cluster["tier"] == "ha" {
			k8sError(w, http.StatusConflict, map[string]any{"error": "cluster_already_ha", "message": "The cluster is already HA."})
			return
		}
		if !running() {
			return
		}
		op := f.operation("upgrade_tier", id, nil, func() {
			cluster["tier"], cluster["tier_sku_code"], cluster["upgraded_from_standard"] = "ha", "MK8S-CLUSTER-HA", true
		})
		f.accepted(w, op, id, nil)
	case parts[3] == "optimize" && len(parts) == 4 && (method == http.MethodPost || method == http.MethodDelete):
		if body != nil {
			invalid(fmt.Errorf("optimize takes no body"))
			return
		}
		optimize := cluster["optimize"].(map[string]any)
		enable := method == http.MethodPost
		switch {
		case enable && cluster["tier"] != "ha":
			k8sError(w, http.StatusConflict, map[string]any{"error": "optimize_requires_ha", "message": "Optimize needs an HA cluster."})
			return
		case enable && optimize["enabled"] == true:
			k8sError(w, http.StatusConflict, map[string]any{"error": "optimize_already_enabled"})
			return
		case !enable && optimize["enabled"] != true:
			k8sError(w, http.StatusConflict, map[string]any{"error": "optimize_already_disabled"})
			return
		}
		if !running() {
			return
		}
		kind := map[bool]string{true: "enable_optimize", false: "disable_optimize"}[enable]
		op := f.operation(kind, id, nil, func() { optimize["enabled"], optimize["changed_at"] = enable, "2026-12-08T10:00:00Z" })
		f.accepted(w, op, id, nil)
	case parts[3] == "registries" && len(parts) == 4 && method == http.MethodGet:
		items := []any{}
		for _, row := range f.registries[id] {
			items = append(items, row)
		}
		computeJSON(w, map[string]any{"items": items})
	case parts[3] == "registries" && len(parts) == 4 && method == http.MethodPost:
		if err := k8sAllowed(body, "registry_ids", "registry_id"); err != nil {
			invalid(err)
			return
		}
		ids, _ := body["registry_ids"].([]any)
		if len(ids) == 0 {
			invalid(fmt.Errorf("registry_ids is required"))
			return
		}
		if !running() {
			return
		}
		var added []map[string]any
		for _, raw := range ids {
			if raw == "reg-missing" {
				k8sError(w, http.StatusNotFound, map[string]any{"error": "registry_not_found", "message": "No such registry in the workspace."})
				return
			}
			for _, row := range f.registries[id] {
				if row["registry_id"] == raw && row["state"] != "detaching" {
					k8sError(w, http.StatusConflict, map[string]any{"error": "registry_name_attached"})
					return
				}
			}
			added = append(added, map[string]any{"id": fmt.Sprintf("attach-%v", raw), "registry_id": raw, "registry_name": fmt.Sprintf("name-%v", raw), "state": "attaching", "created_at": "2026-12-08T10:00:00Z", "updated_at": "2026-12-08T10:00:00Z"})
		}
		f.registries[id] = append(f.registries[id], added...)
		op := f.operation("attach_registry", id, nil, func() {
			for _, row := range added {
				row["state"] = "attached"
			}
		})
		f.accepted(w, op, id, nil)
	case parts[3] == "registries" && len(parts) == 5 && method == http.MethodDelete:
		var found map[string]any
		for _, row := range f.registries[id] {
			if row["registry_id"] == parts[4] {
				found = row
			}
		}
		if found == nil {
			k8sError(w, http.StatusNotFound, map[string]any{"error": "registry_not_attached"})
			return
		}
		if !running() {
			return
		}
		found["state"] = "detaching"
		op := f.operation("detach_registry", id, nil, func() {
			kept := []map[string]any{}
			for _, row := range f.registries[id] {
				if row["registry_id"] != parts[4] {
					kept = append(kept, row)
				}
			}
			f.registries[id] = kept
		})
		f.accepted(w, op, id, map[string]any{"deletion": map[string]any{"resource_id": parts[4], "state": "deleting", "operation_id": op["id"]}})
	case parts[3] == "access" && len(parts) == 4 && method == http.MethodGet:
		answer := map[string]any{}
		for key, value := range f.access[id] {
			answer[key] = value
		}
		answer["revoked"] = 0
		computeJSON(w, answer)
	case parts[3] == "access" && len(parts) == 4 && method == http.MethodPut:
		if err := k8sAllowed(body, "mode", "members", "owner_user_id"); err != nil {
			invalid(err)
			return
		}
		mode, _ := body["mode"].(string)
		if mode != "owner" && mode != "members" && mode != "workspace" {
			invalid(fmt.Errorf("mode must be owner, members or workspace"))
			return
		}
		if f.accessForbidden {
			k8sError(w, http.StatusForbidden, map[string]any{"error": "access_forbidden", "message": "Only the cluster's owner and organization admins may change its access."})
			return
		}
		access := f.access[id]
		access["mode"], access["members"] = mode, []any{}
		if members, _ := body["members"].([]any); mode == "members" && members != nil {
			access["members"] = members
		}
		if owner, ok := body["owner_user_id"].(string); ok {
			access["owner_user_id"] = owner
		}
		answer := map[string]any{}
		for key, value := range access {
			answer[key] = value
		}
		answer["revoked"] = f.revokeOnChange
		computeJSON(w, answer)
	case parts[3] == "kubeconfigs" && len(parts) == 4 && method == http.MethodGet:
		computeJSON(w, map[string]any{"can_manage": true, "items": []any{
			map[string]any{"id": "kc-2", "name": "ci", "user_id": "user-ci", "role": "read", "status": "active", "created_at": "2026-12-08T09:00:00Z", "expires_at": "2027-01-07T09:00:00Z", "revoked_at": nil, "revoke_reason": nil, "removing": false},
			map[string]any{"id": "kc-1", "name": "kubeconfig", "user_id": "user-owner", "role": "admin", "status": "revoked", "created_at": "2026-12-07T09:00:00Z", "expires_at": "2027-01-06T09:00:00Z", "revoked_at": "2026-12-08T08:00:00Z", "revoke_reason": "user", "removing": false},
		}})
	default:
		k8sError(w, http.StatusMethodNotAllowed, nil)
	}
}
