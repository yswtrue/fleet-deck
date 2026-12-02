package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	ctx := context.Background()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if _, err := run(ctx, dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	writeFile(t, filepath.Join(dir, "README.md"), "hello\n")
	if _, err := run(ctx, dir, "add", "."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := run(ctx, dir, "commit", "-q", "-m", "init"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestCreateStatusMerge(t *testing.T) {
	repo := initRepo(t)
	ctx := context.Background()

	wt, err := Create(ctx, repo, "12345678-0000-0000-0000-000000000000")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if wt.Base != "main" || wt.Branch != "fleetdeck/12345678" {
		t.Fatalf("worktree = %+v, want branch fleetdeck/12345678 on main", wt)
	}
	if _, err := os.Stat(wt.Path); err != nil {
		t.Fatalf("checkout missing: %v", err)
	}
	// The checkout must live outside the repo, or it would pollute the main
	// worktree's status.
	if strings.HasPrefix(wt.Path, repo+string(os.PathSeparator)) {
		t.Fatalf("checkout %q is inside repository %q", wt.Path, repo)
	}

	writeFile(t, filepath.Join(wt.Path, "feature.txt"), "work\n")
	status, err := Status(ctx, wt)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.DirtyFiles != 1 || status.Commits != 0 {
		t.Fatalf("status = %+v, want 1 dirty file and 0 commits", status)
	}

	conflicts, err := Merge(ctx, wt, "task change")
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("Merge = %v, conflicts %v", err, conflicts)
	}
	if _, err := os.Stat(filepath.Join(repo, "feature.txt")); err != nil {
		t.Fatalf("merge did not land in the main worktree: %v", err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("checkout still exists after merge (err %v)", err)
	}
	if _, err := run(ctx, repo, "rev-parse", "--verify", "refs/heads/"+wt.Branch); err != nil {
		t.Fatalf("branch was not kept after merge: %v", err)
	}
}

func TestDiscardRemovesCheckoutAndBranch(t *testing.T) {
	repo := initRepo(t)
	ctx := context.Background()

	wt, err := Create(ctx, repo, "abcdef00-0000-0000-0000-000000000000")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	writeFile(t, filepath.Join(wt.Path, "scratch.txt"), "wip\n")

	if err := Discard(ctx, wt); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("checkout still exists after discard (err %v)", err)
	}
	if _, err := run(ctx, repo, "rev-parse", "--verify", "refs/heads/"+wt.Branch); err == nil {
		t.Fatalf("branch %s still exists after discard", wt.Branch)
	}
}

func TestMergeConflictAborts(t *testing.T) {
	repo := initRepo(t)
	ctx := context.Background()

	wt, err := Create(ctx, repo, "deadbeef-0000-0000-0000-000000000000")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	writeFile(t, filepath.Join(wt.Path, "README.md"), "from the task\n")
	writeFile(t, filepath.Join(repo, "README.md"), "from the base\n")
	if _, err := run(ctx, repo, "commit", "-q", "-am", "base edit"); err != nil {
		t.Fatalf("commit base edit: %v", err)
	}

	conflicts, err := Merge(ctx, wt, "task edit")
	if err == nil {
		t.Fatal("Merge succeeded despite conflicting edits")
	}
	if len(conflicts) == 0 || conflicts[0] != "README.md" {
		t.Fatalf("conflicts = %v, want README.md", conflicts)
	}
	// The failed merge must be aborted, leaving the main worktree clean.
	if out, err := run(ctx, repo, "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("repository left dirty after aborted merge: %q (err %v)", out, err)
	}
}

func TestCreateRejectsNonRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if _, err := Create(context.Background(), t.TempDir(), "12345678-0000-0000-0000-000000000000"); err == nil {
		t.Fatal("Create succeeded outside a git repository")
	}
}
