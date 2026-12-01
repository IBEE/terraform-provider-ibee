package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// This exercises real Terraform planning and framework value conversion against
// loopback fixtures only. No credentials or infrastructure are used.
func TestTerraformLifecycleNetworking(t *testing.T) {
	if os.Getenv("IBEE_TF_TEST") != "1" {
		t.Skip("set IBEE_TF_TEST=1 for local Terraform networking lifecycle fixtures")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err = os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(bin, "terraform-provider-ibee"), ".")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cli := filepath.Join(dir, "dev.tfrc")
	writeTestFile(t, cli, fmt.Sprintf("provider_installation {\n dev_overrides { \"ibee/ibee\" = %q }\n direct {}\n}\n", bin))
	fixture := &networkTerraformFixture{objects: map[string]map[string]any{}, allowed: true}
	server := httptest.NewServer(fixture)
	defer server.Close()
	env := []string{}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "IBEE_") || strings.HasPrefix(key, "TF_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "TF_CLI_CONFIG_FILE="+cli, "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1")
	run := func(want int, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "terraform", args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else {
				t.Fatal(err)
			}
		}
		if code != want {
			t.Fatalf("terraform %v exited %d want %d\n%s", args, code, want, out)
		}
		return string(out)
	}
	config := fmt.Sprintf(`terraform {
 required_version = ">= 1.11"
 required_providers { ibee = { source = "ibee/ibee" } }
}
provider "ibee" {
 endpoint = %q
 token = "fixture-only"
 workspace_id = "workspace"
 operation_timeout = "3s"
}
resource "ibee_vpc" "test" {
 name = "fixture"
 site_id = "site"
 cidr = "10.144.0.0/22"
 create_default_subnet = false
}
resource "ibee_vpc_subnet" "test" {
 vpc_id = ibee_vpc.test.id
 name = "app"
 prefix_length = 24
 dns = ["1.1.1.1", "8.8.8.8"]
}
resource "ibee_nat_gateway" "test" {
 vpc_id = ibee_vpc.test.id
 subnet_id = ibee_vpc_subnet.test.id
}
resource "ibee_vpc_node_attachment" "test" {
 vpc_id = ibee_vpc.test.id
 subnet_id = ibee_vpc_subnet.test.id
 vm_id = "vm-private"
 connectivity = "nat"
 depends_on = [ibee_nat_gateway.test]
}
resource "ibee_nat_port_forwarding_rule" "test" {
 vpc_id = ibee_vpc.test.id
 nat_gateway_id = ibee_nat_gateway.test.id
 name = "https"
 external_port = 443
 internal_ip = ibee_vpc_node_attachment.test.private_ip
 internal_port = 443
}
resource "ibee_firewall_group" "test" { name = "app" }
resource "ibee_firewall_rule" "test" {
 firewall_group_id = ibee_firewall_group.test.id
 port_start = 443
 enabled = false
}
resource "ibee_firewall_attachment" "test" {
 firewall_group_id = ibee_firewall_group.test.id
 vm_id = "vm-private"
 depends_on = [ibee_firewall_rule.test]
}
resource "ibee_reserved_ip" "test" {
 site_id = "site"
 label = "public"
 reverse_dns = "app.example.com"
}
resource "ibee_reserved_ip_attachment" "test" {
 reserved_ip_id = ibee_reserved_ip.test.id
 vm_id = "vm-public"
}
data "ibee_load_balancer_regions" "test" {}
resource "ibee_load_balancer" "test" {
 name = "web"
 region_id = [for r in data.ibee_load_balancer_regions.test.regions : r.id if !r.capabilities.private_targets][0]
 traffic_type = "network"
 listeners = [{ name = "tcp-443", protocol = "TCP", port = 443, target_group = "app" }]
 target_groups = [{
  name = "app"
  protocol = "TCP"
  proxy_protocol = "v2"
  targets = [{ kind = "vm", resource_id = "vm-public", port = 8443 }]
  health_check = { protocol = "HTTP", path = "/healthz", hostname = "app.example.com" }
 }]
 firewall = {
  mode = "restricted"
  rules = [{ address_family = "IPv4", protocol = "TCP", source = "203.0.113.0/24", port = 443 }]
 }
}
output "load_balancer_address" { value = ibee_load_balancer.test.address }
`, server.URL)
	writeTestFile(t, filepath.Join(dir, "main.tf"), config)
	run(0, "validate", "-no-color")
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	if out := run(0, "output", "-raw", "load_balancer_address"); out != "203.0.113.80" {
		t.Fatalf("load balancer address output %q", out)
	}
	for _, item := range []struct{ name, id string }{{"vpc", "vpc-1"}, {"vpc_subnet", "vpc-1/subnet-1"}, {"nat_gateway", "vpc-1/nat-1"}, {"vpc_node_attachment", "vpc-1/vm-private"}, {"nat_port_forwarding_rule", "vpc-1/nat-1/pf-1"}, {"firewall_group", "group-1"}, {"firewall_rule", "group-1/rule-1"}, {"firewall_attachment", "group-1/vm-private"}, {"reserved_ip", "ip-1"}, {"reserved_ip_attachment", "ip-1/vm-public"}, {"load_balancer", "lb-1"}} {
		address := "ibee_" + item.name + ".test"
		run(0, "state", "rm", address)
		run(0, "import", "-input=false", "-no-color", address, item.id)
	}
	// The API does not read back create_default_subnet, so the first apply after
	// the import only records it in state; nothing is replaced.
	imported := run(2, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	if strings.Contains(imported, "must be replaced") || !strings.Contains(imported, "create_default_subnet") {
		t.Fatalf("import must only record create-only settings:\n%s", imported)
	}
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	// Exercise mutable fields, including a load balancer specification change.
	config = strings.Replace(config, `name = "web"`, `name = "web-2"`, 1)
	config = strings.Replace(config, "port = 8443", "port = 9443", 1)
	config = strings.Replace(config, `source = "203.0.113.0/24"`, `source = "198.51.100.0/24", action = "block"`, 1)
	config = strings.Replace(config, "internal_port = 443", "internal_port = 444", 1)
	config = strings.Replace(config, `name = "fixture"`, `name = "renamed-vpc"`, 1)
	config = strings.Replace(config, `dns = ["1.1.1.1", "8.8.8.8"]`, `dns = ["9.9.9.9"]`, 1)
	config = strings.Replace(config, `vm_id = "vm-public"`, `vm_id = "vm-public-2"`, 1)
	writeTestFile(t, filepath.Join(dir, "main.tf"), config)
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	// Changing automatic prefix must allocate a fresh CIDR, not reuse the prior
	// computed CIDR as though it were explicitly configured.
	config = strings.Replace(config, "prefix_length = 24", "prefix_length = 25", 1)
	writeTestFile(t, filepath.Join(dir, "main.tf"), config)
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	fixture.mu.Lock()
	fixture.objects["/networking/load-balancers/lb-1"]["name"] = "portal-drift"
	fixture.mu.Unlock()
	run(2, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	fixture.mu.Lock()
	fixture.allowed = false
	fixture.mu.Unlock()
	run(0, "destroy", "-auto-approve", "-input=false", "-no-color")
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if len(fixture.objects) != 0 {
		t.Fatalf("resources remain after destroy: %v", fixture.objects)
	}
}

type networkTerraformFixture struct {
	mu      sync.Mutex
	objects map[string]map[string]any
	allowed bool
}

func (f *networkTerraformFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	send := func(v any) { json.NewEncoder(w).Encode(v) }
	p := r.URL.Path
	if p == "/billing/resource-eligibility" {
		networkTestEligibility(w, f.allowed)
		return
	}
	if strings.HasPrefix(p, "/networking/load-balancers") {
		f.loadBalancer(w, r, p, send)
		return
	}
	body := map[string]any{}
	if r.Body != nil && (r.Method == "POST" || r.Method == "PATCH") {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	groupPath := "/networking/firewall-groups/group-1"
	if p == groupPath+"/rules" && r.Method == "POST" {
		body["rule_id"] = "rule-1"
		body["enabled"] = true
		body["system_managed"] = false
		if body["port_end"] == nil {
			body["port_end"] = body["port_start"]
		}
		f.objects[groupPath]["rules"] = []any{body}
		send(f.objects[groupPath])
		return
	}
	if p == groupPath+"/rules/rule-1" {
		rules := f.objects[groupPath]["rules"].([]any)
		if r.Method == "DELETE" {
			f.objects[groupPath]["rules"] = []any{}
			w.WriteHeader(204)
			return
		}
		for k, v := range body {
			rules[0].(map[string]any)[k] = v
		}
		send(f.objects[groupPath])
		return
	}
	if (p == "/networking/reserved-ips/ip-1/attach" || p == "/networking/reserved-ips/ip-1/detach" || p == "/networking/reserved-ips/ip-1/move") && r.Method == "POST" {
		ip := f.objects["/networking/reserved-ips/ip-1"]
		ip["attached_resource_id"] = body["vm_id"]
		ip["attached_vpc_id"] = body["vpc_id"]
		ip["attached_subnet_id"] = body["subnet_id"]
		send(ip)
		return
	}
	if r.Method == "POST" {
		var id, idField, collection string
		switch p {
		case "/networking/vpcs":
			id, idField, collection = "vpc-1", "vpc_id", p
			body["status"] = "available"
			body["subnets"] = []any{}
			if body["description"] == nil {
				body["description"] = ""
			}
		case "/networking/vpcs/vpc-1/subnets":
			id, idField, collection = "subnet-1", "subnet_id", p
			if body["cidr"] == nil {
				prefix := 24
				if n, ok := body["prefix_length"].(float64); ok {
					prefix = int(n)
				}
				body["cidr"] = fmt.Sprintf("10.144.0.0/%d", prefix)
			}
			body["gateway"] = "10.144.0.1"
			body["status"] = "available"
		case "/networking/vpcs/vpc-1/nat-gateways":
			if body["reserved_public_ip_id"] != nil {
				http.Error(w, "computed platform IP must not be reused as a reservation", 400)
				return
			}
			id, idField, collection = "nat-1", "nat_gateway_id", p
			body["public_ip_id"] = "nat-ip"
			body["public_ip"] = "203.0.113.2"
			body["site_id"] = "site"
			body["status"] = "available"
		case "/networking/vpcs/vpc-1/nodes":
			id, idField, collection = "vm-private", "vm_id", p
			body["allocation_id"] = "allocation-1"
			body["private_ip"] = "10.144.0.10"
			body["gateway"] = "10.144.0.1"
		case "/networking/vpcs/vpc-1/nat-gateways/nat-1/port-forwarding-rules":
			id, idField, collection = "pf-1", "port_forward_rule_id", p
			body["status"] = "available"
		case "/networking/firewall-groups":
			id, idField, collection = "group-1", "firewall_group_id", p
			body["status"] = "active"
			body["rules"] = []any{}
		case groupPath + "/attachments":
			id, idField, collection = "vm-private", "vm_id", p
			body["network_id"] = "network-1"
		case "/networking/reserved-ips":
			id, idField, collection = "ip-1", "public_ip_id", p
			body["address"] = "203.0.113.1"
			body["status"] = "reserved"
			body["reverse_dns"] = ""
		default:
			http.Error(w, "unexpected POST "+p, 400)
			return
		}
		body[idField] = id
		f.objects[collection+"/"+id] = body
		send(body)
		return
	}
	if obj, ok := f.objects[p]; ok {
		switch r.Method {
		case "PATCH":
			for k, v := range body {
				obj[k] = v
			}
		case "DELETE":
			delete(f.objects, p)
			w.WriteHeader(204)
			return
		}
		send(obj)
		return
	}
	if r.Method == "GET" && (strings.HasSuffix(p, "/nat-gateways") || strings.HasSuffix(p, "/nodes") || strings.HasSuffix(p, "/port-forwarding-rules") || strings.HasSuffix(p, "/attachments") || strings.HasSuffix(p, "/subnets")) {
		items := []any{}
		for key, obj := range f.objects {
			if strings.HasPrefix(key, p+"/") && !strings.Contains(strings.TrimPrefix(key, p+"/"), "/") {
				items = append(items, obj)
			}
		}
		send(items)
		return
	}
	http.Error(w, "missing fixture object "+p, 404)
}

// loadBalancer serves the regional load balancer API: every change is accepted
// as an operation, and updates must carry the current specification version.
func (f *networkTerraformFixture) loadBalancer(w http.ResponseWriter, r *http.Request, p string, send func(any)) {
	const id = "lb-1"
	objectPath := "/networking/load-balancers/" + id
	if r.Method != "GET" && r.Header.Get("Idempotency-Key") == "" {
		http.Error(w, "load balancer change without Idempotency-Key", 400)
		return
	}
	body := map[string]any{}
	if r.Method == "POST" || r.Method == "PUT" {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	accepted := func(op string) {
		w.WriteHeader(http.StatusAccepted)
		send(map[string]any{"id": op, "lb_id": id, "status": "queued"})
	}
	apply := func(obj, spec map[string]any) {
		// Answer like the live service (dev, 19 Nov): it fills in defaults the
		// configuration may leave out, such as rules: [] on a listener and the
		// algorithm and a null health check on a target group.
		if listeners, ok := spec["listeners"].([]any); ok {
			for _, l := range listeners {
				if listener, ok := l.(map[string]any); ok && listener["rules"] == nil {
					listener["rules"] = []any{}
				}
			}
		}
		if groups, ok := spec["target_groups"].([]any); ok {
			for _, g := range groups {
				if group, ok := g.(map[string]any); ok {
					if group["algorithm"] == nil {
						group["algorithm"] = "least_request"
					}
					if group["proxy_protocol"] == nil {
						group["proxy_protocol"] = "off"
					}
					group["session_persistence"] = nil
					if _, set := group["health_check"]; !set {
						group["health_check"] = nil
					}
					// Health-check defaults as the live service answers them (dev, 24 Nov).
					if check, ok := group["health_check"].(map[string]any); ok {
						defaults := map[string]any{"protocol": "TCP", "path": "/", "port": nil, "hostname": nil, "expected_statuses": []any{200}, "interval_seconds": 10, "timeout_seconds": 3, "healthy_threshold": 1}
						for k, v := range defaults {
							if check[k] == nil {
								check[k] = v
							}
						}
						if check["unhealthy_threshold"] == nil {
							check["unhealthy_threshold"] = map[bool]int{true: 1, false: 3}[check["protocol"] == "HTTP"]
						}
					}
				}
			}
		}
		if spec["logging"] == nil {
			// The live service always answers logging, even when it was not sent.
			spec["logging"] = map[string]any{"enabled": false, "dataset_id": nil}
		}
		// And firewall (public, no rules), with each rule's action.
		if spec["firewall"] == nil {
			spec["firewall"] = map[string]any{"mode": "public", "rules": []any{}}
		}
		if firewall, ok := spec["firewall"].(map[string]any); ok {
			if firewall["mode"] == nil {
				firewall["mode"] = "public"
			}
			if firewall["rules"] == nil {
				firewall["rules"] = []any{}
			}
			for _, rule := range firewall["rules"].([]any) {
				if rule, ok := rule.(map[string]any); ok && rule["action"] == nil {
					rule["action"] = "allow"
				}
			}
		}
		spec["managed_by"], spec["owner"] = "portal", nil
		for k, v := range spec {
			obj[k] = v
		}
		obj["spec"] = spec
	}
	switch {
	case p == "/networking/load-balancers/regions":
		send([]any{map[string]any{"id": "in-south", "code": "vga-dev", "name": "Chennai", "site_id": "VGA", "max_nodes": 1, "capabilities": map[string]any{"udp_firewall": true, "private_targets": false}}})
	case strings.HasPrefix(p, "/networking/load-balancers/operations/"):
		send(map[string]any{"id": strings.TrimPrefix(p, "/networking/load-balancers/operations/"), "lb_id": id, "status": "succeeded"})
	case p == "/networking/load-balancers" && r.Method == "POST":
		if body["region_id"] != "in-south" {
			http.Error(w, "unknown region", 400)
			return
		}
		obj := map[string]any{"id": id, "version": 1, "managed_by": "portal", "observed_state": "active", "scope": "regional", "capacity_mode": "fixed", "visibility": "external", "node_count": 1,
			"conditions": map[string]any{"addresses": []any{"203.0.113.80"}, "configuration_ready": true, "frontend_ready": true, "backend_ready": true, "reason": nil}}
		apply(obj, body)
		f.objects[objectPath] = obj
		accepted("op-create")
	case p == objectPath:
		obj, ok := f.objects[objectPath]
		if !ok {
			http.Error(w, `{"error":"not_found"}`, 404)
			return
		}
		switch r.Method {
		case "PUT":
			if fmt.Sprint(body["version"]) != fmt.Sprint(obj["version"]) {
				http.Error(w, "stale version", 409)
				return
			}
			spec, _ := body["specification"].(map[string]any)
			apply(obj, spec)
			obj["version"] = obj["version"].(int) + 1
			accepted("op-update")
		case "DELETE":
			delete(f.objects, objectPath)
			accepted("op-delete")
		default:
			send(obj)
		}
	default:
		http.Error(w, "unexpected load balancer request "+r.Method+" "+p, 400)
	}
}
