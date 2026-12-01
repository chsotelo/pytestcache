package fingerprint

import (
	"bytes"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NormalizeResult holds the outcome of comment- and blank-line-insensitive Python normalization.
type NormalizeResult struct {
	Data   []byte
	OK     bool
	Reason string
}

// IsNormalizableExt reports whether path has a Python source extension supported by the lexer.
func IsNormalizableExt(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".py" || ext == ".pyi"
}

// NormalizeSource strips comments and blank lines from Python source while preserving
// strings, f-strings, line continuations, and indentation. On any lexical ambiguity or
// error it returns OK=false so callers fall back to raw file hashing.
func NormalizeSource(path string, src []byte) NormalizeResult {
	if !IsNormalizableExt(path) {
		return NormalizeResult{OK: false, Reason: "unsupported extension"}
	}
	return NormalizePython(src)
}

// NormalizePython normalizes Python source bytes, stripping comments and blank lines.
func NormalizePython(src []byte) NormalizeResult {
	if !utf8.Valid(src) {
		return NormalizeResult{OK: false, Reason: "invalid utf-8"}
	}
	l := pyLexer{src: src, lineNum: 1}
	return l.run()
}

// pyTokKind classifies a code token emitted by the shared Python lexer.
// Whitespace, comments and blank lines are not emitted.
type pyTokKind uint8

const (
	pyTokOther pyTokKind = iota
	pyTokIdent
	pyTokString
	pyTokNewline
	pyTokColon
	pyTokAt
	pyTokLParen
	pyTokRParen
	pyTokLBrack
	pyTokRBrack
	pyTokLBrace
	pyTokRBrace
	pyTokDedent
)

// pyTok is one logical token from the shared lexer. Text is the source slice
// (strings keep their original bytes, including prefixes). Line is 1-based.
// Col is the 0-based column of the first byte, counted in the raw source
// (tabs count as 1) so it matches CPython's indent measurement.
type pyTok struct {
	Kind pyTokKind
	Text string
	Line int
	Col  int
}

type pyLexer struct {
	src                    []byte
	pos                    int
	lineNum                int
	lineStart              int
	bracketDepth           int
	prevEndedWithBackslash bool
	out                    bytes.Buffer
	emit                   func(pyTok) bool
}

// tokenizePython runs the shared lexer and returns every code token.
// On any lexical doubt it returns ok=false and a reason, matching NormalizePython.
func tokenizePython(src []byte) ([]pyTok, bool, string) {
	if !utf8.Valid(src) {
		return nil, false, "invalid utf-8"
	}
	var toks []pyTok
	l := pyLexer{
		src:     src,
		lineNum: 1,
		emit: func(t pyTok) bool {
			toks = append(toks, t)
			return true
		},
	}
	res := l.run()
	if !res.OK {
		return nil, false, res.Reason
	}
	return toks, true, ""
}

func (l *pyLexer) run() NormalizeResult {
	// Skip UTF-8 BOM if present; keep line numbering consistent.
	if bytes.HasPrefix(l.src, []byte{0xEF, 0xBB, 0xBF}) {
		l.pos = 3
		l.lineStart = 3
	}

	var lineBuf bytes.Buffer
	hasCode := false

	flushLine := func(endedWithBackslash bool) (NormalizeResult, bool) {
		if !hasCode {
			if l.prevEndedWithBackslash {
				return NormalizeResult{OK: false, Reason: "blank or comment line after backslash continuation"}, false
			}
			lineBuf.Reset()
			return NormalizeResult{}, true
		}
		trimmed := trimRightHorizontalSpace(lineBuf.Bytes())
		l.out.Write(trimmed)
		l.out.WriteByte('\n')
		lineBuf.Reset()
		hasCode = false
		l.prevEndedWithBackslash = endedWithBackslash
		if l.emit != nil && !l.emit(pyTok{Kind: pyTokNewline, Line: l.lineNum}) {
			return NormalizeResult{OK: false, Reason: "tokenize aborted"}, false
		}
		return NormalizeResult{}, true
	}

	for l.pos < len(l.src) {
		b := l.src[l.pos]

		// Newline handling (CRLF, CR, LF).
		if b == '\r' || b == '\n' {
			l.consumeNewline()
			if res, ok := flushLine(false); !ok {
				return res
			}
			l.lineNum++
			l.lineStart = l.pos
			continue
		}

		// Horizontal whitespace outside strings.
		if b == ' ' || b == '\t' || b == '\f' {
			lineBuf.WriteByte(b)
			l.pos++
			continue
		}

		// Comment outside strings.
		if b == '#' {
			commentStart := l.pos
			l.skipToLineEnd()
			comment := l.src[commentStart:l.pos]
			if l.lineNum <= 2 && !hasCode && hasCodingCookie(comment) {
				return NormalizeResult{OK: false, Reason: "encoding cookie present"}
			}
			continue
		}

		// Explicit line continuation.
		if b == '\\' {
			if !hasCode {
				return NormalizeResult{OK: false, Reason: "backslash on empty line"}
			}
			l.pos++
			if !l.atLineEnd() {
				return NormalizeResult{OK: false, Reason: "non-newline after backslash"}
			}
			l.consumeNewline()
			lineBuf.WriteByte('\\')
			if res, ok := flushLine(true); !ok {
				return res
			}
			l.lineNum++
			l.lineStart = l.pos
			continue
		}

		// String literal without prefix.
		if b == '\'' || b == '"' {
			start := l.pos
			col := l.col()
			line := l.lineNum
			if !l.scanString(false, false) {
				return NormalizeResult{OK: false, Reason: "unterminated string"}
			}
			text := l.src[start:l.pos]
			lineBuf.Write(normalizeStringNewlines(text))
			hasCode = true
			if !l.emitTok(pyTok{Kind: pyTokString, Text: string(text), Line: line, Col: col}) {
				return NormalizeResult{OK: false, Reason: "tokenize aborted"}
			}
			continue
		}

		// Identifier, possibly a string prefix (r, u, b, f, t, fr, rf, br, rb, ft, tf).
		if isPyIdentStart(l.src, l.pos) {
			identStart := l.pos
			col := l.col()
			line := l.lineNum
			l.scanIdent()
			if l.pos < len(l.src) && (l.src[l.pos] == '\'' || l.src[l.pos] == '"') {
				prefix := string(l.src[identStart:l.pos])
				if isRaw, isFmt, ok := parseStringPrefix(prefix); ok {
					if !l.scanString(isRaw, isFmt) {
						return NormalizeResult{OK: false, Reason: "unterminated prefixed string"}
					}
					text := l.src[identStart:l.pos]
					lineBuf.Write(normalizeStringNewlines(text))
					hasCode = true
					if !l.emitTok(pyTok{Kind: pyTokString, Text: string(text), Line: line, Col: col}) {
						return NormalizeResult{OK: false, Reason: "tokenize aborted"}
					}
					continue
				}
			}
			text := l.src[identStart:l.pos]
			lineBuf.Write(text)
			hasCode = true
			if !l.emitTok(pyTok{Kind: pyTokIdent, Text: string(text), Line: line, Col: col}) {
				return NormalizeResult{OK: false, Reason: "tokenize aborted"}
			}
			continue
		}

		// Bracket tracking for sanity fallback.
		kind := pyTokOther
		switch b {
		case '(':
			l.bracketDepth++
			kind = pyTokLParen
		case '[':
			l.bracketDepth++
			kind = pyTokLBrack
		case '{':
			l.bracketDepth++
			kind = pyTokLBrace
		case ')':
			l.bracketDepth--
			kind = pyTokRParen
			if l.bracketDepth < 0 {
				return NormalizeResult{OK: false, Reason: "unbalanced closing bracket"}
			}
		case ']':
			l.bracketDepth--
			kind = pyTokRBrack
			if l.bracketDepth < 0 {
				return NormalizeResult{OK: false, Reason: "unbalanced closing bracket"}
			}
		case '}':
			l.bracketDepth--
			kind = pyTokRBrace
			if l.bracketDepth < 0 {
				return NormalizeResult{OK: false, Reason: "unbalanced closing bracket"}
			}
		case ':':
			kind = pyTokColon
		case '@':
			kind = pyTokAt
		}

		col := l.col()
		line := l.lineNum
		lineBuf.WriteByte(b)
		hasCode = true
		l.pos++
		if !l.emitTok(pyTok{Kind: kind, Text: string(b), Line: line, Col: col}) {
			return NormalizeResult{OK: false, Reason: "tokenize aborted"}
		}
	}

	if l.bracketDepth != 0 {
		return NormalizeResult{OK: false, Reason: "unclosed bracket at EOF"}
	}
	if l.prevEndedWithBackslash && !hasCode {
		return NormalizeResult{OK: false, Reason: "dangling backslash continuation at EOF"}
	}
	if hasCode {
		if res, ok := flushLine(false); !ok {
			return res
		}
	}
	return NormalizeResult{Data: l.out.Bytes(), OK: true}
}

func (l *pyLexer) col() int {
	return l.pos - l.lineStart
}

func (l *pyLexer) emitTok(t pyTok) bool {
	if l.emit == nil {
		return true
	}
	return l.emit(t)
}

func (l *pyLexer) atLineEnd() bool {
	return l.pos < len(l.src) && (l.src[l.pos] == '\n' || l.src[l.pos] == '\r')
}

func (l *pyLexer) consumeNewline() {
	if l.pos < len(l.src) && l.src[l.pos] == '\r' {
		l.pos++
		if l.pos < len(l.src) && l.src[l.pos] == '\n' {
			l.pos++
		}
		return
	}
	if l.pos < len(l.src) && l.src[l.pos] == '\n' {
		l.pos++
	}
}

func (l *pyLexer) skipToLineEnd() {
	for l.pos < len(l.src) && l.src[l.pos] != '\n' && l.src[l.pos] != '\r' {
		l.pos++
	}
}

func (l *pyLexer) scanIdent() {
	for l.pos < len(l.src) {
		b := l.src[l.pos]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' {
			l.pos++
			continue
		}
		if b >= 0x80 {
			r, sz := utf8.DecodeRune(l.src[l.pos:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
				l.pos += sz
				continue
			}
		}
		break
	}
}

func isPyIdentStart(src []byte, pos int) bool {
	b := src[pos]
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' {
		return true
	}
	if b >= 0x80 {
		r, _ := utf8.DecodeRune(src[pos:])
		return unicode.IsLetter(r) || r == '_'
	}
	return false
}

func parseStringPrefix(prefix string) (isRaw, isFmt, ok bool) {
	low := strings.ToLower(prefix)
	switch low {
	case "r":
		return true, false, true
	case "u", "b":
		return false, false, true
	case "f", "t":
		return false, true, true
	case "br", "rb":
		return true, false, true
	case "fr", "rf", "ft", "tf":
		return true, true, true
	default:
		return false, false, false
	}
}

// scanString scans from an opening quote at l.pos through the matching closing quote.
func (l *pyLexer) scanString(isRaw, isFmt bool) bool {
	if l.pos >= len(l.src) {
		return false
	}
	quote := l.src[l.pos]
	triple := false
	if l.pos+2 < len(l.src) && l.src[l.pos+1] == quote && l.src[l.pos+2] == quote {
		triple = true
		l.pos += 3
	} else {
		l.pos++
	}

	for l.pos < len(l.src) {
		b := l.src[l.pos]
		if b == '\\' {
			l.pos++
			if l.pos >= len(l.src) {
				return false
			}
			if b2 := l.src[l.pos]; b2 == '\r' || b2 == '\n' {
				if isRaw {
					return false
				}
				l.consumeNewline()
				l.lineNum++
				l.lineStart = l.pos
				continue
			}
			l.pos++
			continue
		}
		if b == '\r' || b == '\n' {
			if !triple {
				return false
			}
			l.consumeNewline()
			l.lineNum++
			l.lineStart = l.pos
			continue
		}
		if isFmt && b == '{' {
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == '{' {
				l.pos += 2
				continue
			}
			l.pos++
			if !l.scanFStringExpr() {
				return false
			}
			continue
		}
		if isFmt && b == '}' {
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == '}' {
				l.pos += 2
				continue
			}
			return false
		}
		if b == quote {
			if !triple {
				l.pos++
				return true
			}
			if l.pos+2 < len(l.src) && l.src[l.pos+1] == quote && l.src[l.pos+2] == quote {
				l.pos += 3
				return true
			}
		}
		l.pos++
	}
	return false
}

// scanFStringExpr scans inside `{ ... }` of an f-string or t-string up to the matching `}`.
func (l *pyLexer) scanFStringExpr() bool {
	depth := 1
	inFormatSpec := false

	for l.pos < len(l.src) {
		b := l.src[l.pos]
		if inFormatSpec {
			switch b {
			case '{':
				depth++
				l.pos++
			case '}':
				depth--
				l.pos++
				if depth == 0 {
					return true
				}
			case '\r', '\n':
				l.consumeNewline()
				l.lineNum++
				l.lineStart = l.pos
			default:
				l.pos++
			}
			continue
		}

		switch b {
		case '\r', '\n':
			l.consumeNewline()
			l.lineNum++
			l.lineStart = l.pos
		case '#':
			l.skipToLineEnd()
		case '\'', '"':
			if !l.scanString(false, false) {
				return false
			}
		case '(', '[', '{':
			depth++
			l.pos++
		case ')', ']':
			depth--
			if depth < 1 {
				return false
			}
			l.pos++
		case '}':
			depth--
			l.pos++
			if depth == 0 {
				return true
			}
		case ':':
			if depth == 1 && (l.pos+1 >= len(l.src) || l.src[l.pos+1] != '=') {
				inFormatSpec = true
			}
			l.pos++
		case '\\':
			l.pos++
			if l.pos < len(l.src) && (l.src[l.pos] == '\r' || l.src[l.pos] == '\n') {
				l.consumeNewline()
				l.lineNum++
				l.lineStart = l.pos
			} else if l.pos < len(l.src) {
				l.pos++
			} else {
				return false
			}
		default:
			if isPyIdentStart(l.src, l.pos) {
				identStart := l.pos
				l.scanIdent()
				if l.pos < len(l.src) && (l.src[l.pos] == '\'' || l.src[l.pos] == '"') {
					if isRaw, isFmt, ok := parseStringPrefix(string(l.src[identStart:l.pos])); ok {
						if !l.scanString(isRaw, isFmt) {
							return false
						}
						continue
					}
				}
				continue
			}
			l.pos++
		}
	}
	return false
}

func trimRightHorizontalSpace(b []byte) []byte {
	end := len(b)
	for end > 0 && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\f') {
		end--
	}
	return b[:end]
}

func normalizeStringNewlines(b []byte) []byte {
	if !bytes.ContainsRune(b, '\r') {
		return b
	}
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(b, []byte("\r"), []byte("\n"))
}

func hasCodingCookie(comment []byte) bool {
	s := string(comment)
	idx := strings.Index(s, "coding")
	if idx < 0 {
		return false
	}
	rest := s[idx+len("coding"):]
	return strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "=")
}
