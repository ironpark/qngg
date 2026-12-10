package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/qngg"
)

// Options configure Analyze and Symbolize.
type Options struct {
	// QJSSymbols names the functions of qjs.wasm (see ParseSymbols). Without
	// it they stay "<wasm function N>" and fall in CatUnsymbolized.
	QJSSymbols map[uint32]string
	// Rules categorize functions; nil selects DefaultRules.
	Rules []Rule
}

// FuncStat counts the samples of one function.
type FuncStat struct {
	Name     string // symbol, or "<wasm function N>" when unknown
	Module   string // module name in the profile, such as "qjs" or "aot#3"
	Kind     string // module kind (see qngg.ProfileModule), "" if unknown
	Category string
	Self     int // samples where the function is the innermost frame
	Total    int // samples where the function is on the stack
}

// CategoryStat counts the samples of one category.
type CategoryStat struct {
	Category string
	Self     int // samples whose innermost frame is in the category
	Total    int // samples with a frame of the category on the stack
}

// Report summarizes a profile.
type Report struct {
	// Samples is the number of samples; Empty of them have no frame of a
	// covered module (wasm outside the covered modules, or no wasm running).
	Samples int
	Empty   int
	// Funcs lists the functions by decreasing Self, then Total.
	Funcs []FuncStat
	// Categories lists the categories by decreasing Self.
	Categories []CategoryStat
	// JSFuncs attributes each sample to the innermost frame of AOT code
	// (kinds aot, spec, tier2, shared) other than the compiler's internal
	// helpers (named "$..."): Self counts the samples spent in a compiled
	// JavaScript function including the AOT helpers, runtime helpers,
	// builtins and allocator it calls, but not other compiled JavaScript
	// functions.
	// Samples without AOT code on the stack count as "(no AOT frame)".
	JSFuncs []FuncStat
}

// aotKinds are the module kinds holding compiled JavaScript functions.
var aotKinds = map[string]bool{"aot": true, "spec": true, "tier2": true, "shared": true}

// noAOTFrame names the JSFuncs entry of samples without AOT code.
const noAOTFrame = "(no AOT frame)"

// rawProfile is the part of the Firefox Profiler format that Analyze reads.
type rawProfile struct {
	Threads []rawThread `json:"threads"`
}

type rawThread struct {
	StringArray []string `json:"stringArray"`
	Samples     struct {
		Stack []*int `json:"stack"`
	} `json:"samples"`
	StackTable struct {
		Prefix []*int `json:"prefix"`
		Frame  []int  `json:"frame"`
	} `json:"stackTable"`
	FrameTable struct {
		Func []int `json:"func"`
	} `json:"frameTable"`
	FuncTable struct {
		Name     []int  `json:"name"`
		Resource []*int `json:"resource"`
	} `json:"funcTable"`
	ResourceTable struct {
		Name []int `json:"name"`
	} `json:"resourceTable"`
}

// funcInfo is a resolved entry of a thread's funcTable.
type funcInfo struct {
	name     string
	module   string
	kind     string
	category string
	jsFunc   bool // in a module of compiled JavaScript functions
}

// resolver names functions from the profile's modules and qjs symbols.
type resolver struct {
	mods  map[string]*qngg.ProfileModule
	qjs   map[uint32]string
	rules []Rule
}

func newResolver(mods []qngg.ProfileModule, opts Options) *resolver {
	r := &resolver{mods: make(map[string]*qngg.ProfileModule, len(mods)), qjs: opts.QJSSymbols, rules: opts.Rules}
	if r.rules == nil {
		r.rules = DefaultRules
	}

	for i := range mods {
		r.mods[mods[i].Name] = &mods[i]
	}

	return r
}

// wasmFuncIndex parses N out of "<wasm function N>".
func wasmFuncIndex(name string) (uint32, bool) {
	s, ok := strings.CutPrefix(name, "<wasm function ")
	if !ok {
		return 0, false
	}

	s, ok = strings.CutSuffix(s, ">")
	if !ok {
		return 0, false
	}

	n, err := strconv.ParseUint(s, 10, 32)

	return uint32(n), err == nil
}

// resolve names the function called raw in the module called module.
func (r *resolver) resolve(module, raw string) funcInfo {
	fi := funcInfo{name: raw, module: module}

	m := r.mods[module]
	if m != nil {
		fi.kind = m.Kind
	}

	symbolized := true

	if idx, ok := wasmFuncIndex(raw); ok {
		var syms map[uint32]string

		switch {
		case m == nil:
		case m.Kind == "qjs":
			syms = r.qjs
		default:
			syms = m.Funcs
		}

		if s, ok := syms[idx]; ok {
			fi.name = CleanName(s)
		} else {
			symbolized = false
		}
	} else {
		fi.name = CleanName(raw)
	}

	fi.category = categorize(r.rules, fi.kind, fi.name, symbolized)
	fi.jsFunc = aotKinds[fi.kind] && !strings.HasPrefix(fi.name, "$")

	return fi
}

// threadFuncs resolves the funcTable of t.
func (r *resolver) threadFuncs(t *rawThread) ([]funcInfo, error) {
	str := func(i int) (string, error) {
		if i < 0 || i >= len(t.StringArray) {
			return "", fmt.Errorf("profile: string index %d out of range", i)
		}

		return t.StringArray[i], nil
	}

	funcs := make([]funcInfo, len(t.FuncTable.Name))

	for i, nameIdx := range t.FuncTable.Name {
		raw, err := str(nameIdx)
		if err != nil {
			return nil, err
		}

		module := ""

		if i < len(t.FuncTable.Resource) && t.FuncTable.Resource[i] != nil {
			res := *t.FuncTable.Resource[i]
			if res >= 0 && res < len(t.ResourceTable.Name) {
				if module, err = str(t.ResourceTable.Name[res]); err != nil {
					return nil, err
				}
			}
		}

		funcs[i] = r.resolve(module, raw)
	}

	return funcs, nil
}

// Analyze counts the samples of a profile returned by qngg.Profile.Stop (or
// by Symbolize) per function and per category. mods describes the profile's
// modules (qngg.Profile.Modules).
func Analyze(data []byte, mods []qngg.ProfileModule, opts Options) (*Report, error) {
	var prof rawProfile
	if err := json.Unmarshal(data, &prof); err != nil {
		return nil, fmt.Errorf("profile: decode: %w", err)
	}

	if len(prof.Threads) == 0 {
		return nil, errors.New("profile: no threads")
	}

	r := newResolver(mods, opts)
	rep := &Report{}

	for ti := range prof.Threads {
		if err := r.analyzeThread(&prof.Threads[ti], rep); err != nil {
			return nil, err
		}
	}

	return rep, nil
}

type statKey struct{ module, name string }

type counter struct {
	funcs  map[statKey]*FuncStat
	cats   map[string]*CategoryStat
	js     map[statKey]*FuncStat
	seenFn map[statKey]bool
	seenCt map[string]bool
}

func (r *resolver) analyzeThread(t *rawThread, rep *Report) error {
	funcs, err := r.threadFuncs(t)
	if err != nil {
		return err
	}

	c := newCounter(rep)

	for _, s := range t.Samples.Stack {
		rep.Samples++

		if s == nil {
			rep.Empty++

			c.addJS(nil, 1)

			continue
		}

		clear(c.seenFn)
		clear(c.seenCt)

		var innerJS *funcInfo

		err := walkStack(t, len(funcs), *s, func(fn int, leaf bool) {
			c.add(&funcs[fn], leaf, 1)

			if innerJS == nil && funcs[fn].jsFunc {
				innerJS = &funcs[fn]
			}
		})
		if err != nil {
			return err
		}

		c.addJS(innerJS, 1)
	}

	c.flush(rep)

	return nil
}

// walkStack calls visit with the function of every frame of stack s of t,
// innermost first.
func walkStack(t *rawThread, nfuncs, s int, visit func(fn int, leaf bool)) error {
	st := &t.StackTable

	for depth := 0; ; depth++ {
		if depth > len(st.Frame) {
			return errors.New("profile: stack prefix cycle")
		}

		if s < 0 || s >= len(st.Frame) {
			return fmt.Errorf("profile: stack index %d out of range", s)
		}

		fr := st.Frame[s]
		if fr < 0 || fr >= len(t.FrameTable.Func) {
			return fmt.Errorf("profile: frame index %d out of range", fr)
		}

		fn := t.FrameTable.Func[fr]
		if fn < 0 || fn >= nfuncs {
			return fmt.Errorf("profile: func index %d out of range", fn)
		}

		visit(fn, depth == 0)

		if s >= len(st.Prefix) || st.Prefix[s] == nil {
			return nil
		}

		s = *st.Prefix[s]
	}
}

func newCounter(rep *Report) *counter {
	c := &counter{
		funcs:  map[statKey]*FuncStat{},
		cats:   map[string]*CategoryStat{},
		js:     map[statKey]*FuncStat{},
		seenFn: map[statKey]bool{},
		seenCt: map[string]bool{},
	}

	// Merge with what earlier threads counted.
	for i := range rep.Funcs {
		f := rep.Funcs[i]
		c.funcs[statKey{f.Module, f.Name}] = &f
	}

	for i := range rep.Categories {
		cs := rep.Categories[i]
		c.cats[cs.Category] = &cs
	}

	for i := range rep.JSFuncs {
		f := rep.JSFuncs[i]
		c.js[statKey{f.Module, f.Name}] = &f
	}

	if c.js[statKey{name: noAOTFrame}] == nil {
		c.js[statKey{name: noAOTFrame}] = &FuncStat{Name: noAOTFrame}
	}

	return c
}

// addJS counts w samples whose innermost compiled JavaScript function is fi,
// or which have none if fi is nil.
func (c *counter) addJS(fi *funcInfo, w int) {
	key := statKey{name: noAOTFrame}
	if fi != nil {
		key = statKey{module: fi.module, name: fi.name}
	}

	js := c.js[key]
	if js == nil {
		js = &FuncStat{Name: fi.name, Module: fi.module, Kind: fi.kind, Category: fi.category}
		c.js[key] = js
	}

	js.Self += w
}

// add counts a frame of fi in the current stack, sampled w times; leaf tells
// whether it is the innermost one. Recursive functions count once in totals.
func (c *counter) add(fi *funcInfo, leaf bool, w int) {
	key := statKey{fi.module, fi.name}

	fs := c.funcs[key]
	if fs == nil {
		fs = &FuncStat{Name: fi.name, Module: fi.module, Kind: fi.kind, Category: fi.category}
		c.funcs[key] = fs
	}

	cs := c.cats[fi.category]
	if cs == nil {
		cs = &CategoryStat{Category: fi.category}
		c.cats[fi.category] = cs
	}

	if leaf {
		fs.Self += w
		cs.Self += w
	}

	if !c.seenFn[key] {
		c.seenFn[key] = true
		fs.Total += w
	}

	if !c.seenCt[fi.category] {
		c.seenCt[fi.category] = true
		cs.Total += w
	}
}

func (c *counter) flush(rep *Report) {
	rep.Funcs = rep.Funcs[:0]
	for _, f := range c.funcs {
		rep.Funcs = append(rep.Funcs, *f)
	}

	rep.Categories = rep.Categories[:0]
	for _, cs := range c.cats {
		rep.Categories = append(rep.Categories, *cs)
	}

	rep.JSFuncs = rep.JSFuncs[:0]

	for _, f := range c.js {
		if f.Self > 0 {
			rep.JSFuncs = append(rep.JSFuncs, *f)
		}
	}

	byCount := func(a, b FuncStat) int {
		if a.Self != b.Self {
			return b.Self - a.Self
		}

		if a.Total != b.Total {
			return b.Total - a.Total
		}

		return strings.Compare(a.Module+a.Name, b.Module+b.Name)
	}

	slices.SortFunc(rep.Funcs, byCount)
	slices.SortFunc(rep.JSFuncs, byCount)
	slices.SortFunc(rep.Categories, func(a, b CategoryStat) int {
		if a.Self != b.Self {
			return b.Self - a.Self
		}

		if a.Total != b.Total {
			return b.Total - a.Total
		}

		return strings.Compare(a.Category, b.Category)
	})
}
