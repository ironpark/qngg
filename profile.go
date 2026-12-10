package qngg

import (
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	wasmtime "github.com/ironpark/wasmtime-pure-go"

	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/ironpark/qngg/internal/wasmnames"
)

// ErrProfilingDisabled is returned by Runtime.StartProfile on a runtime
// created without WithProfiling.
var ErrProfilingDisabled = errors.New("qngg: profiling is not enabled (use WithProfiling)")

// ProfileModule describes a WebAssembly module covered by a Profile.
type ProfileModule struct {
	// Name is the module's name in the profile: "qjs" for QuickJS, the
	// companion module's name (such as "libm"), or Kind#N for AOT modules,
	// numbered per kind in instantiation order.
	Name string
	// Kind is "qjs", "companion", or the kind of AOT code: "aot" (Tier 1),
	// "spec" (Tier 1.5), "tier2", "shared" or "regexp".
	Kind string
	// Funcs names the module's functions by defined function index (the N
	// of "<wasm function N>" in the profile), when known: AOT functions by
	// JavaScript function name and location. It is nil for qjs, whose names
	// ship separately (see package profile).
	Funcs map[uint32]string
}

// Profile is a sampling profile of a Runtime's WebAssembly being taken; see
// Runtime.StartProfile.
type Profile struct {
	rt       *Runtime
	gp       *wasmtime.GuestProfiler
	mods     []*profiledModule
	known    int // modules in the store when the profile started
	stop     chan struct{}
	done     sync.WaitGroup
	last     time.Time
	samples  int
	finished bool
}

// profileState records the modules instantiated in a profiling runtime's
// store and the profile being taken, if any.
type profileState struct {
	mods    []*profiledModule
	byMod   map[*wasmtime.Module]*profiledModule
	pending map[*wasmtime.Module]*profiledModule // compiled or described, not instantiated
	counts  map[string]int
	active  *Profile
}

type profiledModule struct {
	name    string
	kind    string
	mod     *wasmtime.Module
	exports map[uint32]string // defined function index -> compiler, export or debug name
	labels  func() map[string]string
	funcs   map[uint32]string // resolved symbols, nil until symbols is called
}

// StartProfile starts sampling the WebAssembly call stack of the runtime
// about every interval (1ms if interval <= 0) until Profile.Stop. The runtime
// must have been created with WithProfiling, and only one profile can be
// taken at a time.
//
// The profile covers the modules instantiated in the runtime's store when it
// starts: QuickJS and the AOT code compiled so far. Warm up first (run the
// workload until tier-up and speculation settle) so the hot code is covered.
// Frames of modules instantiated later are left out of the samples, which
// attributes their time to their nearest covered caller.
//
// Sampling bumps the epoch of the engine shared by runtimes using
// WithProfiling or InterruptStrict, so they briefly stop to check whether
// they must be interrupted at every interval as well.
func (r *Runtime) StartProfile(interval time.Duration) (*Profile, error) {
	if r == nil || r.closed {
		return nil, errors.New("qngg: runtime is closed")
	}

	ps := r.profiles
	if ps == nil {
		return nil, ErrProfilingDisabled
	}

	if ps.active != nil {
		return nil, errors.New("qngg: a profile is already being taken")
	}

	if interval <= 0 {
		interval = time.Millisecond
	}

	// A module closed by its owner (say, a closed aot binding) may still have
	// an instance in the store, but it can no longer be listed.
	var (
		mods    []wasmtime.GuestProfilerModule
		covered []*profiledModule
	)

	for _, m := range ps.mods {
		if moduleOpen(m.mod) {
			mods = append(mods, wasmtime.GuestProfilerModule{Name: m.name, Module: m.mod})
			covered = append(covered, m)
		}
	}

	p := &Profile{
		rt:    r,
		gp:    wasmtime.NewGuestProfiler(r.engine, "qngg", interval, mods),
		mods:  covered,
		known: len(ps.mods),
		stop:  make(chan struct{}),
		last:  time.Now(),
	}
	ps.active = p

	engine := r.engine

	p.done.Go(func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()

		for {
			select {
			case <-p.stop:
				return
			case <-tick.C:
				engine.IncrementEpoch()
			}
		}
	})

	return p, nil
}

// Stop ends the profile and returns it in the Firefox Profiler format
// (https://profiler.firefox.com). Functions without a name section appear as
// "<wasm function N>"; Modules names them. Call Stop on the runtime's
// goroutine, between calls into JavaScript.
func (p *Profile) Stop() ([]byte, error) {
	if p == nil || p.finished {
		return nil, errors.New("qngg: profile already stopped")
	}

	p.end()

	data, err := p.gp.Finish()
	if err != nil {
		return nil, fmt.Errorf("qngg: finish profile: %w", err)
	}

	return data, nil
}

// Samples returns the number of samples taken so far.
func (p *Profile) Samples() int { return p.samples }

// Modules describes the modules the profile covers, in the order given to the
// profiler. Call it on the runtime's goroutine.
func (p *Profile) Modules() []ProfileModule {
	out := make([]ProfileModule, len(p.mods))
	for i, m := range p.mods {
		out[i] = ProfileModule{Name: m.name, Kind: m.kind, Funcs: m.symbols()}
	}

	return out
}

// Uncovered returns how many modules of the runtime's store the profile does
// not cover: those instantiated after it started, and those already closed by
// their owner when it started. Their frames are missing from its samples.
func (p *Profile) Uncovered() int {
	n := p.known - len(p.mods)
	if ps := p.rt.profiles; ps != nil {
		n += len(ps.mods) - p.known
	}

	return n
}

// end stops sampling.
func (p *Profile) end() {
	p.finished = true
	close(p.stop)
	p.done.Wait()

	if ps := p.rt.profiles; ps != nil && ps.active == p {
		ps.active = nil
	}
}

// ProfileModuleCount returns how many modules have been instantiated in the
// runtime's store, or 0 without WithProfiling. A count that stops growing
// while a workload repeats tells that its AOT code has settled.
func (r *Runtime) ProfileModuleCount() int {
	if r == nil || r.profiles == nil {
		return 0
	}

	return len(r.profiles.mods)
}

// onEpoch is the epoch deadline callback of a profiling runtime: it samples
// the stack when a profile is being taken, then checks for interruption as
// interrupter.check does in strict mode.
func (r *Runtime) onEpoch() (uint64, error) {
	if p := r.profiles.active; p != nil {
		now := time.Now()
		p.gp.Sample(r.store, now.Sub(p.last))
		p.last = now
		p.samples++
	}

	if r.config.strictInterruption() {
		return r.interrupt.check()
	}

	return 1, nil
}

// moduleOpen reports whether mod has not been closed.
func moduleOpen(mod *wasmtime.Module) (open bool) {
	defer func() {
		if recover() != nil {
			open = false
		}
	}()

	_ = mod.Imports()

	return true
}

// close ends the profile being taken, if any, as the runtime closes.
func (ps *profileState) close() {
	if ps == nil || ps.active == nil {
		return
	}

	p := ps.active
	p.end()
	p.gp.Close()
}

// pendingFor returns the record of mod before it is instantiated, creating it.
func (ps *profileState) pendingFor(mod *wasmtime.Module) *profiledModule {
	if ps.pending == nil {
		ps.pending = map[*wasmtime.Module]*profiledModule{}
	}

	m := ps.pending[mod]
	if m == nil {
		m = &profiledModule{mod: mod}
		ps.pending[mod] = m
	}

	return m
}

// compiled records the export names of mod, compiled from wasm.
func (ps *profileState) compiled(mod *wasmtime.Module, wasm []byte) {
	if ps == nil || mod == nil {
		return
	}

	if names, _, err := wasmnames.Funcs(wasm); err == nil {
		ps.pendingFor(mod).exports = names
	}
}

// describe records what mod holds before it is instantiated.
func (ps *profileState) describe(mod *wasmtime.Module, info aotbridge.ModuleInfo) {
	if ps == nil || mod == nil {
		return
	}

	m := ps.pendingFor(mod)
	m.kind = info.Kind
	m.labels = info.Labels

	if info.FuncNames != nil {
		m.exports = make(map[uint32]string, len(info.FuncNames))
		for i, name := range info.FuncNames {
			m.exports[uint32(i)] = name
		}
	} else if info.Wasm != nil && m.exports == nil {
		if names, _, err := wasmnames.Funcs(info.Wasm); err == nil {
			m.exports = names
		}
	}
}

// add records that mod was instantiated in the store. kind is used when the
// module was not described; "qjs" and companion names are used as is.
func (ps *profileState) add(mod *wasmtime.Module, kind string) {
	if ps == nil || mod == nil {
		return
	}

	if ps.byMod == nil {
		ps.byMod = map[*wasmtime.Module]*profiledModule{}
		ps.counts = map[string]int{}
	}

	if _, ok := ps.byMod[mod]; ok {
		return
	}

	m := ps.pending[mod]
	if m == nil {
		m = &profiledModule{mod: mod}
	}

	delete(ps.pending, mod)

	switch {
	case kind == "qjs":
		m.name, m.kind = kind, kind
	case kind != "aot":
		m.name, m.kind = kind, "companion"
	default:
		if m.kind == "" {
			m.kind = kind
		}

		ps.counts[m.kind]++
		m.name = m.kind + "#" + strconv.Itoa(ps.counts[m.kind])
	}

	ps.byMod[mod] = m
	ps.mods = append(ps.mods, m)
}

// symbols resolves the names of m's functions: the label of their export when
// known, otherwise the export name.
func (m *profiledModule) symbols() map[uint32]string {
	if m.funcs != nil || m.exports == nil {
		return m.funcs
	}

	var labels map[string]string
	if m.labels != nil {
		labels = m.labels()
	}

	m.funcs = maps.Clone(m.exports)

	for idx, export := range m.funcs {
		if label, ok := labels[export]; ok {
			m.funcs[idx] = label
		}
	}

	return m.funcs
}
