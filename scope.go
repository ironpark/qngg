package qngg

import "slices"

// Scope automatically tracks and frees owned *Value instances created while it
// is active on a Runtime. Create one with Runtime.Scope (and defer s.Close())
// or run a callback inside Runtime.WithScope / Runtime.WithScopeAs.
//
// Scopes may be nested. Any owned *Value created while a Scope is on top of the
// runtime's scope stack belongs to that innermost Scope and is freed in reverse
// creation order when Close is called, unless it was already freed, handed over
// to JavaScript, or kept via Scope.Keep.
type Scope struct {
	rt     *Runtime
	vals   []*Value
	closed bool
}

// Scope pushes a new value scope onto the runtime. Every owned *Value created
// until s.Close() is called will be automatically freed when s.Close() runs,
// unless promoted out with s.Keep.
//
//	s := rt.Scope()
//	defer s.Close()
//
//	v, err := rt.Eval(ctx, "({ a: 1, b: 2 })")
//	// v and any values read from it are freed automatically on return.
func (r *Runtime) Scope() *Scope {
	s := &Scope{rt: r}
	r.scopes = append(r.scopes, s)

	return s
}

// WithScope runs fn inside a new Scope and closes the scope when fn returns.
func (r *Runtime) WithScope(fn func(s *Scope) error) error {
	s := r.Scope()
	defer s.Close()

	return fn(s)
}

// WithScopeAs runs fn inside a new Scope, closes the scope when fn returns, and
// returns fn's result. If T is *Value, call s.Keep(v) before returning it so it
// is not freed when the scope closes.
func (r *Runtime) WithScopeAs[T any](fn func(s *Scope) (T, error)) (T, error) {
	s := r.Scope()
	defer s.Close()

	return fn(s)
}

// Keep promotes v out of s so s.Close() will not free it. If s is nested inside
// an outer Scope, v is transferred to that outer Scope; otherwise ownership
// returns to the caller (who must eventually call v.Free()). Keep returns v for
// convenience (e.g. `return s.Keep(v), nil`).
func (s *Scope) Keep(v *Value) *Value {
	if s == nil || s.closed || v == nil || v.scope != s {
		return v
	}

	s.detachValue(v)

	parent := s.parent()
	if parent != nil {
		v.scope = parent
		parent.vals = append(parent.vals, v)
	}

	return v
}

// Close pops s (and any unclosed inner scopes above it) from the runtime and
// frees all remaining tracked values in reverse creation order. Close is
// idempotent.
func (s *Scope) Close() {
	if s == nil || s.closed {
		return
	}

	r := s.rt
	if r == nil {
		s.closed = true
		s.vals = nil

		return
	}

	// Find s in the runtime's scope stack and close any unclosed inner scopes
	// above it first so nested LIFO ordering is always preserved.
	idx := -1

	for i, cur := range slices.Backward(r.scopes) {
		if cur == s {
			idx = i

			break
		}
	}

	if idx >= 0 {
		for i := len(r.scopes) - 1; i > idx; i-- {
			r.scopes[i].closeSelf()
		}

		r.scopes = r.scopes[:idx]
	}

	s.closeSelf()
}

func (s *Scope) closeSelf() {
	if s.closed {
		return
	}

	s.closed = true

	vals := s.vals
	s.vals = nil

	for _, v := range slices.Backward(vals) {
		if v == nil || v.scope != s {
			continue
		}

		v.scope = nil
		if !v.freed && !v.borrowed {
			v.Free()
		}
	}
}

func (s *Scope) parent() *Scope {
	r := s.rt
	if r == nil {
		return nil
	}

	for i := len(r.scopes) - 1; i >= 1; i-- {
		if r.scopes[i] == s {
			return r.scopes[i-1]
		}
	}

	return nil
}

// detachValue clears v.scope and pops v from s.vals when it is the last entry
// (the common LIFO case for temporary internal values), avoiding unbounded
// slice growth inside loops within a long-lived Scope.
func (s *Scope) detachValue(v *Value) {
	v.scope = nil

	if n := len(s.vals); n > 0 && s.vals[n-1] == v {
		s.vals[n-1] = nil
		s.vals = s.vals[:n-1]
	}
}

func (r *Runtime) trackInScope(v *Value) {
	if n := len(r.scopes); n > 0 {
		top := r.scopes[n-1]
		v.scope = top
		top.vals = append(top.vals, v)
	}
}
