package provider

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Runs the Managed Kubernetes resources and data sources through the Terraform
// CLI against a loopback fixture. Never uses a real IBEE endpoint.
func TestTerraformKubernetes(t *testing.T) {
	if os.Getenv("IBEE_TF_TEST") != "1" {
		t.Skip("set IBEE_TF_TEST=1 to run Terraform CLI checks against local mocks")
	}
	terraform, err := exec.LookPath("terraform")
	if err != nil {
		t.Fatal("Terraform is required")
	}
	dir := t.TempDir()
	bin, work := filepath.Join(dir, "bin"), filepath.Join(dir, "work")
	for _, p := range []string{bin, work} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cli := filepath.Join(dir, "dev.tfrc")
	writeTestFile(t, cli, fmt.Sprintf("provider_installation {\n dev_overrides { \"ibee/ibee\" = %q }\n}\n", bin))
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "IBEE_") || strings.HasPrefix(key, "TF_") || strings.HasSuffix(strings.ToUpper(key), "_PROXY") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "TF_CLI_CONFIG_FILE="+cli, "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1", "HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1,localhost")
	run := func(want int, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, terraform, args...)
		cmd.Dir, cmd.Env = work, env
		out, err := cmd.CombinedOutput()
		code := 0
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatalf("terraform %v: %v", args, err)
		}
		if code != want {
			t.Fatalf("terraform %v exited %d, want %d:\n%s", args, code, want, out)
		}
		if strings.Contains(string(out), "fixture-admin-key-never-shown") {
			t.Fatalf("terraform %v printed the kubeconfig's client key:\n%s", args, out)
		}
		return string(out)
	}
	root, _ := filepath.Abs("../..")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(bin, "terraform-provider-ibee"), ".")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	fixture := newK8sFixture(t)
	server := httptest.NewServer(fixture)
	defer server.Close()
	extraCluster := "" // contract 0.20.0 settings in the cluster block
	config := func(replicas, extraMax int, extra, deleteNetwork bool) {
		count := 0
		if extra {
			count = 1
		}
		writeTestFile(t, filepath.Join(work, "main.tf"), fmt.Sprintf(`terraform {
  required_providers {
    ibee = { source = "ibee/ibee" }
  }
}
provider "ibee" {
  endpoint          = %q
  token             = "fixture-only-token"
  workspace_id      = "workspace"
  operation_timeout = "30s"
}
data "ibee_kubernetes_plans" "this" {
  currency = "INR"
}
resource "ibee_kubernetes_cluster" "web" {
  name               = "web"
  kubernetes_version = "v1.37.1"
  network_mode       = "create"
  node_pool = {
    name     = "workers"
    sku_code = "PERFORMA-2-4-80"
    replicas = %d
  }
  delete_vpc         = %t
  delete_nat_gateway = %t
%s  timeouts = {
    create = "5m"
  }
}
resource "ibee_kubernetes_node_pool" "batch" {
  count       = %d
  cluster_id  = ibee_kubernetes_cluster.web.id
  name        = "batch"
  sku_code    = "PERFORMA-4-8-160"
  autoscaling = { min_replicas = 1, max_replicas = %d }
}
data "ibee_kubernetes_kubeconfig" "web" {
  cluster_id = ibee_kubernetes_cluster.web.id
}
data "ibee_kubernetes_cluster" "web" {
  id         = ibee_kubernetes_cluster.web.id
  depends_on = [ibee_kubernetes_node_pool.batch]
}
output "host" {
  value = data.ibee_kubernetes_kubeconfig.web.host
}
output "client_key" {
  value     = data.ibee_kubernetes_kubeconfig.web.client_key
  sensitive = true
}
output "pool_count" {
  value = length(data.ibee_kubernetes_cluster.web.node_pools)
}
output "standard_sku" {
  value = data.ibee_kubernetes_plans.this.tiers.standard.sku_code
}
`, server.URL, replicas, deleteNetwork, deleteNetwork, extraCluster, count, extraMax))
	}
	plan := []string{"plan", "-detailed-exitcode", "-input=false", "-no-color"}
	apply := []string{"apply", "-auto-approve", "-input=false", "-no-color"}

	// Create: the cluster, then the extra pool; the kubeconfig is pending once.
	config(2, 3, true, false)
	run(0, "validate", "-no-color")
	fixture.mu.Lock()
	fixture.kubeconfigPending = 1
	fixture.mu.Unlock()
	run(0, apply...)
	run(0, plan...)
	if got := strings.TrimSpace(run(0, "output", "-raw", "host")); got != k8sTestHost {
		t.Fatalf("host output = %q", got)
	}
	if got := strings.TrimSpace(run(0, "output", "-raw", "pool_count")); got != "2" {
		t.Fatalf("pool_count = %q", got)
	}
	if got := strings.TrimSpace(run(0, "output", "-raw", "standard_sku")); got != "MK8S-CLUSTER-STANDARD" {
		t.Fatalf("standard_sku = %q", got)
	}
	state, err := os.ReadFile(filepath.Join(work, "terraform.tfstate"))
	if err != nil || !strings.Contains(string(state), "fixture-admin-key-never-shown") {
		t.Fatal("the kubeconfig data source keeps the credential in state")
	}
	if fixture.count("POST /kubernetes/clusters") != 1 || fixture.count("POST /kubernetes/clusters/c-1/node-pools") != 1 || fixture.count("POST /kubernetes/clusters/c-1/kubeconfig") < 2 {
		t.Fatalf("apply must create the cluster and the pool once and ask again for a pending kubeconfig: %v", fixture.requests)
	}

	// In-place resizes of both pools, while the cluster is busy once.
	fixture.mu.Lock()
	fixture.busy = 1
	fixture.mu.Unlock()
	config(3, 5, true, false)
	out := run(0, apply...)
	if !strings.Contains(out, "0 added, 2 changed, 0 destroyed") {
		t.Fatalf("a resize must change both pools in place:\n%s", out)
	}
	if body := fixture.lastBody("PATCH /kubernetes/clusters/c-1/node-pools/pool-2"); !reflect.DeepEqual(body, map[string]any{"replicas": float64(3)}) {
		t.Fatalf("cluster pool resize: %v", body)
	}
	if body := fixture.lastBody("PATCH /kubernetes/clusters/c-1/node-pools/pool-4"); !reflect.DeepEqual(body, map[string]any{"autoscaling": map[string]any{"min_replicas": float64(1), "max_replicas": float64(5)}}) {
		t.Fatalf("extra pool resize: %v", body)
	}
	run(0, plan...)

	// Import both. The API does not return timeouts, so the first apply only
	// records them and sends nothing; then the plan converges.
	for _, item := range []struct{ address, id string }{{"ibee_kubernetes_cluster.web", "c-1"}, {"ibee_kubernetes_node_pool.batch[0]", "c-1/pool-4"}} {
		run(0, "state", "rm", item.address)
		run(0, "import", "-input=false", "-no-color", item.address, item.id)
	}
	recordOnly := func(want string) {
		t.Helper()
		fixture.mu.Lock()
		before := len(fixture.requests)
		fixture.mu.Unlock()
		out := run(0, apply...)
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q:\n%s", want, out)
		}
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		for _, request := range fixture.requests[before:] {
			if !strings.HasPrefix(request, "GET ") && request != "POST /kubernetes/clusters/c-1/kubeconfig" {
				t.Errorf("a record-only apply sent %s", request)
			}
		}
	}
	recordOnly("0 added, 1 changed, 0 destroyed")
	run(0, plan...)

	// Remove the extra pool.
	config(3, 5, false, false)
	out = run(0, apply...)
	if !strings.Contains(out, "0 added, 0 changed, 1 destroyed") || fixture.count("DELETE /kubernetes/clusters/c-1/node-pools/pool-4") != 1 {
		t.Fatalf("removing the pool must delete it:\n%s", out)
	}
	run(0, plan...)

	// Choosing the VPC and NAT gateway for destroy is only recorded.
	config(3, 5, false, true)
	recordOnly("0 added, 1 changed, 0 destroyed")
	run(0, plan...)

	// Contract 0.20.0, in place: standard to ha, Optimize on and a registry, with
	// who may generate kubeconfigs and the kubeconfig list.
	extraCluster = "  tier         = \"ha\"\n  optimize     = true\n  registry_ids = [\"reg-1\"]\n"
	config(3, 5, false, true)
	writeTestFile(t, filepath.Join(work, "access.tf"), `resource "ibee_kubernetes_cluster_access" "web" {
  cluster_id = ibee_kubernetes_cluster.web.id
  mode       = "members"
  members    = [{ user_id = "user-a", role = "read" }]
}
data "ibee_kubernetes_kubeconfigs" "web" {
  cluster_id = ibee_kubernetes_cluster.web.id
  depends_on = [ibee_kubernetes_cluster_access.web]
}
output "kubeconfig_count" {
  value = length(data.ibee_kubernetes_kubeconfigs.web.kubeconfigs)
}
output "upgraded" {
  value = ibee_kubernetes_cluster.web.upgraded_from_standard
}
`)
	out = run(0, apply...)
	if !strings.Contains(out, "1 added, 1 changed, 0 destroyed") {
		t.Fatalf("the tier, Optimize and registry change in place and the access setting is added:\n%s", out)
	}
	for _, request := range []string{"POST /kubernetes/clusters/c-1/tier", "POST /kubernetes/clusters/c-1/optimize", "POST /kubernetes/clusters/c-1/registries", "PUT /kubernetes/clusters/c-1/access"} {
		if fixture.count(request) != 1 {
			t.Fatalf("%s must be sent once: %v", request, fixture.requests)
		}
	}
	if got := strings.TrimSpace(run(0, "output", "-raw", "upgraded")); got != "true" {
		t.Fatalf("upgraded_from_standard = %q", got)
	}
	if got := strings.TrimSpace(run(0, "output", "-raw", "kubeconfig_count")); got != "2" {
		t.Fatalf("kubeconfig_count = %q", got)
	}
	run(0, plan...)

	// ha back to standard is refused at plan instead of replacing the cluster.
	extraCluster = "  tier         = \"standard\"\n  optimize     = true\n  registry_ids = [\"reg-1\"]\n"
	config(3, 5, false, true)
	if out := strings.Join(strings.Fields(run(1, plan...)), " "); !strings.Contains(out, "An HA cluster can't go back to standard") {
		t.Fatalf("plan must refuse ha to standard:\n%s", out)
	}
	extraCluster = "  tier         = \"ha\"\n  optimize     = true\n  registry_ids = [\"reg-1\"]\n"
	config(3, 5, false, true)
	run(0, plan...)

	// Removing the access setting sets the cluster back to owner-only.
	if err := os.Remove(filepath.Join(work, "access.tf")); err != nil {
		t.Fatal(err)
	}
	out = run(0, apply...)
	if !strings.Contains(out, "0 added, 0 changed, 1 destroyed") || !reflect.DeepEqual(fixture.lastBody("PUT /kubernetes/clusters/c-1/access"), map[string]any{"mode": "owner"}) {
		t.Fatalf("destroying the access setting must reset it to owner-only:\n%s", out)
	}
	run(0, plan...)

	// A Billing refusal shows the API's reason, and nothing is created.
	fixture.mu.Lock()
	fixture.deniedName = "denied"
	fixture.mu.Unlock()
	writeTestFile(t, filepath.Join(work, "denied.tf"), `resource "ibee_kubernetes_cluster" "denied" {
  name               = "denied"
  kubernetes_version = "v1.37.1"
  network_mode       = "create"
  node_pool          = { name = "workers", sku_code = "PERFORMA-2-4-80", replicas = 1 }
}
`)
	out = strings.Join(strings.Fields(run(1, apply...)), " ") // Terraform wraps long diagnostics
	for _, want := range []string{"HTTP 402 billing_denied", "insufficient_balance", "Add funds to your wallet"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the refusal must show %q:\n%s", want, out)
		}
	}
	if err := os.Remove(filepath.Join(work, "denied.tf")); err != nil {
		t.Fatal(err)
	}

	run(0, "destroy", "-auto-approve", "-input=false", "-no-color")
	if body := fixture.lastBody("DELETE /kubernetes/clusters/c-1"); !reflect.DeepEqual(body, map[string]any{"delete": map[string]any{"vpc": true, "nat_gateway": true}}) {
		t.Fatalf("destroy must send the recorded delete options: %v", body)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.clusters["c-1"]["state"] != "deleted" || len(fixture.clusters) != 1 {
		t.Fatalf("unexpected final fixture state: %v", fixture.clusters)
	}
}
