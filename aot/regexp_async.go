package aot

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/regexpjit"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// Background RegExp JIT compilation.
//
// QuickJS asks the host to compile a pattern once it ran Threshold times and
// installs the returned table slot for good: a zero return marks the pattern
// as never-JIT. So that a cold pattern does not block the JS thread on
// Cranelift, a miss installs a stand-in function (regexpjit.PendingExport) in
// a fresh slot. The stand-in returns the JIT fallback code, which makes
// QuickJS run the pattern on lre_exec exactly as before, and every
// regexpjit.PendingPollInterval executions it calls the qngg.regexp_poll
// import. Compilation runs on a process-wide pool of goroutines that never
// touch a Store; the poll import (and the next compile request) install
// finished code on the JS goroutine by replacing the stand-in in the same
// slot, which QuickJS calls from then on.

// regexpCompileWorkers bounds concurrent background RegExp compilations in
// the process.
var regexpCompileWorkers = make(chan struct{}, max(1, min(4, runtime.GOMAXPROCS(0)/2)))

// regexpJob is one compilation of a RegExp bytecode, shared by every runtime
// that misses the same module while it runs.
type regexpJob struct {
	k      sharedRegExpKey
	bc     []byte
	opts   regexpjit.CompileOptions
	owner  *regexpManager // runtime that started the job (for stats)
	cache  Cache          // persistent cache of that runtime, or nil
	prefix []byte         // its persistent key prefix
	done   chan struct{}

	// Written before done is closed.
	loaded   bool // the module came from the persistent cache
	declined bool // regexpjit does not support the bytecode
	failed   bool // Cranelift rejected the module

	mu       sync.Mutex
	finished bool
	waiters  []*regexpWaker
}

// regexpWaker tells a runtime that one of its pending jobs finished.
type regexpWaker struct{ ready atomic.Bool }

// addWaiter wakes w when the job finishes (immediately if it has).
func (j *regexpJob) addWaiter(w *regexpWaker) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.finished {
		w.ready.Store(true)

		return
	}

	j.waiters = append(j.waiters, w)
}

// startJob returns the running job for (eng, key), or registers a new one
// that the caller must run with run (created is then true).
func (c *regexpModuleCache) startJob(
	eng *wasmtime.Engine, key regexpModKey, bc []byte, opts regexpjit.CompileOptions, m *regexpManager,
) (job *regexpJob, created bool) {
	k := sharedRegExpKey{eng: eng, key: key}

	c.mu.Lock()
	defer c.mu.Unlock()

	if j := c.jobs[k]; j != nil {
		return j, false
	}

	j := &regexpJob{
		k:      k,
		bc:     bc,
		opts:   opts,
		owner:  m,
		cache:  m.cache,
		prefix: m.persistPrefix,
		done:   make(chan struct{}),
	}
	c.jobs[k] = j

	return j, true
}

// run loads the job's module from the starting runtime's persistent cache or
// compiles it (and stores it there), adds it to the process-wide cache, and
// wakes the waiters. It never touches a Store, so it may run on any
// goroutine.
func (c *regexpModuleCache) run(j *regexpJob) {
	defer c.finish(j)

	if c.load(j) {
		return
	}

	wasm, err := regexpjit.CompileWithOptions(j.bc, j.opts)
	if err != nil {
		c.markDeclined(j.k.key)
		persistRegExpDecline(j.cache, j.prefix, j.k.key)

		j.declined = true

		return
	}

	mod, err := wasmtime.NewModule(j.k.eng, wasm)
	if err != nil {
		j.failed = true

		return
	}

	e := c.add(j.k.eng, j.k.key, mod, estimateRegExpModuleSize(wasm))
	persistRegExpModule(j.cache, j.prefix, e)
	c.release(e)
}

// runBackground runs j on the process-wide compile pool.
func (c *regexpModuleCache) runBackground(j *regexpJob) {
	go func() {
		regexpCompileWorkers <- struct{}{}
		defer func() { <-regexpCompileWorkers }()

		c.run(j)
	}()
}

func (c *regexpModuleCache) finish(j *regexpJob) {
	c.mu.Lock()
	if c.jobs[j.k] == j {
		delete(c.jobs, j.k)
	}
	c.mu.Unlock()

	j.mu.Lock()
	j.finished = true
	waiters := j.waiters
	j.waiters = nil
	j.mu.Unlock()

	close(j.done)

	for _, w := range waiters {
		w.ready.Store(true)
	}
}

// FlushRegExpJIT blocks until every background RegExp JIT compilation in the
// process has finished, including those started while it waits, and its code
// was stored in the persistent Cache of the runtime that started it. Runtimes
// install finished code by themselves; call FlushRegExpJIT before a
// short-lived process exits so that the next process loads the patterns it
// compiled from the Cache instead of compiling them again. It returns
// an error wrapping ctx.Err() if ctx is done first.
func FlushRegExpJIT(ctx context.Context) error {
	return sharedRegExpModules.flush(ctx)
}

func (c *regexpModuleCache) flush(ctx context.Context) error {
	for {
		c.mu.Lock()

		var job *regexpJob
		for _, j := range c.jobs {
			job = j

			break
		}

		c.mu.Unlock()

		if job == nil {
			return nil
		}

		select {
		case <-job.done:
		case <-ctx.Done():
			return fmt.Errorf("aot: flush regexp jit: %w", ctx.Err())
		}
	}
}

// regexpStubs holds, per engine, the compiled module providing the pending
// and fallback stand-ins.
var regexpStubs struct {
	mu   sync.Mutex
	mods map[*wasmtime.Engine]*wasmtime.Module
}

func regexpStubModule(eng *wasmtime.Engine) (*wasmtime.Module, error) {
	regexpStubs.mu.Lock()
	defer regexpStubs.mu.Unlock()

	if mod := regexpStubs.mods[eng]; mod != nil {
		return mod, nil
	}

	mod, err := wasmtime.NewModule(eng, regexpjit.PendingModule(aotbridge.RegExpPollModule, aotbridge.RegExpPollFunc))
	if err != nil {
		return nil, fmt.Errorf("aot: compile regexp stand-ins: %w", err)
	}

	if regexpStubs.mods == nil {
		regexpStubs.mods = make(map[*wasmtime.Engine]*wasmtime.Module)
	}

	regexpStubs.mods[eng] = mod

	return mod, nil
}

// ensureStubs instantiates the stand-in functions in the runtime's store.
func (m *regexpManager) ensureStubs() bool {
	if m.stubPending != nil {
		return true
	}

	mod, err := regexpStubModule(m.host.Engine())
	if err != nil {
		return false
	}

	inst, err := m.host.Instantiate(mod)
	if err != nil {
		return false
	}

	st := m.host.Store()
	pending := inst.GetFunc(st, regexpjit.PendingExport)
	fallback := inst.GetFunc(st, regexpjit.FallbackExport)

	if pending == nil || fallback == nil {
		return false
	}

	m.stubPending, m.stubFallback = pending, fallback

	return true
}

// compileMiss handles a pattern found in no cache. In synchronous mode it
// waits for the compilation and installs the result; otherwise it installs
// the pending stand-in and leaves the compilation to the background.
func (m *regexpManager) compileMiss(
	key string, bc []byte, modKey regexpModKey, opts regexpjit.CompileOptions,
) (uint32, uint32) {
	eng := m.host.Engine()

	job, created := sharedRegExpModules.startJob(eng, modKey, bc, opts, m)

	if m.sync || !m.ensureStubs() {
		if created {
			sharedRegExpModules.run(job)
		}

		<-job.done

		return m.installFinished(key, job)
	}

	if created {
		sharedRegExpModules.runBackground(job)
	}

	slot, evictedSlot, entry := m.installFunc(key, m.stubPending, nil)
	if entry == nil {
		return slot, evictedSlot
	}

	entry.job = job
	m.pending[entry] = struct{}{}
	m.stats.PendingCompiles = len(m.pending)
	job.addWaiter(m.waker)

	return slot, evictedSlot
}

// installFinished installs the result of a finished job for a pattern that
// has no slot yet.
func (m *regexpManager) installFinished(key string, job *regexpJob) (uint32, uint32) {
	if job.declined || job.failed {
		if job.declined {
			m.decline(key)
		}

		return 0, 0
	}

	shared := sharedRegExpModules.acquire(job.k.eng, job.k.key)
	if shared == nil {
		// Evicted from the process-wide cache already; QuickJS asks again.
		return 0, 0
	}

	m.countJob(job)

	return m.install(key, shared)
}

// countJob accounts for a successful job whose module this runtime installs.
func (m *regexpManager) countJob(job *regexpJob) {
	switch {
	case job.owner != m:
		m.stats.SharedModuleHits++
	case job.loaded:
		m.stats.PersistentCacheHits++
	default:
		m.stats.NativeCompiles++
	}
}

// installReady replaces the stand-ins of pending patterns whose compilation
// finished with their code. It runs on the JS goroutine, from the poll import
// or a compile request.
func (m *regexpManager) installReady() {
	if len(m.pending) == 0 || !m.waker.ready.Swap(false) || m.host.Table().Generation() != m.gen {
		return
	}

	for e := range m.pending {
		select {
		case <-e.job.done:
		default:
			continue
		}

		m.completePending(e)
	}

	m.stats.PendingCompiles = len(m.pending)
}

func (m *regexpManager) completePending(e *regexpEntry) {
	job := e.job
	e.job = nil
	delete(m.pending, e)

	if job.declined || job.failed {
		if job.declined {
			m.decline(e.key)
		}

		// Keep the slot (QuickJS caches it) but stop polling.
		_ = m.host.Table().SetFunc(e.slot, m.stubFallback, m.gen)

		return
	}

	eng := m.host.Engine()

	shared := sharedRegExpModules.acquire(eng, job.k.key)
	if shared == nil {
		// Evicted before this runtime installed it: compile again.
		next, created := sharedRegExpModules.startJob(eng, job.k.key, job.bc, job.opts, m)
		if created {
			sharedRegExpModules.runBackground(next)
		}

		e.job = next
		m.pending[e] = struct{}{}
		next.addWaiter(m.waker)

		return
	}

	fn := m.execFunc(shared)
	if fn == nil || m.host.Table().SetFunc(e.slot, fn, m.gen) != nil {
		sharedRegExpModules.release(shared)

		_ = m.host.Table().SetFunc(e.slot, m.stubFallback, m.gen)

		return
	}

	e.shared = shared
	m.stats.CompiledPatterns++
	m.countJob(job)
}
