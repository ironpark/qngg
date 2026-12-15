package profile

import (
	"slices"
	"strings"
)

// Category names used by DefaultRules.
const (
	CatAOTTier1     = "AOT code: MIR O0"
	CatAOTSpec      = "AOT code: MIR O2"
	CatTier2        = "AOT code: Tier 2"
	CatAOTShared    = "AOT code: shared"
	CatRegExpJIT    = "RegExp JIT"
	CatLibm         = "libm"
	CatInterpreter  = "QuickJS calls / closures / interpreter"
	CatAOTRuntime   = "AOT runtime helpers (C)"
	CatGC           = "GC / refcount"
	CatAllocator    = "allocator"
	CatProperty     = "property / shape"
	CatStrings      = "strings / atoms"
	CatRegExp       = "regexp (lre)"
	CatBuiltins     = "builtins (js_*)"
	CatParser       = "parser / bytecode"
	CatLibc         = "libc"
	CatHostBridge   = "host bridge (QJS_*, Go calls)"
	CatQuickJSAPI   = "QuickJS runtime (JS_*)"
	CatQuickJSOther = "QuickJS other"
	CatUnsymbolized = "qjs (unsymbolized)"
	CatUnknown      = "unknown module"
	CatHost         = "host (Go, Wasmtime runtime)"
)

// Rule assigns Category to the functions it matches. A function matches when
// its module's kind is in Kinds, or (if Kinds is empty) when its name, with
// CleanName applied, is in Exact, starts with one of Prefixes, ends with one
// of Suffixes, or contains one of Contains.
type Rule struct {
	Category string
	Kinds    []string
	Exact    []string
	Prefixes []string
	Suffixes []string
	Contains []string
}

func (r *Rule) match(kind, name string) bool {
	if len(r.Kinds) > 0 {
		return slices.Contains(r.Kinds, kind)
	}

	if slices.Contains(r.Exact, name) {
		return true
	}

	for _, s := range r.Prefixes {
		if strings.HasPrefix(name, s) {
			return true
		}
	}

	for _, s := range r.Suffixes {
		if strings.HasSuffix(name, s) {
			return true
		}
	}

	for _, s := range r.Contains {
		if strings.Contains(name, s) {
			return true
		}
	}

	return false
}

// DefaultRules categorize qngg's modules and the functions of qjs.wasm. The
// first matching rule wins, so the specific rules come before the broad ones.
// Functions of qjs.wasm without a name fall in CatUnsymbolized, and functions
// matching no rule in CatQuickJSOther.
//
// wasm-opt merges functions with identical code under one of their names
// (QJS_FreeValue and qjs_rt_free_value, JS_Throw and qjs_rt_throw, ...), so
// both names of such pairs are listed with the same category where it
// matters.
var DefaultRules = []Rule{
	{Category: CatAOTTier1, Kinds: []string{"aot"}},
	{Category: CatAOTSpec, Kinds: []string{"spec"}},
	{Category: CatTier2, Kinds: []string{"tier2"}},
	{Category: CatAOTShared, Kinds: []string{"shared"}},
	{Category: CatRegExpJIT, Kinds: []string{"regexp"}},
	{Category: CatLibm, Kinds: []string{"companion"}},
	// Guest profiles have no host frames; native profiles converted to the
	// same format can name them in a module of kind "host".
	{Category: CatHost, Kinds: []string{"host"}},
	{Category: CatInterpreter, Exact: []string{
		"JS_CallInternal", "JS_CallConstructorInternal", "JS_Call", "JS_CallFree", "JS_CallConstructor",
		"js_call_c_function", "js_call_c_function_data", "js_call_c_closure", "js_call_bound_function",
		"js_closure", "js_closure2", "js_function_apply", "async_func_init", "async_func_resume",
	}},
	{Category: CatAllocator, Exact: []string{
		"malloc", "free", "realloc", "calloc", "sbrk", "dlmalloc", "dlfree", "dlrealloc", "dlcalloc",
		"dispose_chunk", "js_malloc", "js_mallocz", "js_free", "js_realloc", "js_realloc2", "js_malloc_rt",
		"js_mallocz_rt", "js_free_rt", "js_realloc_rt", "js_calloc_rt", "js_realloc_array",
		"js_malloc_usable_size_unknown", "stack_realloc",
	}, Prefixes: []string{"js_def_", "js_arena_", "arena_", "tmalloc_", "prepend_alloc", "sys_alloc", "sys_trim"}},
	{Category: CatGC, Exact: []string{
		"qjs_rt_free_value", "QJS_FreeValue", "JS_FreeValue", "JS_FreeValueRT", "__JS_FreeValue",
		"__JS_FreeValueRT", "js_free_value_rt", "JS_RunGC", "js_gc", "reset_weak_ref", "qjs_rt_free_values",
	}, Prefixes: []string{
		"gc_", "mark_", "free_", "js_free_", "__JS_Free", "JS_FreeValue", "js_trigger_gc", "remove_gc_object",
		"add_gc_object",
	}, Suffixes: []string{"_finalizer", "_mark"}},
	{Category: CatRegExp, Prefixes: []string{
		"lre_", "re_", "js_regexp_", "cr_", "check_regexp_", "qjs_lre_", "qjs_regexp_", "qjs_throw_lre",
	}},
	{Category: CatAOTRuntime, Prefixes: []string{"qjs_rt_", "aot_rt_", "qjs_"}},
	{Category: CatProperty, Contains: []string{"Property", "property", "shape", "Shape", "fast_array"},
		Exact: []string{"set_array_length", "call_setter", "js_get_length32", "js_get_length64",
			"JS_GetOwnPropertyNames2", "js_instantiate_prototype"}},
	{Category: CatBuiltins, Prefixes: []string{"js_string_", "js_array_", "js_math_", "js_object_"}},
	{Category: CatStrings, Contains: []string{"Atom", "atom", "string_", "String", "_str", "toa"},
		Prefixes: []string{"js_new_string", "js_sub_string", "js_dtoa", "js_fcvt", "js_ecvt", "hash_string", "str8",
			"utf8_", "unicode_", "to_nfd"}},
	{Category: CatParser, Prefixes: []string{
		"js_parse_", "emit_", "bc_", "push_scope", "pop_scope", "next_token", "peek_token", "add_var",
		"resolve_", "skip_dead_code", "put_short_code", "find_jump_target", "add_reloc", "optimize_",
		"json_parse", "json_next_token", "JS_ReadObject", "JS_WriteObject", "js_create_function", "compile_",
		"__JS_EvalInternal", "ident_realloc", "parse_ident", "update_token_ident", "define_var", "new_label",
		"capture_var", "add_pc2line_info", "ss_check", "close_scopes", "put_lvalue",
	}},
	{Category: CatLibc, Exact: []string{
		"memchr", "memcmp", "strchr", "strcmp", "strlen", "strrchr", "strspn", "rqsort", "printf_core",
		"vsnprintf", "snprintf", "fwrite", "fflush", "__fwritex", "__stdio_write", "__stdout_write",
	}, Prefixes: []string{"__wasilibc", "__stdio", "__clock", "clock_", "gettimeofday", "__dbuf", "dbuf_"}},
	{Category: CatLibm, Exact: []string{
		"log1p", "log", "expm1", "frexp", "scalbn", "fmod", "atan", "__rem_pio2", "exp", "pow", "round",
		"sin", "cos", "tan", "__sin", "__cos", "__tan", "sqrt", "floor", "ceil", "log2", "log10", "atan2",
		"asin", "acos", "cbrt", "hypot", "trunc",
	}},
	{Category: CatHostBridge, Prefixes: []string{"QJS_", "call_go_function", "release_go_ref", "proxy_value_",
		"interrupt_handler", "__js_poll_interrupts"}},
	{Category: CatBuiltins, Prefixes: []string{"js_"}},
	{Category: CatQuickJSAPI, Prefixes: []string{"JS_", "__JS_"}},
}

// categorize returns the category of a function of a module of the given kind
// ("" for a module the profile does not describe), whose name was cleaned with
// CleanName. symbolized is false for a qjs function without a name.
func categorize(rules []Rule, kind, name string, symbolized bool) string {
	if kind == "" {
		return CatUnknown
	}

	if kind == "qjs" && !symbolized {
		return CatUnsymbolized
	}

	for i := range rules {
		if rules[i].match(kind, name) {
			return rules[i].Category
		}
	}

	return CatQuickJSOther
}
