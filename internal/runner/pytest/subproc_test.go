package pytest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPythonSubprocessCacheableAndFailClosed(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping subprocess tracing test: no python with pytest found")
	}

	proj := resolveRealPath(t.TempDir())
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(proj, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		ageTestFile(t, p)
	}

	write("pyproject.toml", "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
	write("ptc.json", `{"isolate": true, "revalidateRate": 0}`)
	write("data/cfg.txt", "alpha\n")
	write("data/nested.txt", "nested-1\n")
	write("pkg/__init__.py", "")
	write("pkg/cli_helper.py", "def used_in_subproc():\n    return 'helper-v1'\n\ndef other_func():\n    return 'other-v1'\n")

	// 1. Cacheable: reads data/cfg.txt, imports pkg.cli_helper, reads CLI_MODE env var.
	write("tests/test_sub_cacheable.py", `import os, subprocess, sys

def test_cli_reads_and_imports():
    code = (
        "import os, pkg.cli_helper as h; "
        "d = open('data/cfg.txt').read().strip(); "
        "print(d + ':' + h.used_in_subproc() + ':' + os.environ.get('CLI_MODE', 'none'))"
    )
    res = subprocess.run([sys.executable, "-c", code], capture_output=True, text=True, check=True)
    assert res.stdout.strip() == "alpha:helper-v1:dev"
`)

	// 2. Cacheable: nested python subprocess reading data/nested.txt.
	write("tests/test_sub_nested.py", `import subprocess, sys

def test_nested_python():
    inner = "print(open('data/nested.txt').read().strip())"
    outer = f"import subprocess, sys; r = subprocess.run([sys.executable, '-c', {inner!r}], capture_output=True, text=True, check=True); print(r.stdout.strip())"
    res = subprocess.run([sys.executable, "-c", outer], capture_output=True, text=True, check=True)
    assert res.stdout.strip() == "nested-1"
`)

	// 3. Uncacheable: -I isolated mode skips sitecustomize.
	write("tests/test_sub_isolated.py", `import subprocess, sys

def test_isolated_flag():
    res = subprocess.run([sys.executable, "-I", "-c", "print('ok')"], capture_output=True, text=True, check=True)
    assert res.stdout.strip() == "ok"
`)

	// 4. Uncacheable: child killed with SIGKILL (no atexit done record).
	write("tests/test_sub_sigkill.py", `import os, signal, subprocess, sys

def test_sigkill_child():
    res = subprocess.run([sys.executable, "-c", "import os, signal; os.kill(os.getpid(), signal.SIGKILL)"])
    assert res.returncode != 0
`)

	// 5. Uncacheable: child opens a non-loopback socket.
	write("tests/test_sub_socket.py", `import subprocess, sys

def test_child_socket():
    code = "import socket\ns = socket.socket()\ns.settimeout(0.2)\ntry:\n    s.connect(('192.0.2.1', 9))\nexcept OSError:\n    pass\nfinally:\n    s.close()\n"
    subprocess.run([sys.executable, "-c", code], check=True)
`)

	// 6. Uncacheable: child spawns echo (non-Python subprocess).
	write("tests/test_sub_nonecho.py", `import subprocess, sys

def test_child_spawns_echo():
    code = "import shutil, subprocess; subprocess.run([shutil.which('echo') or '/bin/echo', 'hi'], check=True)"
    subprocess.run([sys.executable, "-c", code], check=True)
`)

	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))
	t.Setenv("CLI_MODE", "dev")

	runOnce := func() string {
		var out, errBuf bytes.Buffer
		code, err := New().RunTests(context.Background(), RunOptions{
			WorkDir:         proj,
			NoRevalidate:    true,
			SkipCompatCheck: true,
			Stdout:          &out,
			Stderr:          &errBuf,
		})
		if err != nil || code != 0 {
			t.Fatalf("RunTests failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, out.String(), errBuf.String())
		}
		return out.String()
	}

	out1 := runOnce()
	if !strings.Contains(out1, "[ptc: 0 cached + 6 run]") {
		t.Fatalf("expected cold 0 cached + 6 run, got:\n%s", out1)
	}

	// Second run: test_sub_cacheable.py and test_sub_nested.py cached; the 4 uncacheable ones rerun.
	out2 := runOnce()
	if !strings.Contains(out2, "[ptc: 2 cached + 4 run]") {
		t.Fatalf("expected 2 cached + 4 run, got:\n%s", out2)
	}
	for _, cached := range []string{"test_sub_cacheable.py", "test_sub_nested.py"} {
		if !strings.Contains(out2, cached+" . (cached)") {
			t.Fatalf("expected %s cached, got:\n%s", cached, out2)
		}
	}
	for _, uncached := range []string{"test_sub_isolated.py", "test_sub_sigkill.py", "test_sub_socket.py", "test_sub_nonecho.py"} {
		if strings.Contains(out2, uncached+" . (cached)") {
			t.Fatalf("expected %s never cached, got:\n%s", uncached, out2)
		}
	}

	// Edit data/cfg.txt -> test_sub_cacheable.py reruns (fails because assertion expects 'alpha', let's update both or check rerun!).
	write("data/cfg.txt", "beta\n")
	var outEdit, errEdit bytes.Buffer
	codeEdit, _ := New().RunTests(context.Background(), RunOptions{
		WorkDir: proj, NoRevalidate: true, SkipCompatCheck: true, Stdout: &outEdit, Stderr: &errEdit,
	})
	if codeEdit != 1 {
		t.Fatalf("expected exit 1 when data/cfg.txt changed from alpha to beta, got %d\n%s", codeEdit, outEdit.String())
	}
	if !strings.Contains(outEdit.String(), "test_sub_nested.py . (cached)") {
		t.Fatalf("expected test_sub_nested.py to remain cached when data/cfg.txt changed, got:\n%s", outEdit.String())
	}
	// Restore data/cfg.txt and re-warm.
	write("data/cfg.txt", "alpha\n")
	_ = runOnce()
	outWarm := runOnce()
	if !strings.Contains(outWarm, "[ptc: 2 cached + 4 run]") {
		t.Fatalf("expected 2 cached + 4 run after restore, got:\n%s", outWarm)
	}

	// Edit pkg/cli_helper.py (even other_func, since subprocess imports are whole-file hashed!) -> test_sub_cacheable.py reruns!
	write("pkg/cli_helper.py", "def used_in_subproc():\n    return 'helper-v1'\n\ndef other_func():\n    return 'other-v2'\n")
	outMod := runOnce()
	if !strings.Contains(outMod, "[ptc: 1 cached + 5 run]") {
		t.Fatalf("expected 1 cached + 5 run after editing subprocess-imported module, got:\n%s", outMod)
	}
	if strings.Contains(outMod, "test_sub_cacheable.py . (cached)") {
		t.Fatalf("test_sub_cacheable.py must rerun when pkg/cli_helper.py changes, got:\n%s", outMod)
	}
	if !strings.Contains(outMod, "test_sub_nested.py . (cached)") {
		t.Fatalf("test_sub_nested.py must stay cached, got:\n%s", outMod)
	}

	// Edit data/nested.txt -> test_sub_nested.py reruns!
	write("data/nested.txt", "nested-2\n")
	var outNested, errNested bytes.Buffer
	codeNested, _ := New().RunTests(context.Background(), RunOptions{
		WorkDir: proj, NoRevalidate: true, SkipCompatCheck: true, Stdout: &outNested, Stderr: &errNested,
	})
	if codeNested != 1 {
		t.Fatalf("expected exit 1 when data/nested.txt changed, got %d\n%s", codeNested, outNested.String())
	}
	if !strings.Contains(outNested.String(), "test_sub_cacheable.py . (cached)") {
		t.Fatalf("expected test_sub_cacheable.py cached when data/nested.txt changed, got:\n%s", outNested.String())
	}
}

func TestPythonSubprocessChainsExistingSitecustomize(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping sitecustomize chaining test: no python with pytest found")
	}

	proj := resolveRealPath(t.TempDir())
	siteDir := resolveRealPath(t.TempDir())
	_ = os.WriteFile(filepath.Join(siteDir, "sitecustomize.py"), []byte("import os\nos.environ['PROJ_SITECUSTOMIZE_RAN'] = 'yes'\n"), 0o644)

	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(proj, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		ageTestFile(t, p)
	}
	write("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	write("ptc.json", `{"isolate": true, "revalidateRate": 0}`)
	write("tests/test_chain.py", `import os, subprocess, sys

def test_existing_sitecustomize_chains():
    res = subprocess.run(
        [sys.executable, "-c", "import os; print(os.environ.get('PROJ_SITECUSTOMIZE_RAN', 'no'))"],
        capture_output=True, text=True, check=True,
    )
    assert res.stdout.strip() == "yes"
`)

	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))
	t.Setenv("PYTHONPATH", siteDir)

	var out1, err1 bytes.Buffer
	code1, err := New().RunTests(context.Background(), RunOptions{WorkDir: proj, NoRevalidate: true, SkipCompatCheck: true, Stdout: &out1, Stderr: &err1})
	if err != nil || code1 != 0 {
		t.Fatalf("cold chain run failed (code=%d, err=%v)\n%s\n%s", code1, err, out1.String(), err1.String())
	}
	var out2, err2 bytes.Buffer
	code2, err := New().RunTests(context.Background(), RunOptions{WorkDir: proj, NoRevalidate: true, SkipCompatCheck: true, Stdout: &out2, Stderr: &err2})
	if err != nil || code2 != 0 {
		t.Fatalf("warm chain run failed (code=%d, err=%v)\n%s\n%s", code2, err, out2.String(), err2.String())
	}
	if !strings.Contains(out2.String(), "[ptc: 1 cached + 0 run]") {
		t.Fatalf("expected chained sitecustomize test cached, got:\n%s", out2.String())
	}
}

func TestPythonSubprocessPosixSpawnPathCountedOnce(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping posix_spawn subprocess test: no python with pytest found")
	}

	proj := resolveRealPath(t.TempDir())
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(proj, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		ageTestFile(t, p)
	}

	write("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	write("ptc.json", `{"isolate": true, "revalidateRate": 0}`)
	write("data/spawn.txt", "spawn-1\n")
	write("data/nested.txt", "nested-1\n")

	// close_fds=False is the path that calls os.posix_spawn after the
	// subprocess.Popen audit event. One child, one count.
	write("tests/test_closefds.py", `import subprocess, sys

def test_reads_through_posix_spawn_path():
    res = subprocess.run(
        [sys.executable, "-c", "print(open('data/spawn.txt').read().strip())"],
        capture_output=True, text=True, check=True, close_fds=False,
    )
    assert res.stdout.strip() == "spawn-1"
`)

	write("tests/test_nested_closefds.py", `import subprocess, sys

def test_child_also_uses_posix_spawn_path():
    inner = "print(open('data/nested.txt').read().strip())"
    outer = (
        "import subprocess, sys; "
        "r = subprocess.run([sys.executable, '-c', %r], capture_output=True, text=True, check=True, close_fds=False); "
        "print(r.stdout.strip())"
    ) % inner
    res = subprocess.run([sys.executable, "-c", outer], capture_output=True, text=True, check=True, close_fds=False)
    assert res.stdout.strip() == "nested-1"
`)

	write("tests/test_sigkill_closefds.py", `import subprocess, sys

def test_killed_child_on_posix_spawn_path():
    res = subprocess.run(
        [sys.executable, "-c", "import os, signal; os.kill(os.getpid(), signal.SIGKILL)"],
        close_fds=False,
    )
    assert res.returncode != 0
`)

	// A direct os.posix_spawn is not a Popen, so it is counted as its own spawn.
	// os.environ carries the tracer's PYTHONPATH: the child is traced, one
	// done record arrives, and the file is cached. An empty env does not
	// carry the tracer, so no done record arrives and the file stays
	// uncacheable (subprocess.untraced). Both are the behaviour before this fix.
	write("tests/test_direct_posix_spawn.py", `import os, sys

def test_direct_posix_spawn_reaped():
    assert hasattr(os, "posix_spawn")
    pid = os.posix_spawn(sys.executable, [sys.executable, "-c", "print('ok')"], os.environ)
    waited, status = os.waitpid(pid, 0)
    assert waited == pid
    assert os.waitstatus_to_exitcode(status) == 0
`)
	write("tests/test_direct_posix_spawn_empty.py", `import os, sys

def test_direct_posix_spawn_empty_env():
    assert hasattr(os, "posix_spawn")
    pid = os.posix_spawn(sys.executable, [sys.executable, "-c", "print('ok')"], {})
    waited, _status = os.waitpid(pid, 0)
    assert waited == pid
`)

	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	runOnce := func() (string, int) {
		t.Helper()
		var out, errBuf bytes.Buffer
		code, err := New().RunTests(context.Background(), RunOptions{
			WorkDir:         proj,
			NoRevalidate:    true,
			SkipCompatCheck: true,
			Stdout:          &out,
			Stderr:          &errBuf,
		})
		if err != nil {
			t.Fatalf("RunTests failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, out.String(), errBuf.String())
		}
		return out.String(), code
	}

	out1, code1 := runOnce()
	if code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 5 run]") {
		t.Fatalf("expected cold 0 cached + 5 run (code=%d), got:\n%s", code1, out1)
	}

	out2, code2 := runOnce()
	if code2 != 0 {
		t.Fatalf("warm run failed (code=%d):\n%s", code2, out2)
	}
	for _, cached := range []string{"test_closefds.py", "test_nested_closefds.py", "test_direct_posix_spawn.py"} {
		if !strings.Contains(out2, cached+" . (cached)") {
			t.Fatalf("expected %s cached, got:\n%s", cached, out2)
		}
	}
	for _, uncached := range []string{"test_sigkill_closefds.py", "test_direct_posix_spawn_empty.py"} {
		if strings.Contains(out2, uncached+" . (cached)") {
			t.Fatalf("expected %s never cached, got:\n%s", uncached, out2)
		}
	}
	if !strings.Contains(out2, "[ptc: 3 cached + 2 run]") {
		t.Fatalf("expected 3 cached + 2 run, got:\n%s", out2)
	}

	write("data/spawn.txt", "spawn-2\n")
	outEdit, codeEdit := runOnce()
	if codeEdit != 1 {
		t.Fatalf("expected exit 1 after data/spawn.txt changed, got %d\n%s", codeEdit, outEdit)
	}
	if strings.Contains(outEdit, "test_closefds.py . (cached)") {
		t.Fatalf("test_closefds.py must rerun when data/spawn.txt changes, got:\n%s", outEdit)
	}
	if !strings.Contains(outEdit, "test_nested_closefds.py . (cached)") {
		t.Fatalf("test_nested_closefds.py must stay cached, got:\n%s", outEdit)
	}
}
