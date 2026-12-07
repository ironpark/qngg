package qjsbc

// Minimum wire sizes of module records.
const (
	minExportWire = 3 // type, var_idx, export_name
	minImportWire = 3 // var_idx, import_name, req_module_idx
)

// readModule decodes a BC_TAG_MODULE root (its tag has been read): the
// module header (JS_WriteModule) followed by the module body function.
func (r *reader) readModule() error {
	if err := r.enter(); err != nil {
		return err
	}
	defer r.leave()

	m := &ModuleInfo{}

	var err error
	if m.Name, err = r.atom("module name"); err != nil {
		return err
	}

	if err := r.readReqModules(m); err != nil {
		return err
	}

	if err := r.readExports(m); err != nil {
		return err
	}

	if err := r.readStarExports(m); err != nil {
		return err
	}

	if err := r.readImports(m); err != nil {
		return err
	}

	start := r.pos

	tla, err := r.u8("has_tla")
	if err != nil {
		return err
	}

	if tla > 1 {
		return r.errAt(start, ErrMalformed, "has_tla %d is not 0 or 1", tla)
	}

	m.HasTLA = tla == 1
	start = r.pos

	tag, err := r.u8("module function tag")
	if err != nil {
		return err
	}

	if tag != bcTagFunctionBytecode {
		return r.errAt(start, ErrMalformed, "module function has tag %d, want function bytecode", tag)
	}

	root, err := r.readFunction(nil, scopeModule)
	if err != nil {
		return err
	}

	if err := r.checkModuleVarIdx(m, root); err != nil {
		return err
	}

	r.file.IsModule = true
	r.file.Module = m
	r.file.Root = root

	return nil
}

// moduleCount reads a module table length, charging it to MaxObjects.
func (r *reader) moduleCount(minWire int, what string) (int, error) {
	n, err := r.count(minWire, r.objectBudget(), what)
	if err != nil {
		return 0, err
	}

	return n, r.addObjects(n)
}

// reqModuleIdx reads a req_module_idx and checks it against m.ReqModules.
func (r *reader) reqModuleIdx(m *ModuleInfo) (int, error) {
	start := r.pos

	idx, err := r.lebNonNeg("req_module_idx")
	if err != nil {
		return 0, err
	}

	if idx >= len(m.ReqModules) {
		return 0, r.errAt(start, ErrMalformed, "req_module_idx %d not below %d", idx, len(m.ReqModules))
	}

	return idx, nil
}

func (r *reader) readReqModules(m *ModuleInfo) error {
	n, err := r.moduleCount(1, "req_module_entries_count")
	if err != nil || n == 0 {
		return err
	}

	m.ReqModules = make([]AtomID, n)
	for i := range m.ReqModules {
		if m.ReqModules[i], err = r.atom("required module name"); err != nil {
			return err
		}
	}

	return nil
}

func (r *reader) readExports(m *ModuleInfo) error {
	n, err := r.moduleCount(minExportWire, "export_entries_count")
	if err != nil || n == 0 {
		return err
	}

	m.Exports = make([]Export, n)

	for i := range m.Exports {
		e := &m.Exports[i]
		start := r.pos

		typ, err := r.u8("export type")
		if err != nil {
			return err
		}

		switch ExportType(typ) {
		case ExportLocal:
			if e.VarIdx, err = r.lebNonNeg("export var_idx"); err != nil {
				return err
			}
		case ExportIndirect:
			if e.ReqModuleIdx, err = r.reqModuleIdx(m); err != nil {
				return err
			}

			if e.LocalName, err = r.atom("export local name"); err != nil {
				return err
			}
		default:
			return r.errAt(start, ErrMalformed, "invalid export type %d", typ)
		}

		e.Type = ExportType(typ)

		if e.Name, err = r.atom("export name"); err != nil {
			return err
		}
	}

	return nil
}

func (r *reader) readStarExports(m *ModuleInfo) error {
	n, err := r.moduleCount(1, "star_export_entries_count")
	if err != nil || n == 0 {
		return err
	}

	m.StarExports = make([]int, n)
	for i := range m.StarExports {
		if m.StarExports[i], err = r.reqModuleIdx(m); err != nil {
			return err
		}
	}

	return nil
}

func (r *reader) readImports(m *ModuleInfo) error {
	n, err := r.moduleCount(minImportWire, "import_entries_count")
	if err != nil || n == 0 {
		return err
	}

	m.Imports = make([]Import, n)

	for i := range m.Imports {
		im := &m.Imports[i]

		if im.VarIdx, err = r.lebNonNeg("import var_idx"); err != nil {
			return err
		}

		if im.Name, err = r.atom("import name"); err != nil {
			return err
		}

		if im.ReqModuleIdx, err = r.reqModuleIdx(m); err != nil {
			return err
		}
	}

	return nil
}

// checkModuleVarIdx validates the var_idx of local exports and imports,
// which index the module body's closure variables (not its VarDefs).
func (r *reader) checkModuleVarIdx(m *ModuleInfo, root *Func) error {
	for i, e := range m.Exports {
		if e.Type == ExportLocal && e.VarIdx >= len(root.ClosureVars) {
			return r.malformed("export %d var_idx %d not below the %d module closure variables",
				i, e.VarIdx, len(root.ClosureVars))
		}
	}

	for i, im := range m.Imports {
		if im.VarIdx >= len(root.ClosureVars) {
			return r.malformed("import %d var_idx %d not below the %d module closure variables",
				i, im.VarIdx, len(root.ClosureVars))
		}
	}

	return nil
}
