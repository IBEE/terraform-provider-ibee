package provider

import (
	"context"
	"sync"
)

// firewallReads shares only overlapping, read-only refreshes. The key is
// the group ID for rules or the complete path (including skip) for a page.
// The decoded inventory is read-only and is never kept for a later refresh.
type firewallReads[T any] struct {
	mu      sync.Mutex
	writers int
	pending map[string]*firewallRead[T]
}

type firewallRead[T any] struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	value   T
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

func (r *firewallReads[T]) get(ctx context.Context, key string, load func(context.Context, string) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	r.mu.Lock()
	if r.writers != 0 {
		r.mu.Unlock()
		return load(ctx, key)
	}
	call := r.pending[key]
	if call == nil {
		if r.pending == nil {
			r.pending = make(map[string]*firewallRead[T])
		}
		// Each caller waits on its own deadline. Only the last caller to
		// leave cancels the shared request, including any retry backoff.
		shared, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &firewallRead[T]{done: make(chan struct{}), cancel: cancel}
		r.pending[key] = call
		go func() {
			defer cancel()
			call.value, call.err = load(shared, key)
			r.mu.Lock()
			if r.pending[key] == call {
				delete(r.pending, key)
			}
			close(call.done)
			r.mu.Unlock()
		}()
	}
	call.waiters++
	r.mu.Unlock()

	select {
	case <-call.done:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return call.value, call.err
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
		return zero, ctx.Err()
	}
}
