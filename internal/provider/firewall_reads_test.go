package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestFirewallReadIndependentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type callerKey struct{}
		var calls atomic.Int32
		c := networkTestClient(func(w http.ResponseWriter, req *http.Request) {
			if req.Context().Value(callerKey{}) != nil {
				t.Error("shared request inherited a caller's private context")
			}
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			fmt.Fprint(w, `{"rules":[{"rule_id":"ok"}]}`)
		})
		read := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() {
				rule, err := c.readFirewallRule(ctx, "group", "ok")
				if err == nil && (rule == nil || rule.RuleID != "ok") {
					err = fmt.Errorf("unexpected rule %v", rule)
				}
				done <- err
			}()
			synctest.Wait()
			return done
		}

		short, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		first := read(context.WithValue(short, callerKey{}, "private"))
		ctx, cancel := context.WithCancel(t.Context())
		second := read(ctx)
		third := read(t.Context())
		cancel()
		if err := <-second; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled joiner: %v", err)
		}
		if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first caller's deadline: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected one GET during backoff, got %d", calls.Load())
		}
		if err := <-third; err != nil || calls.Load() != 2 {
			t.Fatalf("surviving reader: calls=%d err=%v", calls.Load(), err)
		}
	})
}

func TestFirewallLastReaderCancelsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		stopped := make(chan struct{})
		c := networkTestClient(func(w http.ResponseWriter, req *http.Request) {
			if calls.Add(1) == 1 {
				<-req.Context().Done()
				close(stopped)
			}
			fmt.Fprint(w, `[]`)
		})
		const page = "/networking/firewall-groups/g/attachments?limit=100&skip=0"
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 2)
		for range 2 {
			go func() {
				_, _, err := c.readFirewallAttachment(ctx, page, "vm")
				done <- err
			}()
		}
		synctest.Wait()
		cancel()
		for range 2 {
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled caller: %v", err)
			}
		}
		<-stopped
		if _, _, err := c.readFirewallAttachment(t.Context(), page, "vm"); err != nil || calls.Load() != 2 {
			t.Fatalf("fresh GET after cancellation: calls=%d err=%v", calls.Load(), err)
		}
	})
}

func TestFirewallReadsAcrossWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gets, writes atomic.Int32
		finishWrite := make(chan struct{})
		releaseOld := make(chan struct{})
		releaseNew := make(chan struct{})
		c := networkTestClient(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodDelete {
				writes.Add(1)
				<-finishWrite
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			n := gets.Add(1)
			switch n {
			case 1:
				<-releaseOld
			case 3:
				<-releaseNew
			}
			fmt.Fprintf(w, `[{"vm_id":"vm","network_id":"%d"}]`, n)
		})
		const page = "/networking/firewall-groups/g/attachments?limit=100&skip=0"
		read := func() <-chan any {
			done := make(chan any, 1)
			go func() {
				item, count, err := c.readFirewallAttachment(t.Context(), page, "vm")
				if err != nil || count != 1 {
					done <- fmt.Errorf("page=%v err=%v", item, err)
					return
				}
				done <- item["network_id"]
			}()
			synctest.Wait()
			return done
		}
		old := read()
		deleted := make(chan error, 1)
		go func() {
			deleted <- c.do(t.Context(), http.MethodDelete, "/networking/firewall-groups/g/attachments/vm", nil, nil)
		}()
		synctest.Wait()
		if got := <-read(); got != "2" {
			t.Fatalf("read during write: %v", got)
		}
		close(finishWrite)
		if err := <-deleted; err == nil || writes.Load() != 1 {
			t.Fatalf("DELETE: calls=%d err=%v", writes.Load(), err)
		}
		fresh := read()
		close(releaseOld)
		if got := <-old; got != "1" {
			t.Fatalf("original read: %v", got)
		}
		// Completion of the old request must not evict its replacement.
		joined := read()
		close(releaseNew)
		if a, b := <-fresh, <-joined; a != "3" || b != "3" {
			t.Fatalf("post-write readers got %v, %v", a, b)
		}
		if got := <-read(); got != "4" {
			t.Fatalf("reused completed page: %v", got)
		}
	})
}

func TestFirewallReadResultsArePrivate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const page = "/networking/firewall-groups/g/attachments?limit=100&skip=0"
		var calls atomic.Int32
		c := networkTestClient(func(w http.ResponseWriter, req *http.Request) {
			n := calls.Add(1)
			time.Sleep(time.Millisecond)
			switch req.URL.Path {
			case "/networking/firewall-groups/g":
				fmt.Fprint(w, `{"rules":[{"rule_id":"id","port_start":1,"port_end":2,"description":"d","priority":3,"remote_targets":["a"]}]}`)
			case "/networking/firewall-groups/g/attachments":
				fmt.Fprint(w, `[{"vm_id":"vm","network_id":"n","extra":[{"name":"one"}]}]`)
			default:
				w.Header().Set("X-Request-Id", fmt.Sprintf("request-%d", n))
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"detail":[{"msg":"denied"}]}`)
			}
		})

		var rules [2]*firewallRuleAPI
		var items [2]map[string]any
		var failures [2]*apiError
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Go(func() {
				var err error
				rules[i], err = c.readFirewallRule(t.Context(), "g", "id")
				if err != nil || rules[i] == nil {
					t.Errorf("rule %d: %v", i, err)
				}
				items[i], _, err = c.readFirewallAttachment(t.Context(), page, "vm")
				if err != nil || items[i] == nil {
					t.Errorf("attachment %d: %v", i, err)
				}
				_, err = c.readFirewallRule(t.Context(), "forbidden", "id")
				if !errors.As(err, &failures[i]) || len(failures[i].FieldErrors) != 1 {
					t.Errorf("diagnostic %d: %v", i, err)
				}
			})
		}
		wg.Wait()
		if calls.Load() != 4 || t.Failed() {
			t.Fatalf("expected two shared successes and two private failures, got %d calls", calls.Load())
		}
		if failures[0].RequestID == failures[1].RequestID {
			t.Fatal("both readers used the same failed GET")
		}

		*rules[0].PortStart, *rules[0].PortEnd, *rules[0].Priority = 4, 5, 6
		*rules[0].Description, rules[0].RemoteTargets[0] = "changed", "b"
		if r := rules[1]; *r.PortStart != 1 || *r.PortEnd != 2 || *r.Priority != 3 || *r.Description != "d" || r.RemoteTargets[0] != "a" {
			t.Fatal("readers shared a mutable rule")
		}
		items[0]["network_id"] = "changed"
		items[0]["extra"].([]any)[0].(map[string]any)["name"] = "two"
		if items[1]["network_id"] != "n" || items[1]["extra"].([]any)[0].(map[string]any)["name"] != "one" {
			t.Fatal("readers shared a mutable attachment")
		}
		failures[0].Status = http.StatusNotFound
		failures[0].FieldErrors[0] = "changed"
		if IsNotFound(failures[1]) || failures[1].FieldErrors[0] != "denied" {
			t.Fatal("readers shared a mutable API error")
		}
	})
}

func TestFirewallReadPinsIdentityAcrossRetry(t *testing.T) {
	for _, field := range []string{"workspace", "endpoint", "token"} {
		t.Run(field, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				c := networkTestClient(func(w http.ResponseWriter, req *http.Request) {
					if calls.Add(1) == 1 {
						w.Header().Set("Retry-After", "1")
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					original := req.URL.Query().Get("workspace_id") == "workspace" &&
						req.URL.Host == "network-fixture.test" && req.Header.Get("Authorization") == "Bearer fixture"
					fmt.Fprintf(w, `{"rules":[{"rule_id":"id","enabled":%t}]}`, original)
				})
				first := make(chan bool, 1)
				go func() {
					rule, err := c.readFirewallRule(t.Context(), "g", "id")
					first <- err == nil && rule != nil && rule.Enabled
				}()
				// Simulate reconfiguration during backoff. No settings are
				// being read while we change one part of the identity.
				synctest.Wait()
				switch field {
				case "workspace":
					c.workspaceID = "other"
				case "endpoint":
					c.endpoint = "https://other.test"
				case "token":
					c.token = "other"
				}
				rule, err := c.readFirewallRule(t.Context(), "g", "id")
				if !<-first || err != nil || rule == nil || rule.Enabled || calls.Load() != 3 {
					t.Fatalf("GET crossed identities: calls=%d err=%v", calls.Load(), err)
				}
			})
		})
	}
}

func TestFirewallAttachmentPageMatchesDirectRead(t *testing.T) {
	const page = "/networking/firewall-groups/g/attachments?limit=100&skip=0"
	for _, body := range []string{
		"", "null", "[", "{}", "[1]", "[null]", "[]", `[{"vm_id":1}]`,
		`[{"vm_id":"vm","network_id":null},{"vm_id":"vm","network_id":"later"}]`,
		`[{"vm_id":"vm","network_id":"n","extra":{"nested":[true,1,null]}}]`,
	} {
		c := networkTestClient(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, body)
		})
		items, directErr := c.networkList(t.Context(), page)
		var want map[string]any
		for _, item := range items {
			if item["vm_id"] == "vm" {
				want = item
				break
			}
		}
		got, count, err := c.readFirewallAttachment(t.Context(), page, "vm")
		if !reflect.DeepEqual(got, want) || count != len(items) || fmt.Sprint(err) != fmt.Sprint(directErr) {
			t.Errorf("body %q: got (%v, %d, %v), want (%v, %d, %v)", body, got, count, err, want, len(items), directErr)
		}
	}
}
