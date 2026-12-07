package qngg

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// PoolOption configures a Pool.
type PoolOption func(*poolConfig)

type poolConfig struct {
	maxActive     int
	snapshotReset bool
}

// WithMaxActive limits how many runtimes a Pool may run concurrently. When
// the limit is reached, Do waits until a runtime is returned, its context is
// done, or the pool is closed. Zero or negative disables the limit.
func WithMaxActive(n int) PoolOption {
	return func(c *poolConfig) { c.maxActive = n }
}

// WithSnapshotReset resets each reused runtime in place from Config.Snapshot
// (and re-runs setup, if provided) before handing it to Do. This gives every
// Do call a clean, isolated JavaScript heap while still reusing Wasmtime
// stores and instances, including those of runtimes that were interrupted
// or trapped, which Runtime.Restore recovers. Requires Config.Snapshot to be
// set.
func WithSnapshotReset() PoolOption {
	return func(c *poolConfig) { c.snapshotReset = true }
}

// Pool runs JavaScript from several goroutines by handing each one a
// runtime of its own. Runtimes are created on demand and reused; up to size
// idle runtimes are kept.
type Pool struct {
	config        Config
	setup         func(*Runtime) error
	snapshotReset bool
	sem           chan struct{} // nil unless WithMaxActive was set
	done          chan struct{} // closed on Close

	mu     sync.Mutex
	idle   []*Runtime
	size   int
	closed bool
}

// NewPool returns a pool keeping up to size idle runtimes created with
// config. setup, if not nil, prepares each new runtime, for example by
// defining globals.
func NewPool(size int, config Config, setup func(*Runtime) error, opts ...PoolOption) (*Pool, error) {
	if size <= 0 {
		return nil, fmt.Errorf("pool size must be positive, got %d", size)
	}

	var cfg poolConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if cfg.snapshotReset && config.Snapshot == nil {
		return nil, errors.New("WithSnapshotReset requires Config.Snapshot to be set")
	}

	var sem chan struct{}
	if cfg.maxActive > 0 {
		sem = make(chan struct{}, cfg.maxActive)
	}

	return &Pool{
		config:        config,
		setup:         setup,
		snapshotReset: cfg.snapshotReset,
		sem:           sem,
		done:          make(chan struct{}),
		size:          size,
	}, nil
}

// Do runs fn with ctx and a runtime that no other goroutine uses until fn
// returns. Values created in fn must not be used after it returns. The
// runtime is returned to the pool unless fn panics or the runtime was
// closed, or was interrupted or trapped in a pool without
// WithSnapshotReset, in which case it is discarded. Globals fn defines
// stay in the runtime for later calls of Do: only what setup defines is
// guaranteed to be there.
func (p *Pool) Do(ctx context.Context, fn func(ctx context.Context, rt *Runtime) error) (err error) {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context done before the call: %w", context.Cause(ctx))
	}

	if p.sem != nil {
		if err := p.acquire(ctx); err != nil {
			return err
		}
		defer func() { <-p.sem }()
	}

	rt, err := p.get()
	if err != nil {
		return err
	}

	reuse := false
	defer func() { p.put(rt, reuse) }()

	err = fn(ctx, rt)
	reuse = true

	return err
}

// DoAs is like Do, returning a value of type T produced by fn.
func (p *Pool) DoAs[T any](ctx context.Context, fn func(ctx context.Context, rt *Runtime) (T, error)) (T, error) {
	var out T

	err := p.Do(ctx, func(ctx context.Context, rt *Runtime) error {
		var fnErr error

		out, fnErr = fn(ctx, rt)

		return fnErr
	})

	return out, err
}

// Close closes the idle runtimes. Runtimes in use are closed when their Do
// returns.
func (p *Pool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()

		return nil
	}

	idle := p.idle
	p.idle, p.closed = nil, true
	close(p.done)
	p.mu.Unlock()

	errs := make([]error, 0, len(idle))
	for _, rt := range idle {
		errs = append(errs, rt.Close())
	}

	return errors.Join(errs...)
}

func (p *Pool) acquire(ctx context.Context) error {
	// Fast check: don't block if already closed.
	select {
	case <-p.done:
		return ErrPoolClosed
	default:
	}

	select {
	case p.sem <- struct{}{}:
		return nil
	case <-p.done:
		return ErrPoolClosed
	case <-ctx.Done():
		return fmt.Errorf("context done waiting for pool: %w", context.Cause(ctx))
	}
}

func (p *Pool) get() (*Runtime, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()

		return nil, ErrPoolClosed
	}

	if n := len(p.idle); n > 0 {
		rt := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()

		if p.snapshotReset {
			if err := p.resetRuntime(rt); err != nil {
				_ = rt.Close()

				return nil, err
			}
		}

		return rt, nil
	}
	p.mu.Unlock()

	rt, err := New(p.config)
	if err != nil {
		return nil, fmt.Errorf("failed to create runtime: %w", err)
	}

	if p.setup != nil {
		if err := p.setup(rt); err != nil {
			_ = rt.Close()

			return nil, fmt.Errorf("pool setup failed: %w", err)
		}
	}

	return rt, nil
}

func (p *Pool) resetRuntime(rt *Runtime) error {
	if err := rt.Restore(p.config.Snapshot); err != nil {
		return fmt.Errorf("failed to reset runtime from snapshot: %w", err)
	}

	if p.setup != nil {
		if err := p.setup(rt); err != nil {
			return fmt.Errorf("pool setup failed: %w", err)
		}
	}

	return nil
}

func (p *Pool) put(rt *Runtime, reuse bool) {
	if reuse && (rt.interruptErr() == nil || p.snapshotReset && rt.recoverable()) {
		p.mu.Lock()
		if !p.closed && len(p.idle) < p.size {
			p.idle = append(p.idle, rt)
			p.mu.Unlock()

			return
		}
		p.mu.Unlock()
	}

	_ = rt.Close()
}
