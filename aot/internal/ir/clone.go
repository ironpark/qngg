package ir

// CloneFunc returns a deep copy of f with every type t (parameters, result
// and values) replaced by retype(t), keeping IDs, indexes and structure.
// The copy shares nothing mutable with f.
func CloneFunc(f *Func, retype func(Type) Type) *Func {
	g := &Func{
		Name:      f.Name,
		Index:     f.Index,
		Params:    make([]Type, len(f.Params)),
		Result:    retype(f.Result),
		Blocks:    make([]*Block, len(f.Blocks)),
		NumValues: f.NumValues,
	}

	for i, t := range f.Params {
		g.Params[i] = retype(t)
	}

	blocks := make(map[*Block]*Block, len(f.Blocks))
	values := make(map[*Value]*Value, f.NumValues)

	for i, b := range f.Blocks {
		nb := &Block{ID: b.ID}
		g.Blocks[i] = nb
		blocks[b] = nb
	}

	copyValue := func(v *Value, nb *Block) *Value {
		nv := &Value{
			ID:    v.ID,
			Op:    v.Op,
			Type:  retype(v.Type),
			Block: nb,
			Num:   v.Num,
			Aux:   v.Aux,
			OOB:   v.OOB,
			PC:    v.PC,
		}
		values[v] = nv

		return nv
	}

	for i, b := range f.Blocks {
		nb := g.Blocks[i]

		nb.Phis = make([]*Value, len(b.Phis))
		for k, v := range b.Phis {
			nb.Phis[k] = copyValue(v, nb)
		}

		nb.Insts = make([]*Value, len(b.Insts))
		for k, v := range b.Insts {
			nb.Insts[k] = copyValue(v, nb)
		}
	}

	mapValues := func(vs []*Value) []*Value {
		if vs == nil {
			return nil
		}

		out := make([]*Value, len(vs))
		for k, v := range vs {
			if v != nil {
				out[k] = values[v]
			}
		}

		return out
	}

	mapBlocks := func(bs []*Block) []*Block {
		out := make([]*Block, len(bs))
		for k, b := range bs {
			out[k] = blocks[b]
		}

		return out
	}

	for i, b := range f.Blocks {
		nb := g.Blocks[i]

		for k, v := range b.Phis {
			nb.Phis[k].Args = mapValues(v.Args)
		}

		for k, v := range b.Insts {
			nb.Insts[k].Args = mapValues(v.Args)
		}

		nb.Preds = mapBlocks(b.Preds)
		nb.Succs = mapBlocks(b.Succs)
		nb.Term = Term{
			Kind:   b.Term.Kind,
			Callee: b.Term.Callee,
			Args:   mapValues(b.Term.Args),
			Bail:   b.Term.Bail,
			PC:     b.Term.PC,
		}

		if b.Term.Cond != nil {
			nb.Term.Cond = values[b.Term.Cond]
		}

		if b.Term.Value != nil {
			nb.Term.Value = values[b.Term.Value]
		}
	}

	return g
}
