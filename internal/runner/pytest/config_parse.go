package pytest

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// PytestConfig holds relevant settings extracted from pyproject.toml, pytest.ini, tox.ini, or setup.cfg.
type PytestConfig struct {
	ConfigFile string
	RootDir    string
	AddOpts    []string
	PythonPath []string
}

// LoadPytestConfig locates the active pytest config file starting from workDir (walking up to repoRoot)
// and parses addopts and pythonpath using pytest's config discovery rules.
func LoadPytestConfig(workDir, repoRoot string) PytestConfig {
	workAbs := resolveRealPath(workDir)
	repoAbs := resolveRealPath(repoRoot)
	dirs := ancestorDirs(workAbs, repoAbs)

	for _, dir := range dirs {
		// 1. pytest.ini or .pytest.ini always wins if present.
		for _, name := range []string{"pytest.ini", ".pytest.ini"} {
			p := filepath.Join(dir, name)
			if fileExists(p) {
				data, _ := os.ReadFile(p)
				addopts, pypath := parseINISection(string(data), "pytest")
				return PytestConfig{
					ConfigFile: p,
					RootDir:    dir,
					AddOpts:    addopts,
					PythonPath: resolvePythonPaths(dir, pypath),
				}
			}
		}
		// 2. pyproject.toml if it contains [tool.pytest.ini_options] or [tool.pytest].
		if p := filepath.Join(dir, "pyproject.toml"); fileExists(p) {
			data, _ := os.ReadFile(p)
			if addopts, pypath, ok := parsePyprojectTOML(string(data)); ok {
				return PytestConfig{
					ConfigFile: p,
					RootDir:    dir,
					AddOpts:    addopts,
					PythonPath: resolvePythonPaths(dir, pypath),
				}
			}
		}
		// 3. tox.ini with [pytest]
		if p := filepath.Join(dir, "tox.ini"); fileExists(p) {
			data, _ := os.ReadFile(p)
			if hasINISection(string(data), "pytest") {
				addopts, pypath := parseINISection(string(data), "pytest")
				return PytestConfig{
					ConfigFile: p,
					RootDir:    dir,
					AddOpts:    addopts,
					PythonPath: resolvePythonPaths(dir, pypath),
				}
			}
		}
		// 4. setup.cfg with [tool:pytest]
		if p := filepath.Join(dir, "setup.cfg"); fileExists(p) {
			data, _ := os.ReadFile(p)
			if hasINISection(string(data), "tool:pytest") {
				addopts, pypath := parseINISection(string(data), "tool:pytest")
				return PytestConfig{
					ConfigFile: p,
					RootDir:    dir,
					AddOpts:    addopts,
					PythonPath: resolvePythonPaths(dir, pypath),
				}
			}
		}
	}

	// Fallback rootdir: git repoRoot if .git exists, else workAbs.
	root := workAbs
	if fileOrDirExists(filepath.Join(repoAbs, ".git")) {
		root = repoAbs
	}
	return PytestConfig{RootDir: root}
}

func resolvePythonPaths(rootDir string, entries []string) []string {
	var out []string
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if filepath.IsAbs(e) {
			out = append(out, filepath.Clean(e))
		} else {
			out = append(out, filepath.Clean(filepath.Join(rootDir, e)))
		}
	}
	return out
}

func hasINISection(text, section string) bool {
	target := "[" + section + "]"
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == target {
			return true
		}
	}
	return false
}

func parseINISection(text, section string) (addopts, pythonpath []string) {
	target := "[" + section + "]"
	inSec := false
	var curKey string
	var curVal strings.Builder

	flush := func() {
		if curKey == "" {
			return
		}
		val := strings.TrimSpace(curVal.String())
		switch curKey {
		case "addopts":
			addopts = splitShellWords(val)
		case "pythonpath":
			pythonpath = strings.Fields(val)
		}
		curKey = ""
		curVal.Reset()
	}

	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			flush()
			inSec = trimmed == target
			continue
		}
		if !inSec {
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		// Continuation line (indented)
		if (line[0] == ' ' || line[0] == '\t') && curKey != "" {
			curVal.WriteByte(' ')
			curVal.WriteString(trimmed)
			continue
		}
		eq := strings.IndexAny(line, "=:")
		if eq < 0 {
			continue
		}
		flush()
		curKey = strings.ToLower(strings.TrimSpace(line[:eq]))
		curVal.WriteString(strings.TrimSpace(line[eq+1:]))
	}
	flush()
	return addopts, pythonpath
}

func parsePyprojectTOML(text string) (addopts, pythonpath []string, ok bool) {
	lines := strings.Split(text, "\n")
	inPytest := false
	foundSection := false

	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(stripTOMLComment(lines[i]))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") && !strings.HasPrefix(trimmed, "[[") {
			sec := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if sec == "tool.pytest.ini_options" || sec == "tool.pytest" {
				inPytest = true
				foundSection = true
			} else {
				inPytest = false
			}
			continue
		}
		if !inPytest {
			continue
		}
		eq := strings.IndexByte(trimmed, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(trimmed[:eq])
		valPart := strings.TrimSpace(trimmed[eq+1:])

		// Collect multi-line array or multi-line string if unclosed.
		for needsMoreTOMLLines(valPart) && i+1 < len(lines) {
			i++
			next := strings.TrimSpace(stripTOMLComment(lines[i]))
			if next != "" {
				valPart += "\n" + next
			}
		}

		switch key {
		case "addopts":
			if vals, isArr := parseTOMLStringOrList(valPart); isArr {
				addopts = vals
			} else if len(vals) == 1 {
				addopts = splitShellWords(vals[0])
			}
		case "pythonpath":
			if vals, isArr := parseTOMLStringOrList(valPart); isArr {
				pythonpath = vals
			} else if len(vals) == 1 {
				pythonpath = strings.Fields(vals[0])
			}
		}
	}
	return addopts, pythonpath, foundSection
}

func needsMoreTOMLLines(val string) bool {
	if strings.HasPrefix(val, "[") {
		return countTOMLBrackets(val) > 0
	}
	if strings.HasPrefix(val, `"""`) && !strings.HasSuffix(val[3:], `"""`) {
		return true
	}
	if strings.HasPrefix(val, `'''`) && !strings.HasSuffix(val[3:], `'''`) {
		return true
	}
	return false
}

func countTOMLBrackets(s string) int {
	depth := 0
	inStr := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr != 0 {
			if c == '\\' && inStr == '"' {
				i++
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inStr = c
		} else if c == '[' {
			depth++
		} else if c == ']' {
			depth--
		}
	}
	return depth
}

func parseTOMLStringOrList(val string) ([]string, bool) {
	val = strings.TrimSpace(val)
	if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
		inner := val[1 : len(val)-1]
		var items []string
		i := 0
		for i < len(inner) {
			for i < len(inner) && (unicode.IsSpace(rune(inner[i])) || inner[i] == ',') {
				i++
			}
			if i >= len(inner) {
				break
			}
			if inner[i] == '"' || inner[i] == '\'' {
				s, next := parseTOMLQuoted(inner, i)
				items = append(items, s)
				i = next
			} else {
				i++
			}
		}
		return items, true
	}
	if strings.HasPrefix(val, `"""`) || strings.HasPrefix(val, `'''`) || strings.HasPrefix(val, `"`) || strings.HasPrefix(val, `'`) {
		s, _ := parseTOMLQuoted(val, 0)
		return []string{s}, false
	}
	return nil, false
}

func parseTOMLQuoted(s string, pos int) (string, int) {
	q := s[pos]
	triple := pos+2 < len(s) && s[pos+1] == q && s[pos+2] == q
	if triple {
		pos += 3
	} else {
		pos++
	}
	var b strings.Builder
	for pos < len(s) {
		c := s[pos]
		if c == '\\' && q == '"' && pos+1 < len(s) {
			pos++
			switch s[pos] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			default:
				b.WriteByte(s[pos])
			}
			pos++
			continue
		}
		if c == q {
			if !triple {
				return b.String(), pos + 1
			}
			if pos+2 < len(s) && s[pos+1] == q && s[pos+2] == q {
				return b.String(), pos + 3
			}
		}
		b.WriteByte(c)
		pos++
	}
	return b.String(), pos
}

func stripTOMLComment(line string) string {
	inStr := byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inStr != 0 {
			if c == '\\' && inStr == '"' {
				i++
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inStr = c
		} else if c == '#' {
			return line[:i]
		}
	}
	return line
}

// splitShellWords splits a string like Python's shlex.split (comments=True).
func splitShellWords(s string) []string {
	words, _ := splitShellWordsStrict(s)
	return words
}

// splitShellWordsStrict splits a string like Python's shlex.split (comments=True)
// and reports ok=false if an unclosed quote remains at EOF.
func splitShellWordsStrict(s string) ([]string, bool) {
	var words []string
	var cur strings.Builder
	inToken := false
	inQuote := byte(0)

	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			if c == inQuote {
				inQuote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if c == '#' && !inToken {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if c == '\'' || c == '"' {
			inQuote = c
			inToken = true
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			cur.WriteByte(s[i])
			inToken = true
			continue
		}
		if unicode.IsSpace(rune(c)) {
			if inToken {
				words = append(words, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteByte(c)
		inToken = true
	}
	if inQuote != 0 {
		return nil, false
	}
	if inToken {
		words = append(words, cur.String())
	}
	return words, true
}

func fileOrDirExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
