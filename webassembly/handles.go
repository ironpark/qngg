package webassembly

import (
	"errors"
	"runtime"
	"weak"

	"github.com/ironpark/qngg"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

type moduleHandle struct {
	env  *Env
	mod  *wasmtime.Module
	meta moduleMeta
}

type memoryHandle struct {
	env      *Env
	id       uint32
	mem      *wasmtime.Memory
	exported bool
}

type tableHandle struct {
	env      *Env
	id       uint32
	table    *wasmtime.Table
	elemKind valKind
}

type globalHandle struct {
	env     *Env
	id      uint32
	global  *wasmtime.Global
	valKind valKind
	mutable bool
}

type funcHandle struct {
	env         *Env
	id          uint32
	fn          *wasmtime.Func
	paramKinds  []valKind
	resultKinds []valKind
	hasV128     bool
	pureNumeric bool
	funcName    string
}

type instanceHandle struct {
	env  *Env
	inst *wasmtime.Instance
}

// externToken is passed to wasmtime.ValExternref so runtime.AddCleanup notifies
// Env when Wasmtime GC finalizes the externref, allowing JS to delete the entry
// from its externMap without leaking.
type externToken struct {
	slotID uint32
}

type externCleanupArg struct {
	env    weak.Pointer[Env]
	slotID uint32
}

func (e *Env) newExternToken(slotID uint32) *externToken {
	tok := &externToken{slotID: slotID}
	arg := externCleanupArg{
		env:    weak.Make(e),
		slotID: slotID,
	}
	runtime.AddCleanup(tok, func(a externCleanupArg) {
		if env := a.env.Value(); env != nil {
			env.enqueueFreedExternSlot(a.slotID)
		}
	}, arg)

	e.externAllocCount++

	return tok
}

func (e *Env) enqueueFreedExternSlot(slotID uint32) {
	e.freedExternMu.Lock()
	e.freedExternSlots = append(e.freedExternSlots, slotID)
	e.freedExternMu.Unlock()
}

func (e *Env) drainFreedExternSlots() []uint32 {
	e.freedExternMu.Lock()
	defer e.freedExternMu.Unlock()

	if len(e.freedExternSlots) == 0 {
		return nil
	}

	out := e.freedExternSlots
	e.freedExternSlots = nil

	return out
}

func (e *Env) maybeGCExterns() {
	if e.guestCallDepth == 0 && e.externAllocCount >= externGCTrigger && e.store != nil {
		e.externAllocCount = 0
		e.store.GC()
	}
}

func (e *Env) allocEntityID() uint32 {
	e.nextEntityID++

	return e.nextEntityID
}

func (e *Env) funcEntityID(f *wasmtime.Func) uint32 {
	if id, ok := e.funcIDs[*f]; ok {
		return id
	}

	id := e.allocEntityID()
	e.funcIDs[*f] = id

	return id
}

func (e *Env) memEntityID(m *wasmtime.Memory) uint32 {
	if id, ok := e.memIDs[*m]; ok {
		return id
	}

	id := e.allocEntityID()
	e.memIDs[*m] = id

	return id
}

func (e *Env) tableEntityID(t *wasmtime.Table) uint32 {
	if id, ok := e.tableIDs[*t]; ok {
		return id
	}

	id := e.allocEntityID()
	e.tableIDs[*t] = id

	return id
}

func (e *Env) globalEntityID(g *wasmtime.Global) uint32 {
	if id, ok := e.globalIDs[*g]; ok {
		return id
	}

	id := e.allocEntityID()
	e.globalIDs[*g] = id

	return id
}

// trackModule sweeps collected modules, enforces WithMaxCompiledModules, and
// registers mod via weak.Pointer so Env.Close() releases live modules eagerly.
func (e *Env) trackModule(mod *wasmtime.Module) error {
	live := e.modules[:0]
	for _, wp := range e.modules {
		if wp.Value() != nil {
			live = append(live, wp)
		}
	}

	e.modules = live

	if len(e.modules) >= e.cfg.maxCompiledModules {
		return errors.New("compiled module limit exceeded")
	}

	e.modules = append(e.modules, weak.Make(mod))

	return nil
}

func unwrapHandle[T any](v *qngg.Value) (T, bool) {
	var zero T
	if v == nil || !v.IsProxyValue() {
		return zero, false
	}

	raw, err := v.Export()
	if err != nil {
		return zero, false
	}

	h, ok := raw.(T)

	return h, ok
}
