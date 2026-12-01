package pytest

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chsotelo/pytestcache/internal/config"
)

// DoctorOptions configures a `ptc doctor` check.
type DoctorOptions struct {
	WorkDir string
	Rerun   bool
}

// DoctorReport holds the compatibility and canary verdict for `ptc doctor`.
type DoctorReport struct {
	PythonBin     string
	PythonPath    string
	PythonVersion string
	PytestVersion string
	PluginCount   int
	PluginsHash   string
	PTCVersion    string
	Compatible    bool
	Reason        string
	Cached        bool
	DurationMs    int64
	CheckedAt     string
	BarePytest    ServeDiagnosis
}

// Doctor inspects the target Python/pytest environment and reports (or reruns)
// the compatibility canary verdict.
func (r *Runner) Doctor(ctx context.Context, opts DoctorOptions) (DoctorReport, error) {
	workDir := resolveRealPath(opts.WorkDir)
	baseCacheDir, err := config.CacheBaseDir()
	if err != nil {
		return DoctorReport{}, err
	}
	proj, err := InspectProject(workDir, baseCacheDir)
	if err != nil {
		return DoctorReport{}, err
	}
	py := proj.Python
	key, pluginsHash := computeCanaryKey(py)
	rep := DoctorReport{
		PythonBin:     py.PythonBin,
		PythonPath:    py.PythonResolved,
		PythonVersion: py.PythonVersion,
		PytestVersion: py.PytestVersion,
		PluginCount:   len(py.InstalledPackages),
		PluginsHash:   pluginsHash,
		PTCVersion:    PTCVersion,
	}

	if reason := checkVersionSupport(py.PythonVersion, py.PytestVersion); reason != "" {
		rep.Compatible = false
		rep.Reason = reason
		rep.BarePytest = DiagnoseProjectServe(workDir, proj.PytestCfg, py, rep.Compatible, rep.Reason, nil)
		return rep, nil
	}

	verdictPath := filepath.Join(baseCacheDir, compatSubdir, key+".json")
	if !opts.Rerun {
		if v, ok := readCanaryVerdict(verdictPath, key); ok {
			rep.Compatible = v.Compatible
			rep.Reason = v.Reason
			rep.Cached = true
			rep.DurationMs = v.DurationMs
			rep.CheckedAt = v.CheckedAt
			rep.BarePytest = DiagnoseProjectServe(workDir, proj.PytestCfg, py, rep.Compatible, rep.Reason, nil)
			return rep, nil
		}
	}

	v := ensureCanaryVerdict(ctx, baseCacheDir, proj.ProjectRoot, py, opts.Rerun)
	rep.Compatible = v.Compatible
	rep.Reason = v.Reason
	rep.Cached = false
	rep.DurationMs = v.DurationMs
	rep.CheckedAt = v.CheckedAt
	rep.BarePytest = DiagnoseProjectServe(workDir, proj.PytestCfg, py, rep.Compatible, rep.Reason, nil)
	return rep, nil
}

type canaryExecResult struct {
	exitCode int
	stdout   string
	stderr   string
	xmlData  []byte
	err      error
}

func runBehaviouralCanary(ctx context.Context, py PythonEnv) string {
	tmpRoot, err := os.MkdirTemp("", "ptc-canary-*")
	if err != nil {
		return fmt.Sprintf("canary temp dir: %v", err)
	}
	defer os.RemoveAll(tmpRoot)
	tmpRoot = resolveRealPath(tmpRoot)

	plainSuiteDir, plainColerrDir, err := createCanaryProjects(filepath.Join(tmpRoot, "plain"))
	if err != nil {
		return fmt.Sprintf("canary fixture setup: %v", err)
	}
	ptcSuiteDir, ptcColerrDir, err := createCanaryProjects(filepath.Join(tmpRoot, "ptc"))
	if err != nil {
		return fmt.Sprintf("canary fixture setup: %v", err)
	}
	canaryCacheDir := filepath.Join(tmpRoot, "cache")
	plainXML := filepath.Join(tmpRoot, "plain.xml")
	ptc1XML := filepath.Join(tmpRoot, "ptc1.xml")
	ptc2XML := filepath.Join(tmpRoot, "ptc2.xml")

	// Run plain pytest (suite + colerr) concurrently with ptc (cold + replay + colerr)
	// in separate project directories so they never contend on .pytest_cache or __pycache__.
	var (
		wg        sync.WaitGroup
		plainRes  canaryExecResult
		plainCol  canaryExecResult
		ptc1Res   canaryExecResult
		ptc2Res   canaryExecResult
		ptcColRes canaryExecResult
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		plainRes = runCanaryPlainPytest(ctx, py.PythonBin, plainSuiteDir, plainXML)
	}()
	go func() {
		defer wg.Done()
		plainCol = runCanaryPlainPytest(ctx, py.PythonBin, plainColerrDir, "")
	}()
	go func() {
		defer wg.Done()
		ptc1Res = runCanaryPTC(ctx, py, ptcSuiteDir, canaryCacheDir, []string{"-rA", "--color=no", "--junit-xml=" + ptc1XML}, ptc1XML)
		if ptc1Res.err == nil {
			ptc2Res = runCanaryPTC(ctx, py, ptcSuiteDir, canaryCacheDir, []string{"-rA", "--color=no", "--junit-xml=" + ptc2XML}, ptc2XML)
		}
		ptcColRes = runCanaryPTC(ctx, py, ptcColerrDir, canaryCacheDir, []string{"-rA", "--color=no"}, "")
	}()
	wg.Wait()

	if plainRes.err != nil {
		return fmt.Sprintf("canary plain pytest failed: %v", plainRes.err)
	}
	if plainCol.err != nil {
		return fmt.Sprintf("canary plain collection-error run failed: %v", plainCol.err)
	}
	if ptc1Res.err != nil {
		return fmt.Sprintf("canary ptc cold run crashed: %v", ptc1Res.err)
	}
	if ptc2Res.err != nil {
		return fmt.Sprintf("canary ptc replay run crashed: %v", ptc2Res.err)
	}
	if ptcColRes.err != nil {
		return fmt.Sprintf("canary ptc collection-error run crashed: %v", ptcColRes.err)
	}

	if diff := compareCanarySuite("cold", plainRes, ptc1Res, false); diff != "" {
		return diff
	}
	if diff := compareCanarySuite("replay", plainRes, ptc2Res, true); diff != "" {
		return diff
	}
	if diff := compareCanaryCollectionError(plainCol, ptcColRes); diff != "" {
		return diff
	}
	return ""
}

func createCanaryProjects(root string) (suiteDir, colerrDir string, err error) {
	suiteDir = filepath.Join(root, "suite")
	colerrDir = filepath.Join(root, "colerr")

	files := map[string]string{
		filepath.Join(suiteDir, "pyproject.toml"): "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n",
		filepath.Join(suiteDir, "ptc.json"):       `{"isolate": true, "revalidateRate": 0, "normalizeHash": true}`,
		filepath.Join(suiteDir, "tests", "test_mix.py"): `import pytest

@pytest.fixture
def bad_fx():
    raise RuntimeError("canary fixture error")

def test_pass():
    print("canary stdout output")
    assert True

def test_fail():
    assert 1 == 2

def test_error(bad_fx):
    pass

def test_skip():
    pytest.skip("canary skip")

@pytest.mark.skipif(True, reason="canary skipif")
def test_skipif():
    pass

@pytest.mark.xfail(reason="canary xfail")
def test_xfail():
    assert False

@pytest.mark.xfail(reason="canary xpass")
def test_xpass():
    assert True

@pytest.mark.parametrize("v", [1, 2], ids=["id-a", "id-b"])
def test_param(v):
    assert v in (1, 2)

class TestGroup:
    def test_method(self):
        assert True
`,
		filepath.Join(suiteDir, "tests", "test_cacheable.py"): `import pytest

def test_cached_pass():
    print("cached stdout output")
    assert True

def test_cached_skip():
    pytest.skip("cached skip")

@pytest.mark.xfail(reason="cached xfail")
def test_cached_xfail():
    assert False
`,
		filepath.Join(colerrDir, "pyproject.toml"):       "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n",
		filepath.Join(colerrDir, "ptc.json"):             `{"isolate": true, "revalidateRate": 0, "normalizeHash": true}`,
		filepath.Join(colerrDir, "tests", "test_bad.py"): "raise RuntimeError('canary collect error')\n",
	}

	past := time.Now().Add(-time.Minute)
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", "", err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return "", "", err
		}
		_ = os.Chtimes(path, past, past)
	}
	return suiteDir, colerrDir, nil
}

func runCanaryPlainPytest(ctx context.Context, pyBin, dir, xmlPath string) canaryExecResult {
	args := []string{"-m", "pytest", "-o", "addopts=", "-rA", "--color=no"}
	if xmlPath != "" {
		args = append(args, "--junit-xml="+xmlPath)
	}
	cmd := exec.CommandContext(ctx, pyBin, args...)
	cmd.Dir = dir
	env := buildCanaryChildEnv()
	env = setEnvVar(env, "PTC_DISABLE", "1")
	cmd.Env = env
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code, waitErr := readExitCode(err)
	if waitErr != nil {
		return canaryExecResult{exitCode: code, stdout: out.String(), stderr: errBuf.String(), err: waitErr}
	}
	var xmlData []byte
	if xmlPath != "" {
		xmlData, _ = os.ReadFile(xmlPath)
	}
	return canaryExecResult{exitCode: code, stdout: out.String(), stderr: errBuf.String(), xmlData: xmlData}
}

func runCanaryPTC(ctx context.Context, py PythonEnv, dir, cacheBase string, args []string, xmlPath string) canaryExecResult {
	var out, errBuf bytes.Buffer
	code, err := New().RunTests(ctx, RunOptions{
		WorkDir:              dir,
		Args:                 args,
		NoRevalidate:         true,
		SkipCompatCheck:      true,
		InCanary:             true,
		CacheBaseDirOverride: cacheBase,
		PythonOverride:       &py,
		Stdout:               &out,
		Stderr:               &errBuf,
	})
	if err != nil {
		return canaryExecResult{exitCode: code, stdout: out.String(), stderr: errBuf.String(), err: err}
	}
	var xmlData []byte
	if xmlPath != "" {
		xmlData, _ = os.ReadFile(xmlPath)
	}
	return canaryExecResult{exitCode: code, stdout: out.String(), stderr: errBuf.String(), xmlData: xmlData}
}

func compareCanarySuite(phase string, plain, ptc canaryExecResult, expectCached bool) string {
	if ptc.exitCode != plain.exitCode {
		return fmt.Sprintf("canary %s exit code mismatch: plain=%d ptc=%d", phase, plain.exitCode, ptc.exitCode)
	}
	if expectCached && !strings.Contains(ptc.stdout, "(cached)") {
		return "canary replay run did not replay cached file"
	}

	plainXML, err := parseJUnitTestcases(plain.xmlData)
	if err != nil {
		return fmt.Sprintf("canary plain junit xml invalid: %v", err)
	}
	ptcXML, err := parseJUnitTestcases(ptc.xmlData)
	if err != nil {
		return fmt.Sprintf("canary %s ptc junit xml invalid: %v", phase, err)
	}
	if diff := diffStringMaps("junit testcase", phase, plainXML, ptcXML); diff != "" {
		return diff
	}

	plainNodes, plainSkips := parseShortSummaryOutcomes(plain.stdout)
	ptcNodes, ptcSkips := parseShortSummaryOutcomes(ptc.stdout)
	if diff := diffStringMaps("nodeid outcome", phase, plainNodes, ptcNodes); diff != "" {
		return diff
	}
	if plainSkips != ptcSkips {
		return fmt.Sprintf("canary %s skipped summary count mismatch: plain=%d ptc=%d", phase, plainSkips, ptcSkips)
	}

	plainCounts, ok1 := parseSummaryCounts(plain.stdout, false)
	ptcCounts, ok2 := parseSummaryCounts(ptc.stdout, true)
	if !ok1 {
		return "canary plain summary line missing"
	}
	if !ok2 {
		return fmt.Sprintf("canary %s ptc summary line missing", phase)
	}
	if diff := diffIntMaps(phase, plainCounts, ptcCounts); diff != "" {
		return diff
	}
	return ""
}

func compareCanaryCollectionError(plain, ptc canaryExecResult) string {
	if ptc.exitCode != plain.exitCode {
		return fmt.Sprintf("canary collection-error exit code mismatch: plain=%d ptc=%d", plain.exitCode, ptc.exitCode)
	}
	plainCounts, ok1 := parseSummaryCounts(plain.stdout, false)
	ptcCounts, ok2 := parseSummaryCounts(ptc.stdout, true)
	if !ok1 || !ok2 {
		if !ok1 {
			return "canary plain collection-error summary missing"
		}
		return "canary ptc collection-error summary missing"
	}
	if diff := diffIntMaps("collection-error", plainCounts, ptcCounts); diff != "" {
		return diff
	}
	return ""
}

type junitTestsuitesXML struct {
	Suites []junitTestsuiteXML `xml:"testsuite"`
}

type junitTestsuiteXML struct {
	Testcases []junitTestcaseXML `xml:"testcase"`
}

type junitTestcaseXML struct {
	Classname string           `xml:"classname,attr"`
	Name      string           `xml:"name,attr"`
	Failure   *junitNodeXML    `xml:"failure"`
	Error     *junitNodeXML    `xml:"error"`
	Skipped   *junitSkippedXML `xml:"skipped"`
}

type junitNodeXML struct{}

type junitSkippedXML struct {
	Type string `xml:"type,attr"`
}

func parseJUnitTestcases(data []byte) (map[string]string, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("empty xml")
	}
	var suites junitTestsuitesXML
	if err := xml.Unmarshal(data, &suites); err != nil || len(suites.Suites) == 0 {
		var single junitTestsuiteXML
		if err2 := xml.Unmarshal(data, &single); err2 != nil {
			if err != nil {
				return nil, err
			}
			return nil, err2
		}
		suites.Suites = []junitTestsuiteXML{single}
	}
	out := make(map[string]string)
	for _, s := range suites.Suites {
		for _, tc := range s.Testcases {
			key := tc.Classname + "::" + tc.Name
			kind := "passed"
			switch {
			case tc.Failure != nil:
				kind = "failure"
			case tc.Error != nil:
				kind = "error"
			case tc.Skipped != nil:
				kind = "skipped:" + tc.Skipped.Type
			}
			out[key] = kind
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no testcases in xml")
	}
	return out, nil
}

func parseShortSummaryOutcomes(output string) (map[string]string, int) {
	outcomes := make(map[string]string)
	skippedTotal := 0
	inSummary := false
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if strings.Contains(line, "short test summary info") {
			inSummary = true
			continue
		}
		if !inSummary {
			continue
		}
		if strings.HasPrefix(line, "====") && strings.HasSuffix(line, "====") {
			break
		}
		if line == "" {
			continue
		}
		for _, prefix := range []struct {
			tag     string
			outcome string
		}{
			{"PASSED ", "passed"},
			{"FAILED ", "failed"},
			{"ERROR ", "error"},
			{"XFAIL ", "xfailed"},
			{"XPASS ", "xpassed"},
		} {
			if strings.HasPrefix(line, prefix.tag) {
				rest := strings.TrimSpace(strings.TrimPrefix(line, prefix.tag))
				if nid, _, ok := strings.Cut(rest, " - "); ok {
					rest = nid
				} else if fields := strings.Fields(rest); len(fields) > 0 {
					rest = fields[0]
				}
				rest = strings.ReplaceAll(rest, "\\", "/")
				if rest != "" {
					outcomes[rest] = prefix.outcome
				}
				break
			}
		}
		if strings.HasPrefix(line, "SKIPPED [") {
			rest := strings.TrimPrefix(line, "SKIPPED [")
			if numStr, _, ok := strings.Cut(rest, "]"); ok {
				if n, err := strconv.Atoi(strings.TrimSpace(numStr)); err == nil {
					skippedTotal += n
				}
			}
		}
	}
	return outcomes, skippedTotal
}

var ansiCSIRE = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

func parseSummaryCounts(output string, requirePTC bool) (map[string]int, bool) {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(ansiCSIRE.ReplaceAllString(lines[i], ""))
		if line == "" {
			continue
		}
		idx := strings.Index(line, " [ptc:")
		if requirePTC && idx < 0 {
			continue
		}
		if idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		line = strings.Trim(line, "= ")
		inIdx := strings.LastIndex(line, " in ")
		if inIdx <= 0 {
			continue
		}
		countsPart := strings.TrimSpace(line[:inIdx])
		counts := make(map[string]int)
		valid := false
		for _, chunk := range strings.Split(countsPart, ",") {
			fields := strings.Fields(strings.TrimSpace(chunk))
			if len(fields) != 2 {
				continue
			}
			n, err := strconv.Atoi(fields[0])
			if err != nil {
				continue
			}
			label := fields[1]
			if label == "error" {
				label = "errors"
			}
			counts[label] += n
			valid = true
		}
		if valid {
			return counts, true
		}
	}
	return nil, false
}

func diffStringMaps(kind, phase string, want, got map[string]string) string {
	keys := make([]string, 0, len(want)+len(got))
	seen := make(map[string]struct{}, len(want)+len(got))
	for k := range want {
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	for k := range got {
		if _, ok := seen[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		w, okW := want[k]
		g, okG := got[k]
		if !okW {
			return fmt.Sprintf("canary %s extra %s %s (%s)", phase, kind, k, g)
		}
		if !okG {
			return fmt.Sprintf("canary %s missing %s %s (want %s)", phase, kind, k, w)
		}
		if w != g {
			return fmt.Sprintf("canary %s %s mismatch for %s: plain=%s ptc=%s", phase, kind, k, w, g)
		}
	}
	return ""
}

func diffIntMaps(phase string, want, got map[string]int) string {
	keys := make([]string, 0, len(want)+len(got))
	seen := make(map[string]struct{}, len(want)+len(got))
	for k := range want {
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	for k := range got {
		if _, ok := seen[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if want[k] != got[k] {
			return fmt.Sprintf("canary %s summary count mismatch for %s: plain=%d ptc=%d", phase, k, want[k], got[k])
		}
	}
	return ""
}
