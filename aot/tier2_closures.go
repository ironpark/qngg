package aot

import "github.com/ironpark/qngg/aot/internal/qjsbc"

// Static closures for Tier 2 (unit.Options.StaticClosures).
//
// A function declaration nested in another function, such as the helpers of
// Octane NavierStokes' FluidField, is a local of its parent assigned once by
// `fclosure k; put_loc L` at the start of the parent's body, before any code
// can run. When nothing else ever writes L (no other store, no reference
// object, no eval or with anywhere in the file, no closure assigning it), every
// closure reading L through a closure variable observes that function, and a
// call through it is a direct call.

// varKey identifies a variable of some function: a local or an argument.
type varKey struct {
	fn    *qjsbc.Func
	arg   bool
	index int
}

// tier2ClosureInfo returns unit.Options.StaticClosures and CaptureKeys for
// file.
func tier2ClosureInfo(file *qjsbc.File) (map[*qjsbc.Func]map[int]*qjsbc.Func, map[*qjsbc.Func][]uint64) {
	funcs := file.Funcs()
	keys, vars := closureVarKeys(funcs)

	if fileUsesDynamicScope(funcs) {
		return nil, keys
	}

	// Locals of each function assigned exactly once by a prologue
	// fclosure; put_loc pair, and never written otherwise.
	statics := make(map[varKey]*qjsbc.Func)

	for _, fn := range funcs {
		for l, g := range prologueClosures(fn) {
			statics[varKey{fn: fn, index: l}] = g
		}
	}

	// Closures may not assign them.
	for _, fn := range funcs {
		for i := range fn.Insts {
			in := &fn.Insts[i]

			switch in.Op {
			case qjsbc.OpPutVarRef, qjsbc.OpSetVarRef, qjsbc.OpPutVarRefCheck,
				qjsbc.OpPutVarRefCheckInit, qjsbc.OpMakeVarRefRef:
				if idx := int(in.A); idx >= 0 && idx < len(vars[fn]) {
					delete(statics, vars[fn][idx])
				}
			}
		}
	}

	if len(statics) == 0 {
		return nil, keys
	}

	out := make(map[*qjsbc.Func]map[int]*qjsbc.Func)

	for _, fn := range funcs {
		for i, k := range vars[fn] {
			g, ok := statics[k]
			if !ok || k.fn == nil {
				continue
			}

			if out[fn] == nil {
				out[fn] = make(map[int]*qjsbc.Func)
			}

			out[fn][i] = g
		}
	}

	return out, keys
}

// closureVarKeys resolves every closure variable of funcs to the variable
// it names (vars, zero when unknown) and gives each such variable a
// distinct non-zero identity (keys).
func closureVarKeys(funcs []*qjsbc.Func) (map[*qjsbc.Func][]uint64, map[*qjsbc.Func][]varKey) {
	parent := make(map[*qjsbc.Func]*qjsbc.Func, len(funcs))

	for _, fn := range funcs {
		for i := range fn.CPool {
			if c := fn.CPool[i]; c.Kind == qjsbc.ConstFunc && c.Func != nil {
				if _, ok := parent[c.Func]; !ok {
					parent[c.Func] = fn
				}
			}
		}
	}

	var resolve func(fn *qjsbc.Func, idx int, depth int) (varKey, bool)

	resolve = func(fn *qjsbc.Func, idx int, depth int) (varKey, bool) {
		p := parent[fn]
		if p == nil || idx < 0 || idx >= len(fn.ClosureVars) || depth > 64 {
			return varKey{}, false
		}

		cv := fn.ClosureVars[idx]

		switch cv.Type {
		case qjsbc.ClosureLocal:
			return varKey{fn: p, index: cv.VarIdx}, true
		case qjsbc.ClosureArg:
			return varKey{fn: p, arg: true, index: cv.VarIdx}, true
		case qjsbc.ClosureRef:
			return resolve(p, cv.VarIdx, depth+1)
		default:
			return varKey{}, false
		}
	}

	ids := make(map[varKey]uint64)
	keys := make(map[*qjsbc.Func][]uint64, len(funcs))
	vars := make(map[*qjsbc.Func][]varKey, len(funcs))

	for _, fn := range funcs {
		ks := make([]uint64, len(fn.ClosureVars))
		vs := make([]varKey, len(fn.ClosureVars))

		for i := range fn.ClosureVars {
			k, ok := resolve(fn, i, 0)
			if !ok {
				continue
			}

			id, seen := ids[k]
			if !seen {
				id = uint64(len(ids) + 1)
				ids[k] = id
			}

			ks[i] = id
			vs[i] = k
		}

		keys[fn] = ks
		vars[fn] = vs
	}

	return keys, vars
}

// fileUsesDynamicScope reports eval or with anywhere: either can assign any
// variable in scope.
func fileUsesDynamicScope(funcs []*qjsbc.Func) bool {
	for _, fn := range funcs {
		for i := range fn.Insts {
			switch fn.Insts[i].Op {
			case qjsbc.OpEval, qjsbc.OpApplyEval,
				qjsbc.OpWithGetVar, qjsbc.OpWithPutVar, qjsbc.OpWithDeleteVar,
				qjsbc.OpWithMakeRef, qjsbc.OpWithGetRef, qjsbc.OpWithGetRefUndef:
				return true
			}
		}
	}

	return false
}

// prologueClosures returns the locals of fn assigned a function by a
// `fclosure k; put_loc L` pair in the prologue of fn (before anything that
// can run code or branch) and not written by any other instruction of fn.
func prologueClosures(fn *qjsbc.Func) map[int]*qjsbc.Func {
	defs := make(map[int]*qjsbc.Func)
	defAt := make(map[int]int)

prologue:
	for i := 0; i < len(fn.Insts); i++ {
		in := &fn.Insts[i]

		switch in.Op {
		case qjsbc.OpPushThis, qjsbc.OpSpecialObject, qjsbc.OpSetLocUninitialized:
		case qjsbc.OpPutLoc:
			// put_loc of a value pushed by the prologue (this, special
			// objects): not a static function.
		case qjsbc.OpFclosure:
			if i+1 >= len(fn.Insts) || fn.Insts[i+1].Op != qjsbc.OpPutLoc {
				break prologue
			}

			c := fn.CPool[in.A]
			if c.Kind != qjsbc.ConstFunc || c.Func == nil {
				break prologue
			}

			l := int(fn.Insts[i+1].A)
			if _, dup := defs[l]; dup {
				defs[l] = nil
			} else {
				defs[l] = c.Func
				defAt[l] = i + 1
			}

			i++
		default:
			break prologue
		}

		if in.Target >= 0 {
			break
		}
	}

	for i := range fn.Insts {
		in := &fn.Insts[i]

		switch in.Op {
		case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
			qjsbc.OpSetLocUninitialized, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
			qjsbc.OpCloseLoc:
			if at, ok := defAt[int(in.A)]; ok && at != i {
				defs[int(in.A)] = nil
			}
		case qjsbc.OpMakeLocRef, qjsbc.OpMakeArgRef, qjsbc.OpMakeVarRefRef,
			qjsbc.OpGetRefValue, qjsbc.OpPutRefValue:
			return nil
		}
	}

	for l, g := range defs {
		if g == nil {
			delete(defs, l)
		}
	}

	return defs
}
