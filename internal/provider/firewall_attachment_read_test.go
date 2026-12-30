package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Exercise Read with one Terraform state per attachment in the same group.
func firewallAttachmentReads(t testing.TB, n int) (func(int) error, *atomic.Int32) {
	t.Helper()
	r := NewFirewallAttachmentResource().(*networkResource)
	schema := networkTestSchema(r)
	entries := make([]map[string]string, n)
	states := make([]tfsdk.State, n)
	for i := range entries {
		id := fmt.Sprintf("vm-%05d", i)
		entries[i] = map[string]string{"vm_id": id, "network_id": fmt.Sprintf("net-%05d", i), "firewall_group_id": "group"}
		states[i].Schema = schema
		v := networkValues{"id": types.StringValue(id), "firewall_group_id": types.StringValue("group"), "vm_id": types.StringValue(id), "network_id": types.StringNull()}
		if d := r.set(t.Context(), &states[i], v); d.HasError() {
			t.Fatal(d)
		}
	}
	pages := map[int][]byte{}
	for i := 0; i < n; i += 100 {
		pages[i], _ = json.Marshal(entries[i:min(i+100, n)])
	}
	var calls atomic.Int32
	r.client = networkTestClient(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		offset, err := strconv.Atoi(req.URL.Query().Get("skip"))
		if err != nil || req.URL.Query().Get("limit") != "100" || pages[offset] == nil {
			t.Errorf("unexpected page %s", req.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		time.Sleep(3 * time.Millisecond)
		w.Write(pages[offset])
	})
	return func(i int) error {
		resp := resource.ReadResponse{State: states[i]}
		r.Read(t.Context(), resource.ReadRequest{State: states[i]}, &resp)
		if resp.Diagnostics.HasError() {
			return fmt.Errorf("read %d: %v", i, resp.Diagnostics)
		}
		var network string
		d := resp.State.GetAttribute(t.Context(), path.Root("network_id"), &network)
		if d.HasError() || network != entries[i]["network_id"] {
			return fmt.Errorf("attachment %d got network %q: %v", i, network, d)
		}
		return nil
	}, &calls
}

func TestFirewallAttachmentReadsShareEachPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		read, calls := firewallAttachmentReads(t, 102)
		var wg sync.WaitGroup
		for _, i := range []int{0, 99, 100, 101} {
			wg.Go(func() {
				if err := read(i); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if calls.Load() != 2 {
			t.Fatalf("expected one GET per page, got %d", calls.Load())
		}
		if err := read(101); err != nil || calls.Load() != 4 {
			t.Fatalf("later refresh must read both pages again: calls=%d err=%v", calls.Load(), err)
		}
	})
}

func BenchmarkFirewallAttachmentRead(b *testing.B) {
	for _, n := range []int{8, 250} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			read, calls := firewallAttachmentReads(b, n)
			for b.Loop() {
				var wg sync.WaitGroup
				for worker := range 8 {
					wg.Go(func() {
						for i := worker; i < n; i += 8 {
							if err := read(i); err != nil {
								b.Error(err)
							}
						}
					})
				}
				wg.Wait()
			}
			b.ReportMetric(float64(calls.Load())/float64(b.N), "GETs/batch")
		})
	}
}
