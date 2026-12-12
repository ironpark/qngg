package aot

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"slices"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/ironpark/qngg/internal/wasmcache"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// CacheKey identifies one compiled artifact. It is an alias of qngg.CacheKey so
// the same Cache can be shared seamlessly across qngg.WithCache and package aot.
type CacheKey = qngg.CacheKey

// Cache stores and retrieves serialized Wasmtime native code artifacts. It is
// an alias of qngg.Cache: pass the same Cache to qngg.WithCache(cache) to share
// one cache across qjs.wasm and all AOT compilation on that runtime, or pass it
// explicitly via Config.Cache / BaselineConfig.Cache / TieredConfig.Cache.
type Cache = qngg.Cache

// NewMemoryCache returns a concurrency-safe in-memory LRU Cache (identical to
// qngg.NewMemoryCache).
func NewMemoryCache(maxEntries ...int) Cache {
	return qngg.NewMemoryCache(maxEntries...)
}

// DirCacheOption configures NewDirCache.
type DirCacheOption func(*dirCacheConfig)

type dirCacheConfig struct {
	hmacKey    []byte
	hmacKeySet bool
	onError    func(error)
}

// WithHMACKey authenticates every artifact with HMAC-SHA256 under key, which
// must be at least 32 bytes of secret random data. Artifacts without a valid
// tag are treated as misses. It is required on platforms where file
// ownership cannot be checked (everything but Unix) and recommended whenever
// the directory may be writable by anyone but the current user (for example
// shared or network storage). The key is copied.
func WithHMACKey(key []byte) DirCacheOption {
	key = bytes.Clone(key)

	return func(c *dirCacheConfig) {
		c.hmacKey = key
		c.hmacKeySet = true
	}
}

// WithCacheErrorHandler sets a function that receives every error the cache
// encounters: I/O failures, rejected (insecure, corrupt, forged or
// mismatched) artifacts and failed writes. Such errors never fail
// compilation; by default they are ignored. A file that does not exist is a
// normal miss and is not reported. fn may be called concurrently.
func WithCacheErrorHandler(fn func(error)) DirCacheOption {
	return func(c *dirCacheConfig) { c.onError = fn }
}

// NewDirCache returns a Cache that stores artifacts as files in dir, creating
// dir with mode 0o700 if it does not exist.
//
// The directory must be private to the current user: on Unix it must be a
// real directory (not a symbolic link) owned by the effective user ID and not
// writable by group or others. This is checked before every read and write.
// Every file is opened without following symbolic links, must be a regular
// file with the same ownership and permission requirements, and is fully
// validated in memory (embedded key and, with WithHMACKey, the authentication
// tag) before its bytes are handed to Wasmtime.
//
// NewDirCache only fails for invalid arguments: an empty dir, a key passed to
// WithHMACKey that is too short, or a missing WithHMACKey on platforms other
// than Unix. A directory that cannot be created or is not private is reported
// to the error handler, and the returned cache then misses on every Get and
// drops every Put until the directory is fixed.
func NewDirCache(dir string, opts ...DirCacheOption) (Cache, error) {
	if dir == "" {
		return nil, errors.New("aot: cache directory is empty")
	}

	var cfg dirCacheConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if cfg.hmacKeySet && len(cfg.hmacKey) < wasmcache.MinHMACKeyBytes {
		return nil, fmt.Errorf("aot: cache HMAC key is %d bytes, need at least %d",
			len(cfg.hmacKey), wasmcache.MinHMACKeyBytes)
	}

	if requireCacheHMAC && !cfg.hmacKeySet {
		return nil, fmt.Errorf("aot: NewDirCache requires WithHMACKey on %s", runtime.GOOS)
	}

	onError := cfg.onError
	if onError == nil {
		onError = func(error) {}
	}

	store, err := wasmcache.NewDir(wasmcache.Config{
		Dir:       dir,
		Ext:       ".qaot",
		Magic:     "QAOT1",
		MACDomain: "QAOT1-mac",
		HMACKey:   cfg.hmacKey,
	})
	if err != nil {
		return nil, fmt.Errorf("aot: %w", err)
	}

	c := &dirCache{dir: store.DirPath(), store: store, onError: onError}
	if err := store.EnsureDir(); err != nil {
		onError(fmt.Errorf("aot: %w", err))
	}

	return c, nil
}

const requireCacheHMAC = wasmcache.RequireHMAC

// Reasons a DirCache rejects an artifact. Errors passed to the error handler
// wrap one of these, an fs error, or errCacheArtifact.
var (
	errCacheDirUnsafe  = wasmcache.ErrDirUnsafe
	errCacheFileUnsafe = wasmcache.ErrFileUnsafe
	errCacheEnvelope   = wasmcache.ErrEnvelope
	errCacheAuth       = wasmcache.ErrAuth
	errCacheArtifact   = errors.New("aot: cached artifact rejected")
)

// cacheErrorReporter is implemented by caches that want to hear about
// artifacts the runtime rejected after Get returned them (deserialization or
// ABI failures) and about artifacts it could not produce for Put.
type cacheErrorReporter interface {
	reportCacheError(err error)
}

type dirCache struct {
	dir     string
	store   *wasmcache.Dir
	onError func(error)
}

// Get returns the validated payload of key's file. The returned slice is a
// sub-slice of the single in-memory copy of the file that was validated.
func (c *dirCache) Get(key CacheKey) ([]byte, bool) {
	payload, err := c.store.Get(wasmcache.Key(key))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.onError(fmt.Errorf("aot: cache: %w", err))
		}

		return nil, false
	}

	return payload, true
}

// Put writes artifact under key atomically. Failures go to the error handler.
func (c *dirCache) Put(key CacheKey, artifact []byte) {
	if err := c.store.Put(wasmcache.Key(key), artifact); err != nil {
		c.onError(fmt.Errorf("aot: cache: %w", err))
	}
}

func (c *dirCache) reportCacheError(err error) { c.onError(err) }

func (c *dirCache) path(key CacheKey) string { return c.store.Path(wasmcache.Key(key)) }

func (c *dirCache) mac(key CacheKey, payload []byte) []byte {
	return c.store.MAC(wasmcache.Key(key), payload)
}

// ─────────────────────────────────────────────────────────────────────────
// Shared-memory Baseline AOT native-code caching
// ─────────────────────────────────────────────────────────────────────────

const (
	baselineCacheKeyDomain = "qngg-aot-baseline-cache-v1"
	baselineArtifactMagic  = "QBL1"

	baselineFlagNeedMemory       byte = 1 << 0
	baselineFlagNeedStackPointer byte = 1 << 1
	baselineFlagNeedTable        byte = 1 << 2
	baselineFuncFlagReducible    byte = 1 << 0

	baselineImportMemory = "memory"
	baselineImportSP     = "__stack_pointer"
	baselineImportTable  = "__indirect_function_table"
)

// baselineKeyParams collects every dimension that affects the compiled
// Baseline AOT Wasmtime artifact.
type baselineKeyParams struct {
	abiVersion    uint32
	abiFieldCount uint32
	abiHash       uint64
	engineProfile string
	compilerVer   string
	manifestHash  [sha256.Size]byte
	detached      bool
	opt           baseline.Options
	limits        CompileLimits
	bcBytes       []byte
	// mirVersion is codegen.Version when MIR O0 compiles Tier 1 code
	// (mir.go), and empty otherwise, which leaves the key as it was.
	mirVersion string
}

// baselineCacheMeta is the binding metadata framed alongside a serialized
// Wasmtime native module inside a Cache artifact so cache hits skip
// qjsbc.Decode, baseline.Compile, and Cranelift completely.
type baselineCacheMeta struct {
	TotalFuncs       uint32
	NeedMemory       bool
	NeedStackPointer bool
	NeedTable        bool
	Imports          []string
	Funcs            []baseline.CompiledFunc
	Skipped          []baseline.SkippedFunc
}

func resolveBaselineCache(cache Cache, cacheDir string, host aotbridge.Host) (Cache, error) {
	if cache != nil {
		return cache, nil
	}

	if cacheDir != "" {
		return NewDirCache(cacheDir)
	}

	return hostCache(host), nil
}

func hostCache(host aotbridge.Host) Cache {
	if cp, ok := host.(aotbridge.CacheProvider); ok {
		if c, ok := cp.Cache().(Cache); ok {
			return c
		}
	}

	return nil
}

func runtimeCache(rt *qngg.Runtime) Cache {
	if rt == nil {
		return nil
	}

	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return nil
	}

	return hostCache(host)
}

// baselineCacheKey derives a domain-separated SHA-256 key over the host,
// Wasmtime engine profile, QJS_GetABIOffsets layout hash, baseline compiler
// version and runtime import manifest, compile options, and QuickJS bytecode.
func baselineCacheKey(p *baselineKeyParams) CacheKey {
	bcHash := sha256.Sum256(p.bcBytes)

	h := sha256.New()
	h.Write([]byte(baselineCacheKeyDomain))
	hashField(h, []byte(wasmtime.Version))
	hashField(h, []byte(runtime.GOOS))
	hashField(h, []byte(runtime.GOARCH))
	hashField(h, []byte(p.engineProfile))
	hashUint(h, uint64(p.abiVersion))
	hashUint(h, uint64(p.abiFieldCount))
	hashUint(h, p.abiHash)
	hashField(h, []byte(p.compilerVer))
	hashField(h, p.manifestHash[:])

	var flags [2]byte
	if p.detached {
		flags[0] = 1
	}

	if p.opt.DisableInterrupts {
		flags[1] |= 1 << 0
	}

	if p.opt.DisableStackCheck {
		flags[1] |= 1 << 1
	}

	if p.opt.EnableArrayFastPath {
		flags[1] |= 1 << 2
	}

	if p.opt.EnableICFastPath {
		flags[1] |= 1 << 3
	}

	if p.opt.EnableSpeculate {
		flags[1] |= 1 << 4
	}

	if p.opt.DeoptStress {
		flags[1] |= 1 << 5
	}

	h.Write(flags[:])

	if p.mirVersion != "" {
		hashField(h, []byte(p.mirVersion))
	}

	if p.opt.DeoptStress {
		stressHash := baseline.DeoptStressManifestHash()
		hashField(h, stressHash[:])
	}

	if len(p.opt.SkipPreorder) > 0 {
		skipIdx := make([]int, 0, len(p.opt.SkipPreorder))
		for idx, skip := range p.opt.SkipPreorder {
			if skip {
				skipIdx = append(skipIdx, idx)
			}
		}

		slices.Sort(skipIdx)
		hashUint(h, uint64(len(skipIdx)))

		for _, idx := range skipIdx {
			hashUint(h, uint64(idx))
		}
	} else {
		hashUint(h, 0)
	}

	hashUint(h, uint64(p.limits.MaxBytecodeBytes))
	hashUint(h, uint64(p.limits.MaxAtoms))
	hashUint(h, uint64(p.limits.MaxObjects))
	hashUint(h, uint64(p.limits.MaxFunctions))
	hashUint(h, uint64(p.limits.MaxInstructions))
	hashUint(h, uint64(p.limits.MaxNesting))
	hashField(h, bcHash[:])

	var key CacheKey
	h.Sum(key[:0])

	return key
}

func encodeBaselineArtifact(meta *baselineCacheMeta, native []byte) []byte {
	var buf []byte

	buf = append(buf, baselineArtifactMagic...)

	var flags byte
	if meta.NeedMemory {
		flags |= baselineFlagNeedMemory
	}

	if meta.NeedStackPointer {
		flags |= baselineFlagNeedStackPointer
	}

	if meta.NeedTable {
		flags |= baselineFlagNeedTable
	}

	buf = append(buf, flags)
	buf = binary.LittleEndian.AppendUint32(buf, meta.TotalFuncs)

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(meta.Imports)))
	for _, imp := range meta.Imports {
		buf = appendLenStr(buf, imp)
	}

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(meta.Funcs)))
	for _, f := range meta.Funcs {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(f.PreorderIndex))
		buf = binary.LittleEndian.AppendUint32(buf, f.ICCount)

		var fflags byte
		if f.Reducible {
			fflags |= baselineFuncFlagReducible
		}

		buf = append(buf, fflags)
		buf = appendLenStr(buf, f.ExportName)
		buf = appendLenStr(buf, f.Name)
	}

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(meta.Skipped)))
	for _, s := range meta.Skipped {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(s.PreorderIndex))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(int32(s.PC)))
		buf = appendLenStr(buf, s.Name)
		buf = appendLenStr(buf, s.Reason)
	}

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(native)))
	buf = append(buf, native...)

	return buf
}

func appendLenStr(dst []byte, s string) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s)))

	return append(dst, s...)
}

type baselineArtifactReader struct {
	data []byte
	pos  int
}

func (r *baselineArtifactReader) rem() int { return len(r.data) - r.pos }

func (r *baselineArtifactReader) readByte() (byte, error) {
	if r.rem() < 1 {
		return 0, fmt.Errorf("%w: truncated baseline artifact", errCacheArtifact)
	}

	b := r.data[r.pos]
	r.pos++

	return b, nil
}

func (r *baselineArtifactReader) readU32() (uint32, error) {
	if r.rem() < 4 {
		return 0, fmt.Errorf("%w: truncated baseline artifact", errCacheArtifact)
	}

	v := binary.LittleEndian.Uint32(r.data[r.pos:])
	r.pos += 4

	return v, nil
}

func (r *baselineArtifactReader) readString() (string, error) {
	n, err := r.readU32()
	if err != nil {
		return "", err
	}

	if int(n) > r.rem() {
		return "", fmt.Errorf("%w: truncated baseline metadata string", errCacheArtifact)
	}

	s := string(r.data[r.pos : r.pos+int(n)])
	r.pos += int(n)

	return s, nil
}

func decodeBaselineArtifact(data []byte) (baselineCacheMeta, []byte, error) {
	if len(data) < len(baselineArtifactMagic)+1 || string(data[:len(baselineArtifactMagic)]) != baselineArtifactMagic {
		return baselineCacheMeta{}, nil, fmt.Errorf("%w: bad baseline artifact magic", errCacheArtifact)
	}

	r := baselineArtifactReader{data: data, pos: len(baselineArtifactMagic)}

	flags, err := r.readByte()
	if err != nil {
		return baselineCacheMeta{}, nil, err
	}

	if flags&^(baselineFlagNeedMemory|baselineFlagNeedStackPointer|baselineFlagNeedTable) != 0 {
		return baselineCacheMeta{}, nil, fmt.Errorf("%w: unknown baseline artifact flags %#02x", errCacheArtifact, flags)
	}

	totalFuncs, err := r.readU32()
	if err != nil {
		return baselineCacheMeta{}, nil, err
	}

	imports, err := decodeBaselineImports(&r)
	if err != nil {
		return baselineCacheMeta{}, nil, err
	}

	funcs, err := decodeBaselineFuncs(&r, totalFuncs)
	if err != nil {
		return baselineCacheMeta{}, nil, err
	}

	skipped, err := decodeBaselineSkipped(&r, totalFuncs)
	if err != nil {
		return baselineCacheMeta{}, nil, err
	}

	nativeLen, err := r.readU32()
	if err != nil {
		return baselineCacheMeta{}, nil, err
	}

	if nativeLen == 0 || int(nativeLen) != r.rem() {
		return baselineCacheMeta{}, nil, fmt.Errorf("%w: baseline native length mismatch", errCacheArtifact)
	}

	meta := baselineCacheMeta{
		TotalFuncs:       totalFuncs,
		NeedMemory:       flags&baselineFlagNeedMemory != 0,
		NeedStackPointer: flags&baselineFlagNeedStackPointer != 0,
		NeedTable:        flags&baselineFlagNeedTable != 0,
		Imports:          imports,
		Funcs:            funcs,
		Skipped:          skipped,
	}

	return meta, data[r.pos:], nil
}

func decodeBaselineImports(r *baselineArtifactReader) ([]string, error) {
	n, err := r.readU32()
	if err != nil {
		return nil, err
	}

	if int(n) > r.rem()/4 {
		return nil, fmt.Errorf("%w: baseline import count %d exceeds payload", errCacheArtifact, n)
	}

	imports := make([]string, n)
	for i := range n {
		s, err := r.readString()
		if err != nil {
			return nil, err
		}

		imports[i] = s
	}

	return imports, nil
}

func decodeBaselineFuncs(r *baselineArtifactReader, totalFuncs uint32) ([]baseline.CompiledFunc, error) {
	n, err := r.readU32()
	if err != nil {
		return nil, err
	}

	if int(n) > r.rem()/17 {
		return nil, fmt.Errorf("%w: baseline compiled func count %d exceeds payload", errCacheArtifact, n)
	}

	funcs := make([]baseline.CompiledFunc, n)
	for i := range n {
		preIdx, err := r.readU32()
		if err != nil {
			return nil, err
		}

		if preIdx >= totalFuncs {
			return nil, fmt.Errorf("%w: baseline preorder index %d >= %d", errCacheArtifact, preIdx, totalFuncs)
		}

		icCount, err := r.readU32()
		if err != nil {
			return nil, err
		}

		fflags, err := r.readByte()
		if err != nil {
			return nil, err
		}

		if fflags&^baselineFuncFlagReducible != 0 {
			return nil, fmt.Errorf("%w: unknown baseline func flags %#02x", errCacheArtifact, fflags)
		}

		exportName, err := r.readString()
		if err != nil {
			return nil, err
		}

		name, err := r.readString()
		if err != nil {
			return nil, err
		}

		funcs[i] = baseline.CompiledFunc{
			PreorderIndex: int(preIdx),
			ExportName:    exportName,
			Name:          name,
			ICCount:       icCount,
			Reducible:     fflags&baselineFuncFlagReducible != 0,
		}
	}

	return funcs, nil
}

func decodeBaselineSkipped(r *baselineArtifactReader, totalFuncs uint32) ([]baseline.SkippedFunc, error) {
	n, err := r.readU32()
	if err != nil {
		return nil, err
	}

	if int(n) > r.rem()/16 {
		return nil, fmt.Errorf("%w: baseline skipped count %d exceeds payload", errCacheArtifact, n)
	}

	skipped := make([]baseline.SkippedFunc, n)
	for i := range n {
		preIdx, err := r.readU32()
		if err != nil {
			return nil, err
		}

		if preIdx >= totalFuncs {
			return nil, fmt.Errorf("%w: baseline skipped preorder index %d >= %d", errCacheArtifact, preIdx, totalFuncs)
		}

		pc, err := r.readU32()
		if err != nil {
			return nil, err
		}

		name, err := r.readString()
		if err != nil {
			return nil, err
		}

		reason, err := r.readString()
		if err != nil {
			return nil, err
		}

		skipped[i] = baseline.SkippedFunc{
			PreorderIndex: int(preIdx),
			Name:          name,
			PC:            int(int32(pc)),
			Reason:        reason,
		}
	}

	return skipped, nil
}

// checkBaselineModuleABI verifies that a freshly compiled or deserialized
// baseline Wasmtime module imports only the declared qjs.wasm memory, stack
// pointer, and qjs_rt_* functions, and exports exactly the declared JSAOTFunc
// functions.
func checkBaselineModuleABI(mod *wasmtime.Module, meta *baselineCacheMeta) error {
	if err := checkBaselineImports(mod.Imports(), meta); err != nil {
		return err
	}

	return checkBaselineExports(mod.Exports(), meta.Funcs)
}

func checkBaselineImports(imports []*wasmtime.ImportType, meta *baselineCacheMeta) error {
	type expectedImport struct {
		kind abiExportKind
		seen bool
	}

	want := make(map[string]*expectedImport, len(meta.Imports)+3)
	if meta.NeedMemory {
		want[baselineImportMemory] = &expectedImport{kind: abiExportMemory}
	}

	if meta.NeedStackPointer {
		want[baselineImportSP] = &expectedImport{kind: abiExportGlobal}
	}

	if meta.NeedTable {
		want[baselineImportTable] = &expectedImport{kind: abiExportTable}
	}

	for _, name := range meta.Imports {
		if _, dup := want[name]; dup {
			return fmt.Errorf("%w: duplicate baseline import %q", errABIMismatch, name)
		}

		want[name] = &expectedImport{kind: abiExportFunc}
	}

	if len(imports) != len(want) {
		return fmt.Errorf("%w: baseline module has %d imports, want %d", errABIMismatch, len(imports), len(want))
	}

	for _, imp := range imports {
		namePtr := imp.Name()
		if imp.Module() != aotbridge.QJSImportModule || namePtr == nil {
			return fmt.Errorf("%w: unexpected baseline import module %q", errABIMismatch, imp.Module())
		}

		name := *namePtr

		w, ok := want[name]
		if !ok {
			return fmt.Errorf("%w: unexpected baseline import %q.%q", errABIMismatch, imp.Module(), name)
		}

		if w.seen {
			return fmt.Errorf("%w: duplicate baseline import %q", errABIMismatch, name)
		}

		w.seen = true

		if err := checkBaselineImportKind(imp, name, w.kind); err != nil {
			return err
		}
	}

	return nil
}

func checkBaselineImportKind(imp *wasmtime.ImportType, name string, kind abiExportKind) error {
	switch kind {
	case abiExportMemory:
		mt := imp.Type().MemoryType()
		if mt == nil || mt.Is64() || mt.IsShared() {
			return fmt.Errorf("%w: baseline import %q is not 32-bit unshared memory", errABIMismatch, name)
		}
	case abiExportGlobal:
		if err := checkABIGlobal(imp.Type().GlobalType()); err != nil {
			return fmt.Errorf("%w: baseline import %q: %w", errABIMismatch, name, err)
		}
	case abiExportTable:
		tt := imp.Type().TableType()
		if tt == nil || tt.Element().Kind() != wasmtime.KindFuncref {
			return fmt.Errorf("%w: baseline import %q is not a funcref table", errABIMismatch, name)
		}
	case abiExportFunc:
		if imp.Type().FuncType() == nil {
			return fmt.Errorf("%w: baseline import %q is not a function", errABIMismatch, name)
		}
	}

	return nil
}

func checkBaselineExports(exports []*wasmtime.ExportType, funcs []baseline.CompiledFunc) error {
	if len(exports) != len(funcs) {
		return fmt.Errorf("%w: baseline module has %d exports, want %d", errABIMismatch, len(exports), len(funcs))
	}

	want := make(map[string]bool, len(funcs))
	for _, f := range funcs {
		if want[f.ExportName] {
			return fmt.Errorf("%w: duplicate baseline export %q in metadata", errABIMismatch, f.ExportName)
		}

		want[f.ExportName] = true
	}

	seen := make(map[string]bool, len(funcs))

	for _, exp := range exports {
		name := exp.Name()
		if !want[name] {
			return fmt.Errorf("%w: unexpected baseline export %q", errABIMismatch, name)
		}

		if seen[name] {
			return fmt.Errorf("%w: duplicate baseline export %q", errABIMismatch, name)
		}

		seen[name] = true

		ft := exp.Type().FuncType()
		if ft == nil {
			return fmt.Errorf("%w: baseline export %q is not a function", errABIMismatch, name)
		}

		if !isJSAOTFuncType(ft) {
			return fmt.Errorf("%w: baseline export %q has unexpected signature", errABIMismatch, name)
		}
	}

	return nil
}

func isJSAOTFuncType(ft *wasmtime.FuncType) bool {
	params := ft.Params()
	results := ft.Results()

	if len(params) != 6 || len(results) != 1 {
		return false
	}

	return params[0].Kind() == wasmtime.KindI32 &&
		params[1].Kind() == wasmtime.KindI64 &&
		params[2].Kind() == wasmtime.KindI64 &&
		params[3].Kind() == wasmtime.KindI32 &&
		params[4].Kind() == wasmtime.KindI32 &&
		params[5].Kind() == wasmtime.KindI32 &&
		results[0].Kind() == wasmtime.KindI64
}

func loadCachedBaseline(eng *wasmtime.Engine, cache Cache, key CacheKey) (*wasmtime.Module, baselineCacheMeta, error) {
	payload, ok := cache.Get(key)
	if !ok {
		return nil, baselineCacheMeta{}, errCacheMiss
	}

	meta, native, err := decodeBaselineArtifact(payload)
	if err != nil {
		return nil, baselineCacheMeta{}, err
	}

	mod, err := wasmtime.NewModuleDeserialize(eng, native)
	if err != nil {
		return nil, baselineCacheMeta{}, fmt.Errorf("%w: deserialize baseline: %w", errCacheArtifact, err)
	}

	if err := checkBaselineModuleABI(mod, &meta); err != nil {
		mod.Close()

		return nil, baselineCacheMeta{}, fmt.Errorf("%w: %w", errCacheArtifact, err)
	}

	return mod, meta, nil
}

func loadOrCompileBaseline(
	host aotbridge.Host,
	cache Cache,
	abiOffsets aotbridge.ABIOffsets,
	parsedABI *rtabi.ABI,
	engineProfile string,
	bcBytes []byte,
	opt baseline.Options,
	limits CompileLimits,
	detached, legacy bool,
) (*wasmtime.Module, baselineCacheMeta, bool, error) {
	var (
		key        CacheKey
		mirVersion string
	)

	// The same decision selects both the cache namespace and the emitter.
	// Speculative batches are runtime-specific and never cached.
	useMIR := !legacy && mirO0Enabled()
	if useMIR {
		mirVersion = codegen.Version
	}

	if cache != nil {
		key = baselineCacheKey(&baselineKeyParams{
			abiVersion:    abiOffsets.Version,
			abiFieldCount: abiOffsets.FieldCount,
			abiHash:       abiOffsets.Hash,
			engineProfile: engineProfile,
			compilerVer:   baseline.CompilerVersion,
			manifestHash:  baseline.RuntimeManifestHash(),
			detached:      detached,
			opt:           opt,
			limits:        limits,
			bcBytes:       bcBytes,
			mirVersion:    mirVersion,
		})

		mod, meta, cacheErr := loadCachedBaseline(host.Engine(), cache, key)
		if cacheErr == nil {
			describeModule(host, mod, aotbridge.ModuleInfo{
				Kind:   profileKindBaseline,
				Labels: baselineLabels(bcBytes, limits, detached, meta.Funcs),
			})

			return mod, meta, true, nil
		}

		if !errors.Is(cacheErr, errCacheMiss) {
			reportCacheError(cache, cacheErr)
		}
	}

	var abi rtabi.ABI
	if parsedABI != nil {
		abi = *parsedABI
	} else {
		var err error

		abi, err = rtabi.ParseABI(abiOffsets.Raw)
		if err != nil {
			return nil, baselineCacheMeta{}, false, fmt.Errorf("aot: baseline parse ABI: %w", err)
		}
	}

	var (
		file *qjsbc.File
		err  error
	)

	if detached {
		file, err = qjsbc.DecodeFunction(bcBytes, qjsbc.Limits(limits))
	} else {
		file, err = qjsbc.Decode(bcBytes, qjsbc.Limits(limits))
	}

	if err != nil {
		return nil, baselineCacheMeta{}, false, decodeError(err)
	}

	if useMIR {
		opt.Alt = mirAlt(&abi, opt)
	}

	out, err := baseline.Compile(file, abi, opt)
	if err != nil {
		return nil, baselineCacheMeta{}, false, &InternalError{Stage: baselineStage, Cause: err}
	}

	meta := baselineCacheMeta{
		TotalFuncs:       uint32(len(file.Funcs())),
		NeedMemory:       out.NeedMemory,
		NeedStackPointer: out.NeedStackPointer,
		NeedTable:        out.NeedTable,
		Imports:          out.Imports,
		Funcs:            out.Funcs,
		Skipped:          out.Skipped,
	}

	if len(out.Funcs) == 0 {
		return nil, meta, false, nil
	}

	mod, err := host.CompileModule(out.Wasm)
	if err != nil {
		return nil, baselineCacheMeta{}, false, &InternalError{Stage: wasmtimeStage, Cause: err}
	}

	dumpModule(out.Wasm, mod)

	if err := checkBaselineModuleABI(mod, &meta); err != nil {
		mod.Close()

		return nil, baselineCacheMeta{}, false, &InternalError{Stage: abiStage, Cause: err}
	}

	if cache != nil {
		if native, serr := mod.Serialize(); serr != nil {
			reportCacheError(cache, fmt.Errorf("aot: baseline cache: serialize: %w", serr))
		} else {
			cache.Put(key, encodeBaselineArtifact(&meta, native))
		}
	}

	describeModule(host, mod, aotbridge.ModuleInfo{
		Kind:      profileKindBaseline,
		FuncNames: out.FuncNames,
		Labels:    func() map[string]string { return baselineFileLabels(file, out.Funcs) },
	})

	return mod, meta, false, nil
}
