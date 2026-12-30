package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
)

// firewallReads shares only overlapping, read-only refreshes. The key is
// the group ID for rules or the complete path (including skip) for a page.
// Only successful lookups are shared. A sole reader owns the decoded
// inventory. Concurrent readers get private copies of their matched rows.
type firewallReads[T firewallRuleLookup | firewallPageLookup] struct {
	mu      sync.Mutex
	writers int
	pending map[string]*firewallRead[T]
}

type firewallRead[T any] struct {
	client  Client
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	shared  bool
	lookup  T
	err     error
}

func (r *firewallReads[T]) beginWrite() {
	r.mu.Lock()
	r.writers++
	r.pending = nil // Existing readers can finish, but nobody else can join them.
	r.mu.Unlock()
}

func (r *firewallReads[T]) endWrite() {
	r.mu.Lock()
	r.writers--
	r.mu.Unlock()
}

func (r *firewallReads[T]) get(ctx context.Context, key string, c *Client, load func(*Client, context.Context, string) (T, error)) (lookup T, shared bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	r.mu.Lock()
	if r.writers != 0 {
		r.mu.Unlock()
		lookup, err = load(c, ctx, key)
		return lookup, false, err
	}
	call := r.pending[key]
	first := call == nil || call.client.clientSettings != c.clientSettings
	if first {
		if r.pending == nil {
			r.pending = make(map[string]*firewallRead[T])
		}
		// Each caller waits on its own deadline. Only the last caller to
		// leave cancels the shared request, including any retry backoff.
		// Authentication comes from the client. Never attach the first
		// caller's private context values to other readers' work.
		requestCtx, cancel := context.WithCancel(context.Background())
		call = &firewallRead[T]{
			client: Client{clientSettings: c.clientSettings},
			done:   make(chan struct{}),
			cancel: cancel,
		}
		r.pending[key] = call
		go func() {
			defer cancel()
			call.lookup, call.err = load(&call.client, requestCtx, key)
			r.mu.Lock()
			if r.pending[key] == call {
				delete(r.pending, key)
			}
			// No new reader can join after removal. Publish ownership
			// before waking readers, independently of later cancellations.
			call.shared = call.waiters > 1
			close(call.done)
			r.mu.Unlock()
		}()
	}
	call.waiters++
	r.mu.Unlock()

	select {
	case <-call.done:
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if call.err != nil && !first {
			// A failed GET (especially a 404) only describes the initiating
			// read. Other callers get their own normal attempt and retry
			// budget. Bypass coalescing and retain the settings they joined.
			lookup, err = load(&call.client, ctx, key)
			return lookup, false, err
		}
		return call.lookup, call.shared, call.err
	case <-ctx.Done():
		r.mu.Lock()
		call.waiters--
		if call.waiters == 0 {
			if r.pending[key] == call {
				delete(r.pending, key)
			}
			call.cancel()
		}
		r.mu.Unlock()
		return nil, false, ctx.Err()
	}
}

type firewallRuleLookup func(id string) *firewallRuleAPI
type firewallPageLookup func(vm string, shared bool) (map[string]any, int)

func (c *Client) readFirewallRule(ctx context.Context, group, id string) (*firewallRuleAPI, error) {
	find, _, err := c.firewallRules.get(ctx, group, c, (*Client).loadFirewallRules)
	if err != nil {
		return nil, err
	}
	return find(id), nil
}

func (c *Client) loadFirewallRules(ctx context.Context, group string) (firewallRuleLookup, error) {
	rules, err := (&firewallRuleResource{client: c}).group(ctx, group)
	if err != nil {
		return nil, err
	}
	return func(id string) *firewallRuleAPI {
		for i := range rules {
			if rules[i].RuleID == id {
				rule := rules[i]
				rule.PortStart = copyFirewallField(rule.PortStart)
				rule.PortEnd = copyFirewallField(rule.PortEnd)
				rule.Priority = copyFirewallField(rule.Priority)
				rule.Description = copyFirewallField(rule.Description)
				rule.RemoteTargets = slices.Clone(rule.RemoteTargets)
				return &rule
			}
		}
		return nil
	}, nil
}

func copyFirewallField[T any](v *T) *T {
	if v == nil {
		return nil
	}
	return new(*v)
}

func (c *Client) readFirewallAttachment(ctx context.Context, path, vm string) (map[string]any, int, error) {
	find, shared, err := c.firewallPages.get(ctx, path, c, (*Client).loadFirewallPage)
	if err != nil {
		return nil, 0, err
	}
	item, count := find(vm, shared)
	return item, count, nil
}

func (c *Client) loadFirewallPage(ctx context.Context, path string) (firewallPageLookup, error) {
	// Decode the page once. Keep the same list shape diagnostic as
	// networkList, without first copying the body into a RawMessage.
	var items []map[string]any
	if err := c.do(ctx, http.MethodGet, path, nil, &items); err != nil {
		if shape, ok := errors.Unwrap(err).(*json.UnmarshalTypeError); ok {
			return nil, fmt.Errorf("invalid list response: %w", shape)
		}
		return nil, err
	}
	return func(vm string, shared bool) (map[string]any, int) {
		for _, item := range items {
			if item["vm_id"] == vm {
				if shared {
					item = copyFirewallJSON(item).(map[string]any)
				}
				return item, len(items)
			}
		}
		return nil, len(items)
	}, nil
}

// Attachment responses may contain nested objects and arrays in extra fields.
func copyFirewallJSON(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = copyFirewallJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = copyFirewallJSON(item)
		}
		return out
	default:
		return value
	}
}
