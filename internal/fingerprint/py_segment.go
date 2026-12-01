package fingerprint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
)

// segHashPrefix tags a skeleton or function-body digest. It is distinct from
// the whole-file norm- hash so a fallback is never confused with a segment.
const segHashPrefix = "seg-py-v1:"

// FuncBody is one def / async def at any nesting depth. Line is the identity
// line: the line of the first decorator when the function is decorated,
// otherwise the line of the def keyword. CPython 3.8+ stores that line in
// co_firstlineno (see cpython Lib/test/test_code.py and compile.c, where the
// code object's firstlineno is the line of the first decorator).
type FuncBody struct {
	Line     int
	Qual     string
	Hash     string
	HasYield bool
}

// ModuleSegments is a comment/blank/docstring-insensitive split of one module.
type ModuleSegments struct {
	SkeletonHash string
	Bodies       []FuncBody
}

// SegmentPython splits src into a skeleton and one body per def / async def.
// Any lexical or structural doubt returns an error so the caller can fall
// back to the whole-file hash. Lambdas are not separate entries.
//
// A nested function's body is excluded from its parent's body hash. The nested
// def line and its signature stay in the parent. Decorators, signatures,
// defaults, annotations, class bodies outside method bodies, and module-level
// code stay in the skeleton. A plain def whose own body contains yield or
// yield from adds a flag to the skeleton, keyed by co_qualname, so turning it
// into a generator changes the skeleton hash. await is not flagged: it is
// only legal inside async def, and the async keyword is already in the
// skeleton (or in the enclosing body, for a nested async def).
//
// Nothing written into a skeleton or body hash is a line number, a column, or
// any other absolute position. Positions are diagnostic only. Identity is
// co_qualname (Python 3.11+): a comment or blank line shifts every line and
// must not change a key. Line is kept as the CPython 3.8+ co_firstlineno
// (first decorator line, else the def line) for diagnostics and the
// cross-check. Two functions with the same qualname are an error so the
// caller falls back to the whole-file hash.
func SegmentPython(src []byte) (ModuleSegments, error) {
	if mixedIndent(src) {
		return ModuleSegments{}, fmt.Errorf("tabs mixed with spaces")
	}
	toks, ok, reason := tokenizePython(src)
	if !ok {
		return ModuleSegments{}, fmt.Errorf("lexer: %s", reason)
	}
	toks = insertDedents(toks)
	if toks == nil {
		return ModuleSegments{}, fmt.Errorf("inconsistent indentation")
	}
	return segmentTokens(toks)
}

// BodyByLine indexes bodies by their diagnostic co_firstlineno.
func (m ModuleSegments) BodyByLine() map[int]FuncBody {
	out := make(map[int]FuncBody, len(m.Bodies))
	for _, b := range m.Bodies {
		out[b.Line] = b
	}
	return out
}

// BodyByQual indexes bodies by co_qualname. A duplicate qualname is reported
// by SegmentPython as an error, so a successful segment has one entry each.
func (m ModuleSegments) BodyByQual() map[string]FuncBody {
	out := make(map[string]FuncBody, len(m.Bodies))
	for _, b := range m.Bodies {
		out[b.Qual] = b
	}
	return out
}

type segBuf struct {
	buf bytes.Buffer
}

func (w *segBuf) tok(t pyTok) {
	if t.Kind == pyTokNewline || t.Kind == pyTokDedent {
		return
	}
	if w.buf.Len() > 0 && w.buf.Bytes()[w.buf.Len()-1] != '\n' && w.buf.Bytes()[w.buf.Len()-1] != ' ' {
		w.buf.WriteByte(' ')
	}
	w.buf.WriteString(t.Text)
}

func (w *segBuf) nl() {
	if w.buf.Len() == 0 || w.buf.Bytes()[w.buf.Len()-1] != '\n' {
		w.buf.WriteByte('\n')
	}
}

func (w *segBuf) raw(s string) {
	w.buf.WriteString(s)
}

func (w *segBuf) hash() string {
	sum := sha256.Sum256(w.buf.Bytes())
	return segHashPrefix + hex.EncodeToString(sum[:])
}

// blockKind is a syntactic suite opened by a colon.
type blockKind uint8

const (
	blockModule blockKind = iota
	blockFunc
	blockClass
)

// A block's indent is unknown until its first statement. -1 means "not yet".
const indentUnknown = -1

type block struct {
	kind       blockKind
	name       string
	qual       string
	identLine  int
	indent     int
	docPending bool
	body       segBuf
	hasYield   bool
	// headerEnded is set once the suite colon has been written into the parent.
	headerEnded bool
}

func segmentTokens(toks []pyTok) (ModuleSegments, error) {
	root := &block{kind: blockModule, indent: 0, docPending: true, headerEnded: true}
	stack := []*block{root}
	var done []FuncBody

	indentStack := []int{0}
	atLineStart := true
	bracket := 0

	// Decorators seen since the last real statement. The first one's line is
	// the identity line of the next def or class (CPython 3.8+ co_firstlineno).
	var decoStart int // 0 = none

	write := func(t pyTok) {
		top := stack[len(stack)-1]
		if top.kind == blockFunc && top.headerEnded {
			top.body.tok(t)
			return
		}
		// Class bodies, other suites, and function signatures land in the
		// enclosing function body, or in the skeleton when none is open.
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i].kind == blockFunc && stack[i].headerEnded {
				stack[i].body.tok(t)
				return
			}
			if stack[i].kind == blockModule {
				stack[i].body.tok(t)
				return
			}
		}
	}

	writeAll := func(ts []pyTok) {
		for _, t := range ts {
			write(t)
		}
	}

	closeFinished := func(col int) error {
		// A statement at column col closes every suite whose indent is >= col.
		// Suites still waiting for their first statement (indent unknown) stay
		// open: this statement may be that body. An empty suite is rejected
		// later, on a dedent or at EOF, so a missing body is never guessed.
		for len(stack) > 1 {
			top := stack[len(stack)-1]
			if top.indent == indentUnknown || top.indent < col {
				return nil
			}
			if err := popBlock(&stack, &done); err != nil {
				return err
			}
		}
		return nil
	}

	i := 0
	for i < len(toks) {
		t := toks[i]

		if t.Kind == pyTokDedent {
			if len(indentStack) < 2 {
				return ModuleSegments{}, fmt.Errorf("dedent below module level")
			}
			indentStack = indentStack[:len(indentStack)-1]
			col := indentStack[len(indentStack)-1]
			if err := closeFinished(col + 1); err != nil {
				return ModuleSegments{}, err
			}
			i++
			continue
		}

		if t.Kind == pyTokNewline {
			if bracket == 0 {
				atLineStart = true
				for _, b := range stack {
					b.body.nl()
				}
			}
			i++
			continue
		}

		if atLineStart && bracket == 0 {
			atLineStart = false
			col := t.Col
			topIndent := indentStack[len(indentStack)-1]
			if col > topIndent {
				indentStack = append(indentStack, col)
			} else if col < topIndent {
				return ModuleSegments{}, fmt.Errorf("dedent not aligned at line %d", t.Line)
			}
			if err := closeFinished(col + 1); err != nil {
				return ModuleSegments{}, err
			}
			// The first statement of an open suite fixes its indent.
			for _, b := range stack {
				if b.indent == indentUnknown {
					b.indent = col
				}
			}
		}

		switch t.Kind {
		case pyTokLParen, pyTokLBrack, pyTokLBrace:
			bracket++
			// A call or subscript as the first statement is not a docstring.
			if stack[len(stack)-1].docPending && bracket == 1 {
				stack[len(stack)-1].docPending = false
			}
			write(t)
		case pyTokRParen, pyTokRBrack, pyTokRBrace:
			bracket--
			if bracket < 0 {
				return ModuleSegments{}, fmt.Errorf("unbalanced bracket at line %d", t.Line)
			}
			write(t)
		case pyTokAt:
			if bracket == 0 && decoStart == 0 {
				decoStart = t.Line
			}
			write(t)
		case pyTokIdent:
			if bracket == 0 && isDefOrClass(toks, i) {
				kw := t.Text
				header, colonIdx, next, err := readHeader(toks, i)
				if err != nil {
					return ModuleSegments{}, err
				}
				// A new statement ends any pending docstring of the current suite.
				stack[len(stack)-1].docPending = false

				// CPython 3.8+ co_firstlineno is the first decorator line.
				// decoStart is set on the first '@' and survives the NEWLINEs
				// between a decorator and the next decorator or def. A
				// non-decorator statement clears it.
				identLine := t.Line
				if (kw == "def" || kw == "async") && decoStart != 0 {
					identLine = decoStart
				}
				decoStart = 0

				writeAll(header)
				write(toks[colonIdx])

				kind := blockClass
				if kw == "def" || kw == "async" {
					kind = blockFunc
				}
				name := headerName(header)
				nb := &block{
					kind:        kind,
					name:        name,
					identLine:   identLine,
					indent:      indentUnknown,
					docPending:  true,
					headerEnded: true,
				}
				if kind == blockFunc {
					nb.qual = funcQual(stack, name)
				} else {
					nb.qual = classQual(stack, name)
				}
				// Same-line suite ("def f(): return 1", "class C: x = 1"):
				// there is no indent, so the rest of the logical line is the
				// suite and the block closes before the next statement.
				if next < len(toks) && toks[next].Kind != pyTokNewline && toks[next].Kind != pyTokDedent && toks[next].Line == t.Line {
					stack = append(stack, nb)
					j := next
					depth := 0
					for j < len(toks) && toks[j].Kind != pyTokNewline && toks[j].Kind != pyTokDedent {
						switch toks[j].Kind {
						case pyTokLParen, pyTokLBrack, pyTokLBrace:
							depth++
						case pyTokRParen, pyTokRBrack, pyTokRBrace:
							depth--
						}
						if depth == 0 && isDefOrClass(toks, j) {
							return ModuleSegments{}, fmt.Errorf("nested def on the same line at line %d", t.Line)
						}
						if kind == blockFunc && toks[j].Kind == pyTokIdent && isYield(toks, j) {
							markYield(stack)
						}
						if kind == blockFunc && toks[j].Kind == pyTokString && isDocstring(toks, j, depth) {
							j++
							continue
						}
						write(toks[j])
						j++
					}
					nb.docPending = false
					nb.indent = t.Col
					if kind == blockFunc {
						if err := popBlock(&stack, &done); err != nil {
							return ModuleSegments{}, err
						}
					} else if len(stack) > 0 && stack[len(stack)-1] == nb {
						stack = stack[:len(stack)-1]
					}
					i = j
					continue
				}
				stack = append(stack, nb)
				i = next
				continue
			}
			if bracket == 0 && isYield(toks, i) {
				markYield(stack)
			}
			if dropDocstring(stack, toks, i, bracket) {
				i = skipStringStmt(toks, i)
				continue
			}
			if bracket == 0 && !isDecoratorName(toks, i) {
				stack[len(stack)-1].docPending = false
				decoStart = 0
			}
			write(t)
		case pyTokString:
			if dropDocstring(stack, toks, i, bracket) {
				i = skipStringStmt(toks, i)
				continue
			}
			// A string inside a decorator call ("@dec('x')") is not a
			// statement. Clearing decoStart here would make the following
			// def use its own line instead of the first decorator line.
			if bracket == 0 && decoStart == 0 {
				stack[len(stack)-1].docPending = false
			}
			write(t)
		default:
			// NEWLINE, '.', '(', and the decorator name keep decoStart.
			// Anything else at depth 0 is a real statement and ends the
			// pending decorator, so a following def uses its own line.
			if bracket == 0 && t.Kind != pyTokColon && t.Kind != pyTokNewline && t.Text != "." && t.Text != "(" && t.Text != "," {
				decoStart = 0
				stack[len(stack)-1].docPending = false
			}
			write(t)
		}
		i++
	}
	if bracket != 0 {
		return ModuleSegments{}, fmt.Errorf("unclosed bracket at EOF")
	}
	for len(stack) > 1 && stack[len(stack)-1].indent == indentUnknown {
		return ModuleSegments{}, fmt.Errorf("suite without a body at line %d", stack[len(stack)-1].identLine)
	}
	if err := closeFinished(0); err != nil {
		return ModuleSegments{}, err
	}
	if len(stack) != 1 {
		return ModuleSegments{}, fmt.Errorf("unclosed block at EOF")
	}

	sort.Slice(done, func(a, b int) bool {
		if done[a].Line != done[b].Line {
			return done[a].Line < done[b].Line
		}
		return done[a].Qual < done[b].Qual
	})
	seenQual := map[string]int{}
	for _, b := range done {
		if b.Qual == "" {
			return ModuleSegments{}, fmt.Errorf("function without qualname at line %d", b.Line)
		}
		if prev, ok := seenQual[b.Qual]; ok {
			return ModuleSegments{}, fmt.Errorf("two functions share qualname %s (lines %d and %d)", b.Qual, prev, b.Line)
		}
		seenQual[b.Qual] = b.Line
	}
	return ModuleSegments{SkeletonHash: root.body.hash(), Bodies: done}, nil
}

func popBlock(stack *[]*block, done *[]FuncBody) error {
	s := *stack
	top := s[len(s)-1]
	*stack = s[:len(s)-1]
	if top.kind != blockFunc {
		return nil
	}
	if top.hasYield {
		// The flag lives only in the skeleton, identified by qualname. A
		// line number here would shift every later generator when any
		// earlier body grows, and every importer would rerun. A function
		// becoming a generator invalidates every importer, including one
		// that never executed it, while the body hash stays the statement
		// bytes. await is not flagged: async def already records it.
		(*stack)[0].body.raw("effect " + top.qual + " yield\n")
	}
	*done = append(*done, FuncBody{
		Line:     top.identLine,
		Qual:     top.qual,
		Hash:     top.body.hash(),
		HasYield: top.hasYield,
	})
	return nil
}

// isYield reports a yield or yield-from keyword. obj.yield is an attribute.
func isYield(toks []pyTok, i int) bool {
	if i >= len(toks) || toks[i].Kind != pyTokIdent || toks[i].Text != "yield" {
		return false
	}
	return !isAttribute(toks, i)
}

func markYield(stack []*block) {
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i].kind == blockFunc && stack[i].headerEnded {
			stack[i].hasYield = true
			return
		}
		if stack[i].kind == blockModule {
			return
		}
	}
}

func funcQual(stack []*block, name string) string {
	// CPython co_qualname inserts ".<locals>." between a function and a
	// function nested inside it. Class nesting is a plain dot
	// (Outer.Inner.m). A method is Class.method, not Class.<locals>.method.
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i].kind == blockFunc && stack[i].qual != "" {
			return stack[i].qual + ".<locals>." + name
		}
		if stack[i].kind == blockClass && stack[i].qual != "" {
			return stack[i].qual + "." + name
		}
	}
	return name
}

func classQual(stack []*block, name string) string {
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i].kind == blockClass && stack[i].qual != "" {
			return stack[i].qual + "." + name
		}
		if stack[i].kind == blockFunc && stack[i].qual != "" {
			return stack[i].qual + "." + name
		}
	}
	return name
}

// isDefOrClass reports whether toks[i] starts a def, async def, or class.
// async for / async with are ordinary statements: their bodies stay in the
// enclosing function (or the skeleton) and are not separate entries.
func isDefOrClass(toks []pyTok, i int) bool {
	switch toks[i].Text {
	case "def", "class":
		return true
	case "async":
		return peekIdent(toks, i) == "def"
	default:
		return false
	}
}

func peekIdent(toks []pyTok, i int) string {
	for j := i + 1; j < len(toks); j++ {
		k := toks[j].Kind
		if k == pyTokNewline || k == pyTokDedent {
			return ""
		}
		if k == pyTokIdent {
			return toks[j].Text
		}
		return ""
	}
	return ""
}

func headerName(header []pyTok) string {
	// def/class/async def: the name is the ident after the keyword.
	start := 0
	if len(header) > 0 && header[0].Kind == pyTokIdent && header[0].Text == "async" {
		start = 1
	}
	if start+1 < len(header) && header[start].Kind == pyTokIdent &&
		(header[start].Text == "def" || header[start].Text == "class") &&
		header[start+1].Kind == pyTokIdent {
		return header[start+1].Text
	}
	return ""
}

func isAttribute(toks []pyTok, i int) bool {
	return i > 0 && toks[i-1].Kind == pyTokOther && toks[i-1].Text == "."
}

func dropDocstring(stack []*block, toks []pyTok, i, bracket int) bool {
	top := stack[len(stack)-1]
	if !top.docPending || !isDocstring(toks, i, bracket) {
		return false
	}
	top.docPending = false
	return true
}

func isDocstring(toks []pyTok, i, bracket int) bool {
	if bracket != 0 || i >= len(toks) || toks[i].Kind != pyTokString {
		return false
	}
	if i > 0 {
		prev := toks[i-1].Kind
		if prev != pyTokNewline && prev != pyTokDedent {
			return false
		}
	}
	if i+1 < len(toks) {
		n := toks[i+1].Kind
		if n != pyTokNewline && n != pyTokDedent {
			return false
		}
	}
	return true
}

func skipStringStmt(toks []pyTok, i int) int {
	i++
	if i < len(toks) && toks[i].Kind == pyTokNewline {
		i++
	}
	return i
}

// readHeader consumes a compound-statement header starting at the keyword,
// through the colon that opens the suite. It returns the header tokens
// excluding that colon, the colon index, and the index after the colon.
//
// One-line suites ("def f(): return 1") are accepted: the colon is still the
// suite colon, and the statement after it stays in the body.
func readHeader(toks []pyTok, kw int) (header []pyTok, colon int, next int, err error) {
	depth := 0
	for j := kw; j < len(toks); j++ {
		switch toks[j].Kind {
		case pyTokLParen, pyTokLBrack, pyTokLBrace:
			depth++
		case pyTokRParen, pyTokRBrack, pyTokRBrace:
			depth--
			if depth < 0 {
				return nil, 0, 0, fmt.Errorf("unbalanced bracket in header at line %d", toks[j].Line)
			}
		case pyTokColon:
			if depth == 0 {
				return toks[kw:j], j, j + 1, nil
			}
		case pyTokNewline:
			if depth == 0 {
				return nil, 0, 0, fmt.Errorf("header without colon at line %d", toks[kw].Line)
			}
		case pyTokDedent:
			return nil, 0, 0, fmt.Errorf("header interrupted at line %d", toks[kw].Line)
		}
	}
	return nil, 0, 0, fmt.Errorf("header without colon at line %d", toks[kw].Line)
}

// insertDedents turns column decreases into explicit dedent tokens. A dedent
// that does not land on an open indent level returns nil (inconsistent indent).
func insertDedents(toks []pyTok) []pyTok {
	var out []pyTok
	stack := []int{0}
	atStart := true
	bracket := 0
	for _, t := range toks {
		if t.Kind == pyTokNewline {
			if bracket == 0 {
				atStart = true
			}
			out = append(out, t)
			continue
		}
		switch t.Kind {
		case pyTokLParen, pyTokLBrack, pyTokLBrace:
			bracket++
		case pyTokRParen, pyTokRBrack, pyTokRBrace:
			if bracket > 0 {
				bracket--
			}
		}
		if atStart && bracket == 0 {
			atStart = false
			col := t.Col
			if col > stack[len(stack)-1] {
				stack = append(stack, col)
			} else if col < stack[len(stack)-1] {
				for len(stack) > 1 && stack[len(stack)-1] > col {
					stack = stack[:len(stack)-1]
					out = append(out, pyTok{Kind: pyTokDedent, Line: t.Line, Col: col})
				}
				if stack[len(stack)-1] != col {
					return nil
				}
			}
		}
		out = append(out, t)
	}
	for len(stack) > 1 {
		stack = stack[:len(stack)-1]
		line := -1
		if len(toks) > 0 {
			line = toks[len(toks)-1].Line
		}
		out = append(out, pyTok{Kind: pyTokDedent, Line: line, Col: 0})
	}
	return out
}

// isDecoratorName reports whether toks[i] is the name of a decorator that
// has not yet reached its def. Used so "dec" in "@dec" does not clear the
// pending decorator line.
func isDecoratorName(toks []pyTok, i int) bool {
	for j := i - 1; j >= 0; j-- {
		switch toks[j].Kind {
		case pyTokNewline:
			continue
		case pyTokOther:
			if toks[j].Text == "." {
				continue
			}
			return false
		case pyTokAt:
			return true
		default:
			return false
		}
	}
	return false
}

// mixedIndent reports whether the file mixes tabs and spaces in indentation.
// A file that uses only tabs or only spaces is accepted. A block that uses
// a tab on one line and spaces on another is an error: CPython rejects it,
// and guessing a column would drop a dependency.
func mixedIndent(src []byte) bool {
	var levels []indentKind
	lineStart := true
	var kind indentKind
	for i := 0; i < len(src); i++ {
		b := src[i]
		if b == '\n' || b == '\r' {
			if lineStart && kind != indentNone {
				levels = append(levels, kind)
			}
			lineStart = true
			kind = indentNone
			continue
		}
		if !lineStart {
			continue
		}
		switch b {
		case ' ':
			if kind == indentTab {
				return true
			}
			kind = indentSpace
		case '\t':
			if kind == indentSpace {
				return true
			}
			kind = indentTab
		default:
			lineStart = false
			if kind != indentNone {
				levels = append(levels, kind)
			}
		}
	}
	if lineStart && kind != indentNone {
		levels = append(levels, kind)
	}
	var seen indentKind
	for _, k := range levels {
		if k == indentNone {
			continue
		}
		if seen == indentNone {
			seen = k
			continue
		}
		if seen != k {
			return true
		}
	}
	return false
}

type indentKind uint8

const (
	indentNone indentKind = iota
	indentSpace
	indentTab
)
