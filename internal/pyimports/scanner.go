package pyimports

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Options configures static Python import resolution within a repository.
type Options struct {
	RepoRoot    string
	SearchRoots []string // e.g. rootdir, pytest pythonpath, editable package roots
}

// ImportSpec represents a parsed `import` or `from ... import ...` statement.
type ImportSpec struct {
	Level  int      // 0 for absolute, >=1 for relative (number of leading dots)
	Module string   // dotted module path (empty for `from . import a`)
	Names  []string // imported names in `from ... import ...` (empty for `import ...`)
}

const (
	statUnknown uint8 = iota
	statMissing
	statFile
	statDir
)

type parseCacheKey struct {
	path string
	sum  [32]byte
}

type moduleNode struct {
	id      int
	absPath string
	relPath string
	once    sync.Once
	targets []*moduleNode
}

// Resolver caches file stats, realpaths, parsed imports (by path + content hash),
// and resolved module edges across multiple ResolveClosure calls in a single run.
// Safe for concurrent use.
type Resolver struct {
	repoRoot string
	roots    []string

	realMu    sync.RWMutex
	realCache map[string]string

	statMu    sync.RWMutex
	statCache map[string]uint8

	parseMu     sync.Mutex
	parsedCache map[parseCacheKey][]ImportSpec
	known       map[string][]ImportSpec

	nodeMu     sync.RWMutex
	nodeByPath map[string]*moduleNode
	nodes      []*moduleNode
}

// NewResolver constructs a reusable Resolver for static import closure queries.
func NewResolver(opts Options) *Resolver {
	r := &Resolver{
		realCache:   make(map[string]string),
		statCache:   make(map[string]uint8),
		parsedCache: make(map[parseCacheKey][]ImportSpec),
		nodeByPath:  make(map[string]*moduleNode),
	}
	r.repoRoot = r.realPathCached(opts.RepoRoot)
	r.roots = r.normalizeSearchRoots(opts.SearchRoots)
	return r
}

// ResolveClosure computes the transitive closure of repo-internal Python files statically
// imported by seedFiles (typically the test file and its conftest.py files).
// Returns sorted repo-relative slash paths (excluding the seed files unless imported by another).
func ResolveClosure(opts Options, seedFiles []string) []string {
	return NewResolver(opts).ResolveClosure(seedFiles)
}

// ResolveClosure computes the transitive closure of repo-internal Python files statically
// imported by seedFiles, reusing cached parses, path resolutions, and module edges.
func (r *Resolver) ResolveClosure(seedFiles []string) []string {
	seedIDs := make(map[int]struct{}, len(seedFiles))
	queue := make([]*moduleNode, 0, len(seedFiles))

	visited := make([]bool, 64)
	markVisited := func(id int) bool {
		if id >= len(visited) {
			grown := make([]bool, maxInt(id+1, len(visited)*2))
			copy(grown, visited)
			visited = grown
		}
		if visited[id] {
			return false
		}
		visited[id] = true
		return true
	}

	for _, s := range seedFiles {
		rp := r.realPathCached(s)
		if rp == "" {
			continue
		}
		n := r.getOrCreateNode(rp)
		seedIDs[n.id] = struct{}{}
		if markVisited(n.id) {
			queue = append(queue, n)
		}
	}

	var out []string
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		r.ensureTargets(cur)
		for _, t := range cur.targets {
			if !markVisited(t.id) {
				continue
			}
			if _, isSeed := seedIDs[t.id]; !isSeed {
				out = append(out, t.relPath)
			}
			queue = append(queue, t)
		}
	}

	sort.Strings(out)
	return out
}

// ParsedCount returns the number of unique (path, content-hash) module parses performed by r.
func (r *Resolver) ParsedCount() int {
	r.parseMu.Lock()
	defer r.parseMu.Unlock()
	return len(r.parsedCache)
}

func (r *Resolver) getOrCreateNode(absRealPath string) *moduleNode {
	r.nodeMu.RLock()
	n, ok := r.nodeByPath[absRealPath]
	r.nodeMu.RUnlock()
	if ok {
		return n
	}

	r.nodeMu.Lock()
	defer r.nodeMu.Unlock()
	if n, ok := r.nodeByPath[absRealPath]; ok {
		return n
	}
	n = &moduleNode{
		id:      len(r.nodes),
		absPath: absRealPath,
		relPath: relSlash(r.repoRoot, absRealPath),
	}
	r.nodes = append(r.nodes, n)
	r.nodeByPath[absRealPath] = n
	return n
}

func (r *Resolver) ensureTargets(node *moduleNode) {
	node.once.Do(func() {
		if specs, ok := r.knownImports(node.absPath); ok {
			r.setTargets(node, specs)
			return
		}
		data, err := os.ReadFile(node.absPath)
		if err != nil {
			return
		}
		specs := r.parseImportsCached(node.absPath, data)
		r.setTargets(node, specs)
	})
}

func (r *Resolver) setTargets(node *moduleNode, specs []ImportSpec) {
	if len(specs) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(specs))
	targets := make([]*moduleNode, 0, len(specs))
	for _, spec := range specs {
		resolved := r.resolveSpec(node.absPath, spec)
		for _, t := range resolved {
			if !isInsideRepo(r.repoRoot, t) || isIgnoredPath(t) {
				continue
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			targets = append(targets, r.getOrCreateNode(t))
		}
	}
	node.targets = targets
}

// SetKnownImports records imports already parsed for absPath. ResolveClosure
// uses them and does not read the file. The caller parsed them from the same
// bytes the hasher hashed.
func (r *Resolver) SetKnownImports(absPath string, specs []ImportSpec) {
	if r == nil || absPath == "" {
		return
	}
	r.parseMu.Lock()
	defer r.parseMu.Unlock()
	if r.known == nil {
		r.known = make(map[string][]ImportSpec)
	}
	copied := append([]ImportSpec(nil), specs...)
	r.known[absPath] = copied
}

func (r *Resolver) knownImports(absPath string) ([]ImportSpec, bool) {
	if r == nil {
		return nil, false
	}
	r.parseMu.Lock()
	defer r.parseMu.Unlock()
	specs, ok := r.known[absPath]
	return specs, ok
}

func (r *Resolver) parseImportsCached(absPath string, data []byte) []ImportSpec {
	key := parseCacheKey{path: absPath, sum: sha256.Sum256(data)}
	r.parseMu.Lock()
	if specs, ok := r.parsedCache[key]; ok {
		r.parseMu.Unlock()
		return specs
	}
	r.parseMu.Unlock()

	specs := ParseImports(data)

	r.parseMu.Lock()
	r.parsedCache[key] = specs
	r.parseMu.Unlock()
	return specs
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ParseImports extracts import statements from Python source bytes, ignoring comments
// and string literals and supporting multi-line parenthesized and backslash-continued imports.
func ParseImports(src []byte) []ImportSpec {
	tokens := lexSimplePython(src)
	var specs []ImportSpec

	i := 0
	for i < len(tokens) {
		tok := tokens[i]
		// Only recognize top-level or indented statement starts (after SOL or ';').
		if tok.kind != tokWord {
			i++
			continue
		}
		isStmtStart := i == 0 || tokens[i-1].kind == tokSep
		if !isStmtStart {
			i++
			continue
		}
		if tok.val == "import" {
			next, parsed := parseImportStmt(tokens, i+1)
			specs = append(specs, parsed...)
			i = next
			continue
		}
		if tok.val == "from" {
			next, parsed := parseFromStmt(tokens, i+1)
			if parsed != nil {
				specs = append(specs, *parsed)
			}
			i = next
			continue
		}
		i++
	}
	return specs
}

func parseImportStmt(tokens []pyTok, i int) (int, []ImportSpec) {
	var specs []ImportSpec
	for i < len(tokens) && tokens[i].kind != tokSep {
		var parts []string
		for i < len(tokens) && tokens[i].kind == tokWord {
			parts = append(parts, tokens[i].val)
			i++
			if i < len(tokens) && tokens[i].kind == tokDot {
				i++
				continue
			}
			break
		}
		if len(parts) > 0 {
			specs = append(specs, ImportSpec{Module: strings.Join(parts, ".")})
		}
		// Skip optional `as alias`
		if i < len(tokens) && tokens[i].kind == tokWord && tokens[i].val == "as" {
			i += 2
		}
		if i < len(tokens) && tokens[i].kind == tokComma {
			i++
			continue
		}
		// Advance to end of statement if unexpected tokens appear.
		for i < len(tokens) && tokens[i].kind != tokSep && tokens[i].kind != tokComma {
			i++
		}
		if i < len(tokens) && tokens[i].kind == tokComma {
			i++
		}
	}
	return i, specs
}

func parseFromStmt(tokens []pyTok, i int) (int, *ImportSpec) {
	level := 0
	for i < len(tokens) && tokens[i].kind == tokDot {
		level++
		i++
	}
	var modParts []string
	for i < len(tokens) && tokens[i].kind == tokWord && tokens[i].val != "import" {
		modParts = append(modParts, tokens[i].val)
		i++
		if i < len(tokens) && tokens[i].kind == tokDot {
			i++
			continue
		}
		break
	}
	if i >= len(tokens) || tokens[i].kind != tokWord || tokens[i].val != "import" {
		return skipToStmtEnd(tokens, i), nil
	}
	i++ // skip "import"

	var names []string
	for i < len(tokens) && tokens[i].kind != tokSep {
		if tokens[i].kind == tokWord {
			name := tokens[i].val
			i++
			if i < len(tokens) && tokens[i].kind == tokWord && tokens[i].val == "as" {
				i++
				if i < len(tokens) && tokens[i].kind == tokWord {
					i++
				}
			}
			if name != "*" {
				names = append(names, name)
			}
			continue
		}
		i++
	}
	if level == 0 && len(modParts) == 0 {
		return i, nil
	}
	return i, &ImportSpec{
		Level:  level,
		Module: strings.Join(modParts, "."),
		Names:  names,
	}
}

func skipToStmtEnd(tokens []pyTok, i int) int {
	for i < len(tokens) && tokens[i].kind != tokSep {
		i++
	}
	return i
}

type pyTokKind int

const (
	tokWord pyTokKind = iota
	tokDot
	tokComma
	tokSep
	tokOther
)

type pyTok struct {
	kind pyTokKind
	val  string
}

func lexSimplePython(src []byte) []pyTok {
	var out []pyTok
	parenDepth := 0
	i := 0
	for i < len(src) {
		b := src[i]
		if b == ' ' || b == '\t' || b == '\f' {
			i++
			continue
		}
		if b == '#' {
			for i < len(src) && src[i] != '\n' && src[i] != '\r' {
				i++
			}
			continue
		}
		if b == '\\' {
			i++
			if i < len(src) && src[i] == '\r' {
				i++
			}
			if i < len(src) && src[i] == '\n' {
				i++
			}
			continue
		}
		if b == '\r' || b == '\n' {
			i++
			if parenDepth == 0 {
				if len(out) > 0 && out[len(out)-1].kind != tokSep {
					out = append(out, pyTok{kind: tokSep})
				}
			}
			continue
		}
		if b == ';' {
			i++
			if parenDepth == 0 && len(out) > 0 && out[len(out)-1].kind != tokSep {
				out = append(out, pyTok{kind: tokSep})
			}
			continue
		}
		if b == '(' || b == '[' || b == '{' {
			parenDepth++
			i++
			continue
		}
		if b == ')' || b == ']' || b == '}' {
			if parenDepth > 0 {
				parenDepth--
			}
			i++
			continue
		}
		if b == '\'' || b == '"' {
			i = skipSimpleString(src, i)
			out = append(out, pyTok{kind: tokOther})
			continue
		}
		if b == '.' {
			// Handle `...` (ellipsis) as three dots or single dot; `from ...pkg` has consecutive dots.
			out = append(out, pyTok{kind: tokDot})
			i++
			continue
		}
		if b == ',' {
			out = append(out, pyTok{kind: tokComma})
			i++
			continue
		}
		if isWordStart(b) {
			start := i
			i++
			for i < len(src) && isWordCont(src[i]) {
				i++
			}
			word := string(src[start:i])
			if i < len(src) && (src[i] == '\'' || src[i] == '"') && isStrPrefix(word) {
				i = skipSimpleString(src, i)
				out = append(out, pyTok{kind: tokOther})
				continue
			}
			out = append(out, pyTok{kind: tokWord, val: word})
			continue
		}
		out = append(out, pyTok{kind: tokOther})
		i++
	}
	return out
}

func skipSimpleString(src []byte, pos int) int {
	quote := src[pos]
	triple := pos+2 < len(src) && src[pos+1] == quote && src[pos+2] == quote
	if triple {
		pos += 3
	} else {
		pos++
	}
	for pos < len(src) {
		b := src[pos]
		if b == '\\' {
			pos += 2
			continue
		}
		if !triple && (b == '\n' || b == '\r') {
			return pos
		}
		if b == quote {
			if !triple {
				return pos + 1
			}
			if pos+2 < len(src) && src[pos+1] == quote && src[pos+2] == quote {
				return pos + 3
			}
		}
		pos++
	}
	return pos
}

func isWordStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isWordCont(b byte) bool {
	return isWordStart(b) || (b >= '0' && b <= '9')
}

func isStrPrefix(w string) bool {
	switch strings.ToLower(w) {
	case "r", "u", "b", "f", "t", "fr", "rf", "br", "rb", "ft", "tf":
		return true
	}
	return false
}

func (r *Resolver) resolveSpec(fromFile string, spec ImportSpec) []string {
	if spec.Level > 0 {
		baseDir := filepath.Dir(fromFile)
		for step := 1; step < spec.Level; step++ {
			baseDir = filepath.Dir(baseDir)
		}
		if !isInsideRepo(r.repoRoot, baseDir) {
			return nil
		}
		return r.resolveFromBase(baseDir, spec.Module, spec.Names)
	}

	var found []string
	// Try search roots in order; stop at the first root that owns the top-level package/module.
	for _, root := range r.roots {
		matches := r.resolveFromBase(root, spec.Module, spec.Names)
		if len(matches) > 0 {
			found = append(found, matches...)
			break
		}
	}
	return found
}

func (r *Resolver) resolveFromBase(baseDir, module string, names []string) []string {
	var parts []string
	if module != "" {
		parts = strings.Split(module, ".")
	}

	var files []string
	curDir := baseDir
	for idx, part := range parts {
		if part == "" {
			return nil
		}
		isLast := idx == len(parts)-1
		pkgInit := filepath.Join(curDir, part, "__init__.py")
		modFile := filepath.Join(curDir, part+".py")

		if !isLast {
			if r.fileExistsCached(pkgInit) {
				files = append(files, r.realPathCached(pkgInit))
				curDir = filepath.Join(curDir, part)
				continue
			}
			if r.dirExistsCached(filepath.Join(curDir, part)) {
				// Namespace package directory without __init__.py
				curDir = filepath.Join(curDir, part)
				continue
			}
			return nil
		}

		// Last segment of `module`
		matchedMod := false
		if r.fileExistsCached(pkgInit) {
			files = append(files, r.realPathCached(pkgInit))
			matchedMod = true
			// Check if any `from pkg import name` refers to a submodule `pkg/name.py` or `pkg/name/__init__.py`.
			pkgDir := filepath.Join(curDir, part)
			for _, n := range names {
				files = append(files, r.resolveModuleLeaf(pkgDir, n)...)
			}
		}
		if r.fileExistsCached(modFile) {
			files = append(files, r.realPathCached(modFile))
			matchedMod = true
		}
		if !matchedMod && r.dirExistsCached(filepath.Join(curDir, part)) {
			// Namespace package for `from ns import submod`
			pkgDir := filepath.Join(curDir, part)
			for _, n := range names {
				files = append(files, r.resolveModuleLeaf(pkgDir, n)...)
			}
		}
		return files
	}

	// `from . import a, b` (empty module, level >= 1)
	if len(parts) == 0 {
		if initFile := filepath.Join(baseDir, "__init__.py"); r.fileExistsCached(initFile) {
			files = append(files, r.realPathCached(initFile))
		}
		for _, n := range names {
			files = append(files, r.resolveModuleLeaf(baseDir, n)...)
		}
	}
	return files
}

func (r *Resolver) resolveModuleLeaf(dir, name string) []string {
	var out []string
	if subInit := filepath.Join(dir, name, "__init__.py"); r.fileExistsCached(subInit) {
		out = append(out, r.realPathCached(subInit))
	}
	if subMod := filepath.Join(dir, name+".py"); r.fileExistsCached(subMod) {
		out = append(out, r.realPathCached(subMod))
	}
	return out
}

func (r *Resolver) normalizeSearchRoots(roots []string) []string {
	seen := make(map[string]struct{}, len(roots)+1)
	var out []string
	add := func(dir string) {
		rp := r.realPathCached(dir)
		if rp == "" || !r.dirExistsCached(rp) {
			return
		}
		if !isInsideRepo(r.repoRoot, rp) {
			return
		}
		if _, ok := seen[rp]; ok {
			return
		}
		seen[rp] = struct{}{}
		out = append(out, rp)
	}
	for _, root := range roots {
		add(root)
	}
	add(r.repoRoot)
	return out
}

func (r *Resolver) realPathCached(p string) string {
	if p == "" {
		return ""
	}
	r.realMu.RLock()
	if rp, ok := r.realCache[p]; ok {
		r.realMu.RUnlock()
		return rp
	}
	r.realMu.RUnlock()

	rp := realPath(p)
	r.realMu.Lock()
	r.realCache[p] = rp
	r.realMu.Unlock()
	return rp
}

func (r *Resolver) statCached(p string) uint8 {
	r.statMu.RLock()
	st := r.statCache[p]
	r.statMu.RUnlock()
	if st != statUnknown {
		return st
	}
	info, err := os.Stat(p)
	if err != nil {
		st = statMissing
	} else if info.IsDir() {
		st = statDir
	} else {
		st = statFile
	}
	r.statMu.Lock()
	r.statCache[p] = st
	r.statMu.Unlock()
	return st
}

func (r *Resolver) fileExistsCached(p string) bool {
	return r.statCached(p) == statFile
}

func (r *Resolver) dirExistsCached(p string) bool {
	return r.statCached(p) == statDir
}

func isInsideRepo(repoRoot, path string) bool {
	rel, err := filepath.Rel(repoRoot, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isIgnoredPath(path string) bool {
	slash := "/" + filepath.ToSlash(path) + "/"
	for _, seg := range []string{"/__pycache__/", "/.venv/", "/venv/", "/site-packages/", "/.git/", "/.pytest_cache/"} {
		if strings.Contains(slash, seg) {
			return true
		}
	}
	return false
}

func realPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if rp, err := filepath.EvalSymlinks(abs); err == nil {
		return rp
	}
	return abs
}

func relSlash(base, target string) string {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return filepath.ToSlash(target)
	}
	return filepath.ToSlash(rel)
}
