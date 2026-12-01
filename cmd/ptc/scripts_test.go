package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/chsotelo/pytestcache/internal/integrate"
)

func repoRootFromCmdPTC(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func isolatedScriptEnv(home, zdotdir, prefix string, extra ...string) []string {
	var env []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch k {
		case "HOME", "ZDOTDIR", "PREFIX", "PYTHONPATH", "PTC_HOOK_DIR", "PTC_DISABLE", "PTC_VERSION":
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"HOME="+home,
		"ZDOTDIR="+zdotdir,
		"PREFIX="+prefix,
	)
	return append(env, extra...)
}

func TestInstallAndUninstallScripts(t *testing.T) {
	root := repoRootFromCmdPTC(t)
	installScript := filepath.Join(root, "scripts", "install.sh")
	uninstallScript := filepath.Join(root, "scripts", "uninstall.sh")

	home := t.TempDir()
	zdot := filepath.Join(home, "zdot")
	prefix := filepath.Join(home, "prefix")
	if err := os.MkdirAll(zdot, 0o755); err != nil {
		t.Fatal(err)
	}

	// Pre-populate rc files with user config to test exact preservation & restoration.
	origZsh := "# existing zshenv\nexport FOO=bar\n"
	origBash := "# existing bashrc\nexport BAZ=qux\n"
	if err := os.WriteFile(filepath.Join(zdot, ".zshenv"), []byte(origZsh), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".bashrc"), []byte(origBash), 0o644); err != nil {
		t.Fatal(err)
	}

	env := isolatedScriptEnv(home, zdot, prefix, "PTC_VERSION=v0.4.2-test")

	// 1. Install from source checkout.
	if out, code := runCmd(t, "bash", []string{installScript}, root, env); code != 0 {
		t.Fatalf("install.sh failed (code=%d):\n%s", code, out)
	}

	ptcBin := filepath.Join(prefix, "bin", "ptc")
	hookFile := integrate.HookPath(ptcBin)
	installedUninstaller := filepath.Join(prefix, "lib", "pytestcache", "uninstall.sh")

	verOut, verCode := runCmd(t, ptcBin, []string{"version"}, root, env)
	if verCode != 0 || strings.TrimSpace(verOut) != "ptc v0.4.2-test" {
		t.Fatalf("installed ptc version = %q (code=%d)", verOut, verCode)
	}
	gotHook, err := os.ReadFile(hookFile)
	if err != nil || string(gotHook) != string(integrate.HookSource()) {
		t.Fatalf("installed hook mismatch: err=%v", err)
	}
	if _, err := os.Stat(installedUninstaller); err != nil {
		t.Fatalf("missing installed uninstaller: %v", err)
	}

	// 2. Idempotency: running install.sh again produces identical rc files (1 block each).
	zshAfter1, _ := os.ReadFile(filepath.Join(zdot, ".zshenv"))
	bashAfter1, _ := os.ReadFile(filepath.Join(home, ".bashrc"))
	if out, code := runCmd(t, "bash", []string{installScript}, root, env); code != 0 {
		t.Fatalf("second install.sh failed (code=%d):\n%s", code, out)
	}
	zshAfter2, _ := os.ReadFile(filepath.Join(zdot, ".zshenv"))
	bashAfter2, _ := os.ReadFile(filepath.Join(home, ".bashrc"))
	if string(zshAfter1) != string(zshAfter2) || string(bashAfter1) != string(bashAfter2) {
		t.Fatalf("install.sh was not idempotent")
	}
	if strings.Count(string(zshAfter2), "# >>> pytestcache (ptc) >>>") != 1 {
		t.Fatalf("expected exactly one block in .zshenv:\n%s", zshAfter2)
	}
	if strings.Count(string(bashAfter2), "# >>> pytestcache (ptc) >>>") != 1 {
		t.Fatalf("expected exactly one block in .bashrc:\n%s", bashAfter2)
	}

	// 3. Sourcing the rc block in bash (and zsh if present) exports PYTHONPATH once without duplicates.
	bashEval, bashCode := runCmd(t, "bash", []string{"-c", ". " + filepath.Join(home, ".bashrc") + " && . " + filepath.Join(home, ".bashrc") + ` && printf "%s" "$PYTHONPATH"`}, home, env)
	if bashCode != 0 || bashEval != integrate.HookDir(ptcBin) {
		t.Fatalf("sourcing .bashrc twice gave PYTHONPATH=%q (code=%d)", bashEval, bashCode)
	}
	if zshBin, err := exec.LookPath("zsh"); err == nil {
		zshEval, zshCode := runCmd(t, zshBin, []string{"-c", `printf "%s" "$PYTHONPATH"`}, home, env)
		if zshCode != 0 || zshEval != integrate.HookDir(ptcBin) {
			t.Fatalf("zsh loading .zshenv gave PYTHONPATH=%q (code=%d)", zshEval, zshCode)
		}
	}

	// 4. Uninstall --keep-binary removes rc blocks and hook, keeps ptc binary.
	if out, code := runCmd(t, "bash", []string{installedUninstaller, "--keep-binary"}, home, env); code != 0 {
		t.Fatalf("uninstall --keep-binary failed (code=%d):\n%s", code, out)
	}
	if _, err := os.Stat(ptcBin); err != nil {
		t.Fatalf("--keep-binary should keep ptc binary: %v", err)
	}
	if _, err := os.Stat(hookFile); !os.IsNotExist(err) {
		t.Fatalf("hook file should be removed, stat err=%v", err)
	}

	// Reinstall, then full uninstall: restores rc files byte-for-byte and removes binary + lib dir.
	if out, code := runCmd(t, "bash", []string{installScript}, root, env); code != 0 {
		t.Fatalf("reinstall failed (code=%d):\n%s", code, out)
	}
	if out, code := runCmd(t, "bash", []string{uninstallScript}, home, env); code != 0 {
		t.Fatalf("full uninstall failed (code=%d):\n%s", code, out)
	}
	zshFinal, _ := os.ReadFile(filepath.Join(zdot, ".zshenv"))
	bashFinal, _ := os.ReadFile(filepath.Join(home, ".bashrc"))
	if string(zshFinal) != origZsh {
		t.Fatalf(".zshenv not restored:\ngot:  %q\nwant: %q", string(zshFinal), origZsh)
	}
	if string(bashFinal) != origBash {
		t.Fatalf(".bashrc not restored:\ngot:  %q\nwant: %q", string(bashFinal), origBash)
	}
	for _, gone := range []string{ptcBin, hookFile, filepath.Join(prefix, "lib", "pytestcache")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed after full uninstall (err=%v)", gone, err)
		}
	}
}

func TestInstallNoIntegrationsAndBrokenBinaryGuard(t *testing.T) {
	root := repoRootFromCmdPTC(t)
	installScript := filepath.Join(root, "scripts", "install.sh")

	// 1. --no-integrations installs binary only and leaves rc files untouched.
	home := t.TempDir()
	zdot := filepath.Join(home, "zdot")
	prefix := filepath.Join(home, "prefix")
	if err := os.MkdirAll(zdot, 0o755); err != nil {
		t.Fatal(err)
	}
	env := isolatedScriptEnv(home, zdot, prefix, "PTC_VERSION=v0.5.0-noint")
	if out, code := runCmd(t, "bash", []string{installScript, "--no-integrations"}, root, env); code != 0 {
		t.Fatalf("install.sh --no-integrations failed (code=%d):\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(prefix, "bin", "ptc")); err != nil {
		t.Fatalf("expected ptc binary installed: %v", err)
	}
	for _, absent := range []string{
		filepath.Join(zdot, ".zshenv"),
		filepath.Join(home, ".bashrc"),
		filepath.Join(prefix, "lib", "pytestcache"),
	} {
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("--no-integrations must not create %s", absent)
		}
	}

	// 2. Prebuilt broken binary must NOT replace an existing working ptc.
	stage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stage, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stage, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFileForTest(installScript, filepath.Join(stage, "scripts", "install.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFileForTest(filepath.Join(root, "scripts", "uninstall.sh"), filepath.Join(stage, "scripts", "uninstall.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "bin", "ptc"), []byte("#!/bin/sh\necho bad\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes, err := os.ReadFile(filepath.Join(prefix, "bin", "ptc"))
	if err != nil {
		t.Fatal(err)
	}
	outFail, codeFail := runCmd(t, "bash", []string{filepath.Join(stage, "scripts", "install.sh"), "--no-integrations"}, stage, env)
	if codeFail == 0 {
		t.Fatalf("expected broken prebuilt binary to fail verification:\n%s", outFail)
	}
	afterBytes, _ := os.ReadFile(filepath.Join(prefix, "bin", "ptc"))
	if string(afterBytes) != string(origBytes) {
		t.Fatal("broken binary overwrote existing ptc")
	}
}

func TestGetScriptWithLocalArchiveAndChecksum(t *testing.T) {
	root := repoRootFromCmdPTC(t)
	getScript := filepath.Join(root, "scripts", "get.sh")

	// Build a local prebuilt archive matching current OS/arch.
	name := "pytestcache_" + runtime.GOOS + "_" + runtime.GOARCH
	stageParent := t.TempDir()
	stage := filepath.Join(stageParent, name)
	if err := os.MkdirAll(filepath.Join(stage, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stage, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-ldflags", "-X main.version=v1.0.0-archive", "-o", filepath.Join(stage, "bin", "ptc"), ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	if err := copyFileForTest(filepath.Join(root, "scripts", "install.sh"), filepath.Join(stage, "scripts", "install.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFileForTest(filepath.Join(root, "scripts", "uninstall.sh"), filepath.Join(stage, "scripts", "uninstall.sh"), 0o755); err != nil {
		t.Fatal(err)
	}

	serveDir := t.TempDir()
	tgzPath := filepath.Join(serveDir, name+".tar.gz")
	if err := writeTarGzDir(stageParent, name, tgzPath); err != nil {
		t.Fatal(err)
	}
	rawArchive, err := os.ReadFile(tgzPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(rawArchive)
	checksumsPath := filepath.Join(serveDir, "checksums.txt")
	if err := os.WriteFile(checksumsPath, []byte(hex.EncodeToString(sum[:])+"  "+name+".tar.gz\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	zdot := filepath.Join(home, "zdot")
	prefix := filepath.Join(home, "prefix")
	if err := os.MkdirAll(zdot, 0o755); err != nil {
		t.Fatal(err)
	}
	env := isolatedScriptEnv(home, zdot, prefix, "PYTESTCACHE_DOWNLOAD_URL=file://"+serveDir)

	if out, code := runCmd(t, "sh", []string{getScript, "--no-integrations"}, root, env); code != 0 {
		t.Fatalf("get.sh failed (code=%d):\n%s", code, out)
	}
	verOut, verCode := runCmd(t, filepath.Join(prefix, "bin", "ptc"), []string{"version"}, root, env)
	if verCode != 0 || strings.TrimSpace(verOut) != "ptc v1.0.0-archive" {
		t.Fatalf("unexpected version from get.sh install: %q (code=%d)", verOut, verCode)
	}

	// Corrupt checksums.txt -> get.sh must refuse to install.
	if err := os.WriteFile(checksumsPath, []byte(strings.Repeat("0", 64)+"  "+name+".tar.gz\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outBad, codeBad := runCmd(t, "sh", []string{getScript, "--no-integrations"}, root, env)
	if codeBad == 0 || !strings.Contains(outBad, "checksum mismatch") {
		t.Fatalf("expected checksum mismatch failure, got code=%d:\n%s", codeBad, outBad)
	}
}

func TestReleaseAndMatrixScriptsSyntax(t *testing.T) {
	root := repoRootFromCmdPTC(t)
	for _, script := range []string{
		filepath.Join(root, "scripts", "install.sh"),
		filepath.Join(root, "scripts", "uninstall.sh"),
		filepath.Join(root, "scripts", "release.sh"),
		filepath.Join(root, "research", "matrix", "run_matrix.sh"),
	} {
		if out, err := exec.Command("bash", "-n", script).CombinedOutput(); err != nil {
			t.Fatalf("bash -n %s failed: %v\n%s", script, err, out)
		}
	}
	if out, err := exec.Command("sh", "-n", filepath.Join(root, "scripts", "get.sh")).CombinedOutput(); err != nil {
		t.Fatalf("sh -n get.sh failed: %v\n%s", err, out)
	}
	// Verify run_matrix.sh uses a portable mktemp template (>= 6 X's).
	matBytes, err := os.ReadFile(filepath.Join(root, "research", "matrix", "run_matrix.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(matBytes), "mktemp -t ") || !strings.Contains(string(matBytes), ".XXXXXX") {
		t.Fatalf("run_matrix.sh mktemp is not portable")
	}

	// Verify release.sh rejects bad version tags cleanly without touching dist/.
	outBad, codeBad := runCmd(t, "bash", []string{filepath.Join(root, "scripts", "release.sh"), "badver"}, root, nil)
	if codeBad != 2 || !strings.Contains(outBad, "v1.2.3") {
		t.Fatalf("expected usage error for invalid tag, got code=%d:\n%s", codeBad, outBad)
	}
}

func copyFileForTest(src, dst string, mode os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, mode)
}

func writeTarGzDir(parentDir, dirName, outPath string) error {
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	defer gw.Close()
	tw := tar.NewWriter(gw)
	defer tw.Close()

	base := filepath.Join(parentDir, dirName)
	return filepath.Walk(base, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(parentDir, path)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() && !strings.HasSuffix(hdr.Name, "/") {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(tw, src)
		return err
	})
}
