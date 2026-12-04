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
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const apiTokenTestValue = "ibee_fixture_token_value_shown_once"

// apiTokenFixture is a minimal public API for /api-tokens: create makes
// cred_1, cred_2 and so on, get reads them and delete revokes them (a revoked
// token then reads as 404 here). token is the last one created.
type apiTokenFixture struct {
	t      *testing.T
	mu     sync.Mutex
	calls  []string
	body   map[string]any
	token  map[string]any
	tokens map[string]map[string]any
	next   int
	status int // when set, every request answers this status
	answer string
}

func (f *apiTokenFixture) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

// revokes counts DELETE requests for any token.
func (f *apiTokenFixture) revokes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "DELETE /api-tokens/") {
			n++
		}
	}
	return n
}

func (f *apiTokenFixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.Method+" "+req.URL.Path)
	if req.URL.Query().Get("workspace_id") != "workspace" || req.Header.Get("Authorization") != "Bearer token" {
		f.t.Errorf("request lost the workspace or token: %s", req.URL)
	}
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
		fmt.Fprint(w, f.answer)
		return
	}
	switch {
	case req.Method == http.MethodPost && req.URL.Path == "/api-tokens":
		f.body = map[string]any{}
		if err := json.NewDecoder(req.Body).Decode(&f.body); err != nil {
			f.t.Fatal(err)
		}
		if f.tokens == nil {
			f.tokens = map[string]map[string]any{}
		}
		f.next++
		id := fmt.Sprintf("cred_%d", f.next)
		f.token = map[string]any{"id": id, "name": f.body["name"], "description": f.body["description"], "scopes": f.body["scopes"], "workspace_scope": "selected", "workspace_ids": []string{"907479"}, "status": "active", "token_prefix": "ibee_prod_key_ab12", "expires_at": "2027-06-30T00:00:00+00:00", "last_used_at": nil, "created_at": "2026-12-02T10:00:00Z"}
		if ids, ok := f.body["workspace_ids"]; ok {
			f.token["workspace_ids"] = ids
		}
		f.tokens[id] = f.token
		created := map[string]any{"token": apiTokenTestValue}
		for k, v := range f.token {
			created[k] = v
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(created)
	case strings.HasPrefix(req.URL.Path, "/api-tokens/") && f.tokens[strings.TrimPrefix(req.URL.Path, "/api-tokens/")] != nil:
		id := strings.TrimPrefix(req.URL.Path, "/api-tokens/")
		if req.Method == http.MethodDelete {
			delete(f.tokens, id)
			fmt.Fprintf(w, `{"id":%q,"status":"revoked","revoked_at":"2026-12-03T00:00:00Z"}`, id)
			return
		}
		_ = json.NewEncoder(w).Encode(f.tokens[id])
	case req.URL.Path == "/api-token-scopes" && req.Method == http.MethodGet:
		fmt.Fprint(w, `{"items":[{"scope":"vm.read","description":"Read VMs"},{"scope":"api-tokens.write","description":"Create and revoke API tokens"}]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"not_found","message":"API token not found"}`)
	}
}

func apiTokenTestPlan() apiTokenModel {
	return apiTokenModel{
		ID: types.StringUnknown(), Name: types.StringValue("ci-deploy"), Description: types.StringValue("GitHub Actions deploys"),
		Scopes:       types.SetValueMust(types.StringType, []attr.Value{types.StringValue("vm.write"), types.StringValue("vm.read")}),
		WorkspaceIDs: types.SetValueMust(types.StringType, []attr.Value{types.StringValue("907479")}),
		ExpiresAt:    types.StringValue("2027-06-30T00:00:00Z"),
		Token:        types.StringUnknown(), Status: types.StringUnknown(), TokenPrefix: types.StringUnknown(), WorkspaceScope: types.StringUnknown(), CreatedAt: types.StringUnknown(), LastUsedAt: types.StringUnknown(),
	}
}

func apiTokenCreate(t *testing.T, r *apiTokenResource, plan apiTokenModel) resource.CreateResponse {
	t.Helper()
	create := resource.CreateResponse{State: computeState(t, r, nil)}
	r.Create(context.Background(), resource.CreateRequest{Plan: computePlanState(t, r, plan)}, &create)
	computeNoErrors(t, create.Diagnostics)
	return create
}

func TestApiTokenLifecycleKeepsTheTokenAcrossRefresh(t *testing.T) {
	ctx := context.Background()
	fixture := &apiTokenFixture{t: t}
	r := &apiTokenResource{client: computeTestClient(t, fixture.ServeHTTP)}
	create := apiTokenCreate(t, r, apiTokenTestPlan())
	if want := map[string]any{"name": "ci-deploy", "description": "GitHub Actions deploys", "scopes": []any{"vm.read", "vm.write"}, "workspace_ids": []any{"907479"}, "expires_at": "2027-06-30T00:00:00Z"}; !reflect.DeepEqual(fixture.body, want) {
		t.Fatalf("create body = %v, want %v", fixture.body, want)
	}
	var created apiTokenModel
	computeNoErrors(t, create.State.Get(ctx, &created))
	if created.ID.ValueString() != "cred_1" || created.Token.ValueString() != apiTokenTestValue || created.Status.ValueString() != "active" || created.TokenPrefix.ValueString() != "ibee_prod_key_ab12" || created.WorkspaceScope.ValueString() != "selected" || created.CreatedAt.ValueString() != "2026-12-02T10:00:00Z" || !created.LastUsedAt.IsNull() {
		t.Fatalf("unexpected created state: %+v", created)
	}
	if created.ExpiresAt.ValueString() != "2027-06-30T00:00:00Z" {
		t.Fatalf("the configured expires_at must be kept when the API writes the same instant differently: %s", created.ExpiresAt)
	}

	// Refresh: the API never returns the value again, and nothing else changed.
	read := resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
	computeNoErrors(t, read.Diagnostics)
	if !read.State.Raw.Equal(create.State.Raw) {
		t.Fatal("refresh must keep the token value and change nothing")
	}

	// Drift outside Terraform is recorded (and the replace-only arguments plan a replacement).
	fixture.token["last_used_at"] = "2026-12-02T11:00:00Z"
	fixture.token["scopes"] = []string{"vm.read"}
	drift := resource.ReadResponse{State: read.State}
	r.Read(ctx, resource.ReadRequest{State: read.State}, &drift)
	computeNoErrors(t, drift.Diagnostics)
	var drifted apiTokenModel
	computeNoErrors(t, drift.State.Get(ctx, &drifted))
	if drifted.LastUsedAt.ValueString() != "2026-12-02T11:00:00Z" || len(drifted.Scopes.Elements()) != 1 || drifted.Token.ValueString() != apiTokenTestValue {
		t.Fatalf("drift not recorded, or the token value lost: %+v", drifted)
	}

	del := resource.DeleteResponse{}
	r.Delete(ctx, resource.DeleteRequest{State: drift.State}, &del)
	computeNoErrors(t, del.Diagnostics)
	if fixture.count("DELETE /api-tokens/cred_1") != 1 {
		t.Fatal("destroy must revoke the token with DELETE")
	}
	gone := resource.ReadResponse{State: drift.State}
	r.Read(ctx, resource.ReadRequest{State: drift.State}, &gone)
	computeNoErrors(t, gone.Diagnostics)
	if !gone.State.Raw.IsNull() {
		t.Fatal("a 404 on read must remove the token from state")
	}
}

func TestApiTokenOmittedArgumentsRecordTheAPIAnswer(t *testing.T) {
	ctx := context.Background()
	fixture := &apiTokenFixture{t: t}
	r := &apiTokenResource{client: computeTestClient(t, fixture.ServeHTTP)}
	plan := apiTokenTestPlan()
	plan.Description, plan.WorkspaceIDs, plan.ExpiresAt = types.StringNull(), types.SetUnknown(types.StringType), types.StringUnknown()
	create := apiTokenCreate(t, r, plan)
	if want := map[string]any{"name": "ci-deploy", "scopes": []any{"vm.read", "vm.write"}}; !reflect.DeepEqual(fixture.body, want) {
		t.Fatalf("omitted arguments must not be sent: %v", fixture.body)
	}
	var created apiTokenModel
	computeNoErrors(t, create.State.Get(ctx, &created))
	if !created.Description.IsNull() || created.ExpiresAt.ValueString() != "2027-06-30T00:00:00+00:00" || fmt.Sprint(created.WorkspaceIDs) != `["907479"]` {
		t.Fatalf("the API's answer must be recorded: %+v", created)
	}
	read := resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
	computeNoErrors(t, read.Diagnostics)
	if !read.State.Raw.Equal(create.State.Raw) {
		t.Fatal("refresh changed an unconfigured token")
	}
}

func TestApiTokenDeleteTreatsNotFoundAsDone(t *testing.T) {
	fixture := &apiTokenFixture{t: t, status: http.StatusNotFound, answer: `{"error":"not_found","message":"API token not found"}`}
	r := &apiTokenResource{client: computeTestClient(t, fixture.ServeHTTP)}
	state := apiTokenTestPlan()
	state.ID, state.Token = types.StringValue("cred_1"), types.StringValue(apiTokenTestValue)
	del := resource.DeleteResponse{}
	r.Delete(context.Background(), resource.DeleteRequest{State: computeState(t, r, state)}, &del)
	computeNoErrors(t, del.Diagnostics)

	fixture.status, fixture.answer = http.StatusForbidden, `{"error":"scope_not_held","message":"needs api-tokens.write","required_scope":"api-tokens.write"}`
	refused := resource.DeleteResponse{}
	r.Delete(context.Background(), resource.DeleteRequest{State: computeState(t, r, state)}, &refused)
	if !refused.Diagnostics.HasError() {
		t.Fatal("a refused revoke must fail the destroy")
	}
}

func TestApiTokenImportLeavesTheTokenNull(t *testing.T) {
	ctx := context.Background()
	fixture := &apiTokenFixture{t: t}
	r := &apiTokenResource{client: computeTestClient(t, fixture.ServeHTTP)}
	apiTokenCreate(t, r, apiTokenTestPlan())

	imp := resource.ImportStateResponse{State: computeState(t, r, nil)}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "cred_1"}, &imp)
	computeNoErrors(t, imp.Diagnostics)
	read := resource.ReadResponse{State: imp.State}
	r.Read(ctx, resource.ReadRequest{State: imp.State}, &read)
	computeNoErrors(t, read.Diagnostics)
	var got apiTokenModel
	computeNoErrors(t, read.State.Get(ctx, &got))
	if got.ID.ValueString() != "cred_1" || !got.Token.IsNull() || got.Name.ValueString() != "ci-deploy" || got.Description.ValueString() != "GitHub Actions deploys" || len(got.Scopes.Elements()) != 2 || got.ExpiresAt.ValueString() != "2027-06-30T00:00:00+00:00" {
		t.Fatalf("unexpected imported state: %+v", got)
	}

	bad := resource.ImportStateResponse{State: computeState(t, r, nil)}
	r.ImportState(ctx, resource.ImportStateRequest{ID: ""}, &bad)
	if !bad.Diagnostics.HasError() {
		t.Fatal("an empty import ID must be refused")
	}
}

func TestApiTokenRevokedOutsideTerraformLeavesState(t *testing.T) {
	ctx := context.Background()
	fixture := &apiTokenFixture{t: t}
	r := &apiTokenResource{client: computeTestClient(t, fixture.ServeHTTP)}
	create := apiTokenCreate(t, r, apiTokenTestPlan())
	fixture.token["status"] = "revoked"
	read := resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
	computeNoErrors(t, read.Diagnostics)
	if !read.State.Raw.IsNull() {
		t.Fatal("a revoked token must leave state so the next apply creates a new one")
	}

	// An expired token stays, showing status expired.
	fixture.token["status"] = "expired"
	expired := resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &expired)
	computeNoErrors(t, expired.Diagnostics)
	var got apiTokenModel
	computeNoErrors(t, expired.State.Get(ctx, &got))
	if got.Status.ValueString() != "expired" || got.Token.ValueString() != apiTokenTestValue {
		t.Fatalf("unexpected expired state: %+v", got)
	}
}

func TestApiTokenCreateRelaysEscalationRefusal(t *testing.T) {
	fixture := &apiTokenFixture{t: t, status: http.StatusForbidden, answer: `{"error":"scope_not_held","message":"The calling token does not hold vm.write."}`}
	r := &apiTokenResource{client: computeTestClient(t, fixture.ServeHTTP)}
	create := resource.CreateResponse{State: computeState(t, r, nil)}
	r.Create(context.Background(), resource.CreateRequest{Plan: computePlanState(t, r, apiTokenTestPlan())}, &create)
	if !create.Diagnostics.HasError() || !strings.Contains(create.Diagnostics[0].Detail(), "403 scope_not_held") || !create.State.Raw.IsNull() {
		t.Fatalf("the refusal must be shown and nothing stored: %v", create.Diagnostics)
	}
	if fixture.count("POST /api-tokens") != 1 {
		t.Fatal("a write must never be retried")
	}
}

func TestApiTokenSchema(t *testing.T) {
	r := &apiTokenResource{}
	var sch resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sch)
	attrs := sch.Schema.Attributes
	if !attrs["token"].IsSensitive() || !attrs["token"].IsComputed() || attrs["token"].IsOptional() {
		t.Fatal("token must be sensitive and computed only")
	}
	for _, name := range []string{"name", "description", "expires_at"} {
		if !hasRequiresReplace(attrs[name].(schema.StringAttribute).PlanModifiers) {
			t.Errorf("%s must force replacement", name)
		}
	}
	for _, name := range []string{"scopes", "workspace_ids"} {
		found := false
		for _, m := range attrs[name].(schema.SetAttribute).PlanModifiers {
			found = found || strings.Contains(m.Description(context.Background()), "destroy and recreate")
		}
		if !found {
			t.Errorf("%s must force replacement", name)
		}
	}
	if !strings.Contains(sch.Schema.Description, "stored in plain text in the state file") {
		t.Error("the description must warn that the token is stored in state")
	}

	timeCheck := attrs["expires_at"].(schema.StringAttribute).Validators[0]
	for value, ok := range map[string]bool{"2027-06-30T00:00:00Z": true, "2027-06-30T05:30:00+05:30": true, "2027-06-30": false, "next year": false} {
		resp := validator.StringResponse{}
		timeCheck.ValidateString(context.Background(), validator.StringRequest{Path: path.Root("expires_at"), ConfigValue: types.StringValue(value)}, &resp)
		if resp.Diagnostics.HasError() == ok {
			t.Errorf("expires_at %q: accepted = %v, want %v", value, !resp.Diagnostics.HasError(), ok)
		}
	}
	setCheck := attrs["workspace_ids"].(schema.SetAttribute).Validators[0]
	empty := validator.SetResponse{}
	setCheck.ValidateSet(context.Background(), validator.SetRequest{Path: path.Root("workspace_ids"), ConfigValue: types.SetValueMust(types.StringType, nil)}, &empty)
	if !empty.Diagnostics.HasError() {
		t.Error("an empty workspace_ids must be refused")
	}
}

func hasRequiresReplace(modifiers []planmodifier.String) bool {
	for _, m := range modifiers {
		if strings.Contains(m.Description(context.Background()), "destroy and recreate") {
			return true
		}
	}
	return false
}

func TestApiTokenScopesDataSource(t *testing.T) {
	fixture := &apiTokenFixture{t: t}
	d := NewApiTokenScopesDataSource().(*apiTokenScopesDataSource)
	d.client = computeTestClient(t, fixture.ServeHTTP)
	var sch datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &sch)
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: sch.Schema}}
	d.Read(context.Background(), datasource.ReadRequest{}, &resp)
	computeNoErrors(t, resp.Diagnostics)
	var got apiTokenScopesModel
	computeNoErrors(t, resp.State.Get(context.Background(), &got))
	if len(got.Scopes) != 2 || got.Scopes[0].Scope.ValueString() != "vm.read" || got.Scopes[1].Description.ValueString() != "Create and revoke API tokens" {
		t.Fatalf("unexpected scopes: %+v", got)
	}

	fixture.status, fixture.answer = http.StatusOK, `{}`
	missing := datasource.ReadResponse{State: tfsdk.State{Schema: sch.Schema}}
	d.Read(context.Background(), datasource.ReadRequest{}, &missing)
	if !missing.Diagnostics.HasError() {
		t.Fatal("a response without items must be an error")
	}
}

// Runs ibee_api_token and ibee_api_token_scopes through the Terraform CLI
// against a loopback fixture. Never uses a real IBEE endpoint.
func TestTerraformApiToken(t *testing.T) {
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
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
		if strings.Contains(string(out), apiTokenTestValue) {
			t.Fatalf("terraform %v printed the token value:\n%s", args, out)
		}
		return string(out)
	}
	root, _ := filepath.Abs("../..")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(bin, "terraform-provider-ibee"), ".")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	fixture := &apiTokenFixture{t: t}
	server := httptest.NewServer(fixture)
	defer server.Close()
	config := func(name string) string {
		return fmt.Sprintf(`terraform {
  required_providers {
    ibee = { source = "ibee/ibee" }
  }
}
provider "ibee" {
  endpoint     = %q
  token        = "token"
  workspace_id = "workspace"
}
resource "ibee_api_token" "ci" {
  name          = %q
  description   = "GitHub Actions deploys"
  scopes        = ["vm.read", "vm.write"]
  workspace_ids = ["907479"]
  expires_at    = "2027-06-30T00:00:00Z"
}
resource "ibee_api_token" "defaults" {
  name   = "inherits"
  scopes = ["vm.read"]
}
data "ibee_api_token_scopes" "all" {}
output "ci_token" {
  value     = ibee_api_token.ci.token
  sensitive = true
}
output "scope_names" {
  value = [for s in data.ibee_api_token_scopes.all.scopes : s.scope]
}
`, server.URL, name)
	}
	writeTestFile(t, filepath.Join(work, "main.tf"), config("ci-deploy"))
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	state, err := os.ReadFile(filepath.Join(work, "terraform.tfstate"))
	if err != nil || strings.Count(string(state), apiTokenTestValue) < 2 {
		t.Fatal("the token value returned at creation must be kept in state")
	}
	if fixture.count("POST /api-tokens") != 2 {
		t.Fatal("apply must create each token once")
	}
	if out := run(0, "output", "-no-color"); !strings.Contains(out, "ci_token = <sensitive>") {
		t.Fatalf("the token output must be hidden:\n%s", out)
	}

	// A name change replaces the token: revoke the old one, create a new one.
	writeTestFile(t, filepath.Join(work, "main.tf"), config("ci-deploy-2"))
	plan := run(2, "plan", "-detailed-exitcode", "-input=false", "-no-color")
	if !strings.Contains(plan, "forces replacement") || !strings.Contains(plan, "1 to add, 0 to change, 1 to destroy") {
		t.Fatalf("a name change must replace only that token:\n%s", plan)
	}
	run(0, "apply", "-auto-approve", "-input=false", "-no-color")
	if fixture.revokes() != 1 || fixture.count("POST /api-tokens") != 3 {
		t.Fatal("replacement must revoke the old token and create a new one")
	}
	run(0, "plan", "-detailed-exitcode", "-input=false", "-no-color")

	// A token revoked outside Terraform is created again.
	fixture.mu.Lock()
	fixture.tokens["cred_3"]["status"] = "revoked"
	fixture.mu.Unlock()
	if plan := run(2, "plan", "-detailed-exitcode", "-input=false", "-no-color"); !strings.Contains(plan, "1 to add, 0 to change, 0 to destroy") {
		t.Fatalf("a revoked token must be planned for creation:\n%s", plan)
	}

	run(0, "destroy", "-auto-approve", "-input=false", "-no-color")
	if fixture.revokes() != 2 {
		t.Fatal("destroy must revoke the remaining token")
	}
}
