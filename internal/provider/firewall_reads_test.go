package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestFirewallReadIndependentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		c := networkTestClient(func(w http.ResponseWriter, req *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			fmt.Fprint(w, `{"rules":[{"rule_id":"ok"}]}`)
		})
		r := &firewallRuleResource{client: c}
		read := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() {
				rules, err := c.firewallRules.get(ctx, "group", r.group)
				if err == nil && (len(rules) != 1 || rules[0].RuleID != "ok") {
					err = fmt.Errorf("unexpected rules %v", rules)
				}
				done <- err
			}()
			synctest.Wait()
			return done
		}

		short, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		first := read(short)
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
				_, err := c.firewallPages.get(ctx, page, c.networkList)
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
		if _, err := c.firewallPages.get(t.Context(), page, c.networkList); err != nil || calls.Load() != 2 {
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
			fmt.Fprintf(w, `[{"vm_id":"%d"}]`, n)
		})
		const page = "/networking/firewall-groups/g/attachments?limit=100&skip=0"
		read := func() <-chan any {
			done := make(chan any, 1)
			go func() {
				items, err := c.firewallPages.get(t.Context(), page, c.networkList)
				if err != nil || len(items) != 1 {
					done <- fmt.Errorf("page=%v err=%v", items, err)
					return
				}
				done <- items[0]["vm_id"]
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
