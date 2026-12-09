package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
)

type resolveMode uint8

const (
	modeCJS resolveMode = iota
	modeESM
)

type resolvedModule struct {
	id       string
	isNative bool
	isQJS    bool
}

type packageJSON struct {
	Main    string
	Module  string
	Type    string
	HasExp  bool
	Exports orderedJSON
}

// orderedJSON preserves JSON object key declaration order so package.json
// conditional exports match Node.js resolution semantics deterministically.
type orderedJSON struct {
	kind   orderedJSONKind
	str    string
	arr    []orderedJSON
	fields []orderedField
}

type orderedField struct {
	key string
	val orderedJSON
}

type orderedJSONKind uint8

const (
	jsonNull orderedJSONKind = iota
	jsonString
	jsonArray
	jsonObject
	jsonOther
)

func parsePackageJSON(data []byte) (packageJSON, error) {
	var raw struct {
		Main    string          `json:"main"`
		Module  string          `json:"module"`
		Type    string          `json:"type"`
		Exports json.RawMessage `json:"exports"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return packageJSON{}, fmt.Errorf("invalid package.json: %w", err)
	}

	pkg := packageJSON{
		Main:   raw.Main,
		Module: raw.Module,
		Type:   raw.Type,
	}

	if len(bytes.TrimSpace(raw.Exports)) > 0 {
		exp, err := decodeOrderedJSON(raw.Exports)
		if err != nil {
			return packageJSON{}, fmt.Errorf("invalid package.json exports: %w", err)
		}

		pkg.HasExp = true
		pkg.Exports = exp
	}

	return pkg, nil
}

func decodeOrderedJSON(data []byte) (orderedJSON, error) {
	dec := json.NewDecoder(bytes.NewReader(data))

	return readOrderedValue(dec)
}

func readOrderedValue(dec *json.Decoder) (orderedJSON, error) {
	tok, err := dec.Token()
	if err != nil {
		return orderedJSON{}, fmt.Errorf("read JSON token: %w", err)
	}

	return tokenToOrderedJSON(dec, tok)
}

func tokenToOrderedJSON(dec *json.Decoder, tok json.Token) (orderedJSON, error) {
	switch v := tok.(type) {
	case nil:
		return orderedJSON{kind: jsonNull}, nil
	case string:
		return orderedJSON{kind: jsonString, str: v}, nil
	case json.Delim:
		if v == '[' {
			return readOrderedArray(dec)
		}

		if v == '{' {
			return readOrderedObject(dec)
		}
	}

	return orderedJSON{kind: jsonOther}, nil
}

func readOrderedArray(dec *json.Decoder) (orderedJSON, error) {
	var arr []orderedJSON

	for dec.More() {
		elem, err := readOrderedValue(dec)
		if err != nil {
			return orderedJSON{}, err
		}

		arr = append(arr, elem)
	}

	if _, err := dec.Token(); err != nil {
		return orderedJSON{}, fmt.Errorf("close JSON array: %w", err)
	}

	return orderedJSON{kind: jsonArray, arr: arr}, nil
}

func readOrderedObject(dec *json.Decoder) (orderedJSON, error) {
	var fields []orderedField

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return orderedJSON{}, fmt.Errorf("read JSON object key: %w", err)
		}

		key, ok := keyTok.(string)
		if !ok {
			return orderedJSON{}, errors.New("expected string key in JSON object")
		}

		val, err := readOrderedValue(dec)
		if err != nil {
			return orderedJSON{}, err
		}

		fields = append(fields, orderedField{key: key, val: val})
	}

	if _, err := dec.Token(); err != nil {
		return orderedJSON{}, fmt.Errorf("close JSON object: %w", err)
	}

	return orderedJSON{kind: jsonObject, fields: fields}, nil
}

// resolve resolves specifier from parentPath according to Node-style rules.
func (r *Registry) resolve(specifier, parentPath string, mode resolveMode) (resolvedModule, error) {
	if specifier == "" {
		return resolvedModule{}, fmt.Errorf("%w: empty module specifier", ErrModuleNotFound)
	}

	if strings.HasPrefix(specifier, "qjs:") {
		return resolvedModule{id: specifier, isQJS: true}, nil
	}

	// 1. Registered native Go modules always take precedence.
	if _, ok := r.lookupNative(specifier); ok {
		return resolvedModule{id: specifier, isNative: true}, nil
	}

	parentDir := r.resolveParentDir(parentPath)

	// 2. Absolute or relative specifiers.
	if strings.HasPrefix(specifier, "/") || isRelativeSpecifier(specifier) {
		target := r.resolvePathTarget(specifier, parentDir)

		id, err := r.resolveFileOrDir(target, mode)
		if err != nil {
			if isNotExist(err) && !isExportBlocked(err) {
				return resolvedModule{}, notFoundError(specifier, parentPath)
			}

			return resolvedModule{}, err
		}

		return resolvedModule{id: id}, nil
	}

	// 3. Bare specifiers: walk node_modules upward, then GlobalFolders.
	id, err := r.resolveBareSpecifier(specifier, parentDir, mode)
	if err != nil {
		if isNotExist(err) && !isExportBlocked(err) {
			return resolvedModule{}, notFoundError(specifier, parentPath)
		}

		return resolvedModule{}, err
	}

	return resolvedModule{id: id}, nil
}

func (r *Registry) resolveParentDir(parentPath string) string {
	parentPath = strings.ReplaceAll(parentPath, "\\", "/")
	if parentPath == "" || strings.HasPrefix(parentPath, "<") {
		return r.baseDir
	}

	dir := path.Dir(parentPath)
	if dir == "." {
		return ""
	}

	return dir
}

func (r *Registry) resolvePathTarget(specifier, parentDir string) string {
	specifier = strings.ReplaceAll(specifier, "\\", "/")
	if strings.HasPrefix(specifier, "/") {
		return path.Clean(specifier)
	}

	if parentDir == "" {
		cleaned := path.Clean(specifier)
		if cleaned == "." {
			return ""
		}

		return cleaned
	}

	return path.Clean(parentDir + "/" + specifier)
}

func (r *Registry) resolveFileOrDir(target string, mode resolveMode) (string, error) {
	if id, err := r.resolveAsFile(target); err == nil {
		return id, nil
	} else if !isNotExist(err) {
		return "", err
	}

	return r.resolveAsDirectory(target, mode)
}

func (r *Registry) resolveAsFile(target string) (string, error) {
	if target == "" || target == "." || target == "/" {
		return "", ErrModuleNotFound
	}

	exists, err := r.fileExists(target)
	if err != nil {
		return "", err
	}

	if exists {
		return target, nil
	}

	for _, ext := range r.extensions {
		cand := target + ext

		exists, err := r.fileExists(cand)
		if err != nil {
			return "", err
		}

		if exists {
			return cand, nil
		}
	}

	// TypeScript-style extension remapping: "./a.js" -> "./a.ts" / "./a.tsx",
	// "./a.mjs" -> "./a.mts", "./a.cjs" -> "./a.cts" when those extensions are
	// enabled or a transformer is configured.
	if remapped, ok := r.tsExtensionCandidates(target); ok {
		for _, cand := range remapped {
			exists, err := r.fileExists(cand)
			if err != nil {
				return "", err
			}

			if exists {
				return cand, nil
			}
		}
	}

	return "", ErrModuleNotFound
}

func (r *Registry) tsExtensionCandidates(target string) ([]string, bool) {
	hasTS := r.transformer != nil || slices.Contains(r.extensions, ".ts") ||
		slices.Contains(r.extensions, ".tsx") || slices.Contains(r.extensions, ".mts")
	if !hasTS {
		return nil, false
	}

	switch {
	case strings.HasSuffix(target, ".js"):
		base := strings.TrimSuffix(target, ".js")

		return []string{base + ".ts", base + ".tsx"}, true
	case strings.HasSuffix(target, ".mjs"):
		base := strings.TrimSuffix(target, ".mjs")

		return []string{base + ".mts"}, true
	case strings.HasSuffix(target, ".cjs"):
		base := strings.TrimSuffix(target, ".cjs")

		return []string{base + ".cts"}, true
	}

	return nil, false
}

func (r *Registry) resolveAsDirectory(dir string, mode resolveMode) (string, error) {
	pkgPath := joinVirtualPath(dir, "package.json")

	pkgData, err := r.readFile(pkgPath)
	if err != nil && !isNotExist(err) {
		return "", err
	}

	if err == nil {
		pkg, parseErr := parsePackageJSON(pkgData)
		if parseErr != nil {
			return "", fmt.Errorf("%s: %w", pkgPath, parseErr)
		}

		if pkg.HasExp {
			return r.resolvePackageExports(dir, ".", pkg.Exports, mode)
		}

		if id, ok, entryErr := r.resolvePackageEntry(dir, pkg, mode); entryErr != nil {
			return "", entryErr
		} else if ok {
			return id, nil
		}
	}

	return r.resolveIndex(dir)
}

func (r *Registry) resolvePackageEntry(dir string, pkg packageJSON, mode resolveMode) (string, bool, error) {
	entries := make([]string, 0, 2)
	if mode == modeESM && pkg.Module != "" {
		entries = append(entries, pkg.Module)
	}

	if pkg.Main != "" {
		entries = append(entries, pkg.Main)
	}

	for _, entry := range entries {
		target := joinVirtualPath(dir, entry)
		if !isWithinDir(dir, target) {
			continue
		}

		if id, err := r.resolveAsFile(target); err == nil {
			return id, true, nil
		} else if !isNotExist(err) {
			return "", false, err
		}

		if id, err := r.resolveIndex(target); err == nil {
			return id, true, nil
		} else if !isNotExist(err) {
			return "", false, err
		}
	}

	return "", false, nil
}

func (r *Registry) resolveIndex(dir string) (string, error) {
	for _, ext := range r.extensions {
		cand := joinVirtualPath(dir, "index"+ext)

		exists, err := r.fileExists(cand)
		if err != nil {
			return "", err
		}

		if exists {
			return cand, nil
		}
	}

	return "", ErrModuleNotFound
}

func (r *Registry) resolveBareSpecifier(specifier, parentDir string, mode resolveMode) (string, error) {
	pkgName, subpath, ok := splitPackageSpecifier(specifier)
	if !ok {
		return "", ErrModuleNotFound
	}

	for _, dir := range r.bareSearchDirs(parentDir) {
		id, found, err := r.resolveBareInDir(dir, specifier, pkgName, subpath, mode)
		if err != nil {
			return "", err
		}

		if found {
			return id, nil
		}
	}

	return "", ErrModuleNotFound
}

func (r *Registry) resolveBareInDir(
	dir, specifier, pkgName, subpath string, mode resolveMode,
) (string, bool, error) {
	pkgDir := joinVirtualPath(dir, pkgName)
	pkgPath := joinVirtualPath(pkgDir, "package.json")

	pkgData, err := r.readFile(pkgPath)
	if err != nil && !isNotExist(err) {
		return "", false, err
	}

	if err == nil {
		return r.resolvePackageInDir(pkgDir, pkgPath, pkgData, subpath, mode)
	}

	// No package.json at pkgDir: probe direct file or directory index.
	directTarget := joinVirtualPath(dir, specifier)
	if id, fileErr := r.resolveAsFile(directTarget); fileErr == nil {
		return id, true, nil
	} else if !isNotExist(fileErr) {
		return "", false, fileErr
	}

	if id, idxErr := r.resolveIndex(directTarget); idxErr == nil {
		return id, true, nil
	} else if !isNotExist(idxErr) {
		return "", false, idxErr
	}

	return "", false, nil
}

func (r *Registry) resolvePackageInDir(
	pkgDir, pkgPath string, pkgData []byte, subpath string, mode resolveMode,
) (string, bool, error) {
	pkg, parseErr := parsePackageJSON(pkgData)
	if parseErr != nil {
		return "", false, fmt.Errorf("%s: %w", pkgPath, parseErr)
	}

	if pkg.HasExp {
		id, expErr := r.resolvePackageExports(pkgDir, subpath, pkg.Exports, mode)

		return id, expErr == nil, expErr
	}

	if subpath == "." {
		if id, ok, entryErr := r.resolvePackageEntry(pkgDir, pkg, mode); entryErr != nil {
			return "", false, entryErr
		} else if ok {
			return id, true, nil
		}

		if id, idxErr := r.resolveIndex(pkgDir); idxErr == nil {
			return id, true, nil
		} else if !isNotExist(idxErr) {
			return "", false, idxErr
		}

		return "", false, nil
	}

	subTarget := joinVirtualPath(pkgDir, subpath)
	if !isWithinDir(pkgDir, subTarget) {
		return "", false, ErrModuleNotFound
	}

	if id, subErr := r.resolveFileOrDir(subTarget, mode); subErr == nil {
		return id, true, nil
	} else if !isNotExist(subErr) {
		return "", false, subErr
	}

	return "", false, nil
}

const nodeModulesDir = "node_modules"

func (r *Registry) bareSearchDirs(parentDir string) []string {
	dirs := make([]string, 0, 4+len(r.globalFolders))
	cur := parentDir

	for {
		if path.Base(cur) != nodeModulesDir {
			dirs = append(dirs, joinVirtualPath(cur, nodeModulesDir))
		}

		if cur == "" || cur == "." || cur == "/" {
			break
		}

		next := path.Dir(cur)
		if next == cur {
			break
		}

		if next == "." {
			next = ""
		}

		cur = next
	}

	dirs = append(dirs, r.globalFolders...)

	return dirs
}

type exportBlockedError struct {
	pkgDir  string
	subpath string
}

func (e *exportBlockedError) Error() string {
	return fmt.Sprintf("%s: subpath %q is not exported by %s", ErrModuleNotFound, e.subpath, e.pkgDir)
}

func (e *exportBlockedError) Unwrap() error {
	return ErrModuleNotFound
}

func isExportBlocked(err error) bool {
	var blocked *exportBlockedError

	return errors.As(err, &blocked)
}

func (r *Registry) resolvePackageExports(
	pkgDir, subpath string, exports orderedJSON, mode resolveMode,
) (string, error) {
	conditions := exportConditions(mode)

	target, matched := matchExportsEntry(exports, subpath, conditions)
	if !matched || !isValidExportTarget(target) {
		return "", &exportBlockedError{pkgDir: pkgDir, subpath: subpath}
	}

	resolvedTarget := joinVirtualPath(pkgDir, target)
	if !isWithinDir(pkgDir, resolvedTarget) {
		return "", &exportBlockedError{pkgDir: pkgDir, subpath: subpath}
	}

	return r.resolveAsFile(resolvedTarget)
}

func exportConditions(mode resolveMode) []string {
	if mode == modeESM {
		return []string{"import", "node", defaultKey}
	}

	return []string{"require", "node", defaultKey}
}

func matchExportsEntry(exports orderedJSON, subpath string, conditions []string) (string, bool) {
	switch exports.kind {
	case jsonNull:
		return "", false
	case jsonString:
		if subpath == "." {
			return exports.str, true
		}

		return "", false
	case jsonArray:
		if subpath != "." {
			return "", false
		}

		return resolveExportTarget(exports, conditions)
	case jsonObject:
		if isSubpathExportsMap(exports.fields) {
			return matchSubpathMap(exports.fields, subpath, conditions)
		}

		// Conditional root exports object (e.g., {"import": ..., "require": ...}).
		if subpath != "." {
			return "", false
		}

		return resolveExportTarget(exports, conditions)
	}

	return "", false
}

func isSubpathExportsMap(fields []orderedField) bool {
	for _, f := range fields {
		if strings.HasPrefix(f.key, ".") {
			return true
		}
	}

	return false
}

func matchSubpathMap(fields []orderedField, subpath string, conditions []string) (string, bool) {
	// Exact match first.
	for _, f := range fields {
		if f.key == subpath {
			return resolveExportTarget(f.val, conditions)
		}
	}

	// Pattern match with single "*" wildcard, longest prefix wins (Node spec).
	var (
		bestField  orderedField
		bestMatch  string
		bestPrefix int
		found      bool
	)

	for _, f := range fields {
		prefix, suffix, hasStar := strings.Cut(f.key, "*")
		if !hasStar || strings.Contains(suffix, "*") {
			continue
		}

		if len(subpath) < len(prefix)+len(suffix) {
			continue
		}

		if strings.HasPrefix(subpath, prefix) && strings.HasSuffix(subpath, suffix) {
			if !found || len(prefix) > bestPrefix {
				bestField = f
				bestMatch = subpath[len(prefix) : len(subpath)-len(suffix)]
				bestPrefix = len(prefix)
				found = true
			}
		}
	}

	if !found || hasTraversalSegment(bestMatch) {
		return "", false
	}

	target, ok := resolveExportTarget(bestField.val, conditions)
	if !ok {
		return "", false
	}

	return strings.ReplaceAll(target, "*", bestMatch), true
}

func resolveExportTarget(val orderedJSON, conditions []string) (string, bool) {
	switch val.kind {
	case jsonNull:
		return "", false
	case jsonString:
		return val.str, true
	case jsonArray:
		for _, elem := range val.arr {
			if target, ok := resolveExportTarget(elem, conditions); ok {
				return target, true
			}
		}

		return "", false
	case jsonObject:
		for _, f := range val.fields {
			if slices.Contains(conditions, f.key) {
				if target, ok := resolveExportTarget(f.val, conditions); ok {
					return target, true
				}
			}
		}

		return "", false
	}

	return "", false
}

// nearestPackageType walks upward from dir to find the nearest package.json
// and returns its "type" field ("module", "commonjs", or "").
func (r *Registry) nearestPackageType(filePath string) (string, error) {
	cur := r.resolveParentDir(filePath)

	for {
		pkgPath := joinVirtualPath(cur, "package.json")

		data, err := r.readFile(pkgPath)
		if err == nil {
			pkg, parseErr := parsePackageJSON(data)
			if parseErr != nil {
				return "", fmt.Errorf("%s: %w", pkgPath, parseErr)
			}

			return pkg.Type, nil
		}

		if !isNotExist(err) {
			return "", err
		}

		if cur == "" || cur == "." || cur == "/" {
			return "", nil
		}

		next := path.Dir(cur)
		if next == cur {
			return "", nil
		}

		if next == "." {
			next = ""
		}

		cur = next
	}
}

func (r *Registry) fileExists(p string) (bool, error) {
	if r.loader != nil {
		_, err := r.loader(p)
		if err == nil {
			return true, nil
		}

		if !isNotExist(err) {
			return false, err
		}
	}

	if r.fsys != nil {
		fsPath, ok := toFSPath(p)
		if !ok {
			return false, nil
		}

		info, err := fs.Stat(r.fsys, fsPath)
		if err == nil {
			return !info.IsDir(), nil
		}

		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
			return false, nil
		}

		return false, fmt.Errorf("stat %s: %w", p, err)
	}

	return false, nil
}

func (r *Registry) readFile(p string) ([]byte, error) {
	if r.loader != nil {
		data, err := r.loader(p)
		if err == nil {
			return data, nil
		}

		if !isNotExist(err) {
			return nil, err
		}
	}

	if r.fsys != nil {
		fsPath, ok := toFSPath(p)
		if !ok {
			return nil, ErrModuleNotFound
		}

		f, err := r.fsys.Open(fsPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
				return nil, ErrModuleNotFound
			}

			return nil, fmt.Errorf("open %s: %w", p, err)
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", p, err)
		}

		if info.IsDir() {
			return nil, ErrModuleNotFound
		}

		data, err := io.ReadAll(f)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", p, err)
		}

		return data, nil
	}

	return nil, ErrModuleNotFound
}

func toFSPath(p string) (string, bool) {
	cleaned := strings.TrimPrefix(path.Clean(strings.ReplaceAll(p, "\\", "/")), "/")
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}

	if !fs.ValidPath(cleaned) {
		return "", false
	}

	return cleaned, true
}

func isRelativeSpecifier(spec string) bool {
	return spec == "." || spec == ".." ||
		strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../")
}

func splitPackageSpecifier(spec string) (pkgName, subpath string, ok bool) {
	spec = strings.ReplaceAll(spec, "\\", "/")
	parts := strings.Split(spec, "/")

	var subParts []string

	if strings.HasPrefix(spec, "@") {
		if len(parts) < 2 || parts[0] == "@" || parts[1] == "" ||
			parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
			return "", "", false
		}

		pkgName = parts[0] + "/" + parts[1]
		subParts = parts[2:]
	} else {
		if len(parts) == 0 || parts[0] == "" || parts[0] == "." || parts[0] == ".." {
			return "", "", false
		}

		pkgName = parts[0]
		subParts = parts[1:]
	}

	if len(subParts) == 0 {
		return pkgName, ".", true
	}

	for _, seg := range subParts {
		if seg == "" || seg == "." || seg == ".." || seg == nodeModulesDir {
			return "", "", false
		}
	}

	return pkgName, "./" + strings.Join(subParts, "/"), true
}

func isValidExportTarget(target string) bool {
	if !strings.HasPrefix(target, "./") {
		return false
	}

	return !hasTraversalSegment(strings.TrimPrefix(target, "./"))
}

func hasTraversalSegment(p string) bool {
	p = strings.ReplaceAll(p, "\\", "/")
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." || seg == nodeModulesDir {
			return true
		}
	}

	return false
}

func isWithinDir(dir, target string) bool {
	dir = path.Clean(strings.ReplaceAll(dir, "\\", "/"))
	target = path.Clean(strings.ReplaceAll(target, "\\", "/"))

	switch dir {
	case "", ".":
		return target != "" && target != ".." &&
			!strings.HasPrefix(target, "../") && !strings.HasPrefix(target, "/")
	case "/":
		return strings.HasPrefix(target, "/")
	default:
		return target == dir || strings.HasPrefix(target, dir+"/")
	}
}

func joinVirtualPath(dir, elem string) string {
	elem = strings.ReplaceAll(elem, "\\", "/")
	if dir == "" || dir == "." {
		cleaned := path.Clean(elem)
		if cleaned == "." {
			return ""
		}

		return cleaned
	}

	return path.Clean(dir + "/" + elem)
}

func isNotExist(err error) bool {
	return errors.Is(err, ErrModuleNotFound) || errors.Is(err, fs.ErrNotExist)
}

func notFoundError(specifier, parentPath string) error {
	if parentPath != "" && !strings.HasPrefix(parentPath, "<") {
		return fmt.Errorf("%w: %q (imported from %s)", ErrModuleNotFound, specifier, parentPath)
	}

	return fmt.Errorf("%w: %q", ErrModuleNotFound, specifier)
}
