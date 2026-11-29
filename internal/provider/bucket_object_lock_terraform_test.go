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

// A bucket with object lock whose retention ibee_bucket_object_lock manages
// must converge: before the fix every plan showed an update of ibee_bucket
// with identical before and after values.
func TestTerraformLifecycleObjectLockBucket(t *testing.T) {
	if os.Getenv("IBEE_TF_TEST") != "1" {
		t.Skip("set IBEE_TF_TEST=1 for Terraform CLI lifecycle checks against local mocks")
	}
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(bin, "terraform-provider-ibee"), ".")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cli := filepath.Join(dir, "dev.tfrc")
	writeTestFile(t, cli, fmt.Sprintf("provider_installation {\n dev_overrides { \"devs-ibee/ibee\" = %q }\n direct {}\n}\n", bin))
	f := &objectLockFixture{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	var env []string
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
		cmd.Dir = work
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if e, ok := err.(*exec.ExitError); ok {
				code = e.ExitCode()
			} else {
				t.Fatalf("terraform %v: %v", args, err)
			}
		}
		if code != want {
			t.Fatalf("terraform %v returned %d, expected %d\n%s", args, code, want, out)
		}
		return string(out)
	}
	config := func(public bool) {
		writeTestFile(t, filepath.Join(work, "main.tf"), fmt.Sprintf(`terraform {
 required_providers { ibee = { source = "devs-ibee/ibee" } }
}
provider "ibee" {
 endpoint = %q
 token = "lock-fixture-token"
 workspace_id = "lock-workspace"
}
resource "ibee_bucket" "lock" {
 name = "records"
 region = "region-1"
 object_lock_enabled = true
 is_public = %t
}
resource "ibee_bucket_object_lock" "lock" {
 bucket_name = ibee_bucket.lock.name
 mode = "GOVERNANCE"
 days = 1
}
`, srv.URL, public))
	}
	config(false)
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	for _, address := range []string{"ibee_bucket.lock", "ibee_bucket_object_lock.lock"} {
		run(0, "state", "rm", address)
		run(0, "import", "-input=false", "-no-color", address, "records")
	}
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	// A real change still plans, applies and converges.
	f.mu.Lock()
	f.bucket["object_count"] = 3
	f.mu.Unlock()
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	config(true)
	changed := run(2, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	if !strings.Contains(changed, "is_public") || !strings.Contains(changed, "ibee_bucket.lock will be updated in-place") {
		t.Fatalf("is_public change not planned:\n%s", changed)
	}
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	// The API refuses to remove the retention, as the documentation now says;
	// state rm stops managing it without changing the bucket.
	refused := run(1, "destroy", "-auto-approve", "-input=false", "-no-color", "-target=ibee_bucket_object_lock.lock")
	if !strings.Contains(refused, "Retention rule is required") {
		t.Fatalf("the API's refusal must reach the caller:\n%s", refused)
	}
	run(0, "state", "rm", "ibee_bucket_object_lock.lock")
	run(0, "destroy", "-auto-approve", "-input=false", "-no-color")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bucket != nil || f.puts != 1 {
		t.Fatalf("bucket=%v retention puts=%d", f.bucket, f.puts)
	}
}

type objectLockFixture struct {
	mu     sync.Mutex
	bucket map[string]any
	rule   map[string]any
	puts   int
}

func (f *objectLockFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer lock-fixture-token" || r.URL.Query().Get("workspace_id") != "lock-workspace" {
		http.Error(w, "bad fixture auth", 403)
		return
	}
	send := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	var body map[string]any
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/object-storage/buckets":
		f.bucket = map[string]any{"name": body["name"], "region": body["region"], "is_public": false, "bucket_lock_enabled": body["object_lock_enabled"], "status": "active", "plan": "Standard", "site_id": "site-1", "object_count": 0, "total_size": 0}
		send(201, f.bucket)
	case f.bucket == nil:
		send(404, map[string]any{"error": "not_found", "message": "Bucket not found"})
	case r.URL.Path == "/object-storage/buckets/records":
		switch r.Method {
		case http.MethodGet:
			send(200, f.bucket)
		case http.MethodPatch:
			for k, v := range body {
				f.bucket[k] = v
			}
			send(200, f.bucket)
		case http.MethodDelete:
			f.bucket = nil
			send(200, map[string]any{"deletion": "deleted"})
		}
	case r.URL.Path == "/object-storage/buckets/records/object-lock":
		switch r.Method {
		case http.MethodGet:
			var rule any
			if f.rule != nil {
				rule = f.rule
			}
			send(200, map[string]any{"object_lock_enabled": "Enabled", "rule": rule})
		case http.MethodPut:
			rule, _ := body["rule"].(map[string]any)
			if rule == nil {
				send(400, map[string]any{"error": "bad_request", "message": "Retention rule is required"})
				return
			}
			f.puts++
			f.rule = map[string]any{"mode": rule["mode"], "days": rule["days"], "years": nil}
			send(200, map[string]any{"object_lock_enabled": "Enabled", "rule": f.rule})
		}
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, 500)
	}
}
