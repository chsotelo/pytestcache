package pytest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestChangedFilesListsMergeBaseStagedModifiedUntracked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := resolveRealPath(t.TempDir())
	proj := filepath.Join(repo, "app")
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("app/src/committed.py", "1")
	write("app/src/staged.py", "1")
	write("app/src/modified.py", "1")
	write("app/src/stable.py", "1")
	write(".gitignore", "*.log\n")
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-qm", "base")
	runGit(t, repo, "tag", "base")

	write("app/src/committed.py", "2")
	runGit(t, repo, "commit", "-qam", "change")
	write("app/src/staged.py", "2")
	runGit(t, repo, "add", "app/src/staged.py")
	write("app/src/modified.py", "2")
	write("app/src/new file.py", "1")
	write("app/debug.log", "ignored")

	rel := func(files []string) string {
		var out []string
		for _, f := range files {
			r, err := filepath.Rel(repo, f)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, filepath.ToSlash(r))
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	got, err := changedFiles(context.Background(), proj, "base")
	if err != nil {
		t.Fatal(err)
	}
	want := "app/src/committed.py,app/src/modified.py,app/src/new file.py,app/src/staged.py"
	if rel(got) != want {
		t.Fatalf("since the base: got %s, want %s", rel(got), want)
	}

	got, err = changedFiles(context.Background(), proj, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "app/src/modified.py,app/src/new file.py,app/src/staged.py"; rel(got) != want {
		t.Fatalf("working tree only: got %s, want %s", rel(got), want)
	}

	if _, err := changedFiles(context.Background(), proj, "no-such-ref"); err == nil {
		t.Fatal("an unknown base must be an error")
	}
	if _, err := changedFiles(context.Background(), t.TempDir(), "HEAD"); err == nil {
		t.Fatal("a directory that is not a repository must be an error")
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=ptc",
		"GIT_AUTHOR_EMAIL=ptc@example.com",
		"GIT_COMMITTER_NAME=ptc",
		"GIT_COMMITTER_EMAIL=ptc@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
