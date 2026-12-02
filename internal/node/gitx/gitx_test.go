package gitx

import (
	"context"
	"fmt"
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

func TestDiffIncludesCommittedWorkingAndUntracked(t *testing.T) {
	repo := initRepo(t)
	ctx := context.Background()

	wt, err := Create(ctx, repo, "11112222-0000-0000-0000-000000000000")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// A committed task change.
	writeFile(t, filepath.Join(wt.Path, "README.md"), "hello\nworld\n")
	if _, err := run(ctx, wt.Path, "commit", "-q", "-am", "task change"); err != nil {
		t.Fatalf("commit task change: %v", err)
	}
	// An uncommitted tracked change and a file git diff does not see.
	writeFile(t, filepath.Join(wt.Path, "feature.txt"), "work\n")
	if _, err := run(ctx, wt.Path, "add", "feature.txt"); err != nil {
		t.Fatalf("stage feature: %v", err)
	}
	writeFile(t, filepath.Join(wt.Path, "scratch.txt"), "fresh\n")

	// The base branch moving on after the checkout was cut must not show up
	// as a reverse change in the task diff.
	writeFile(t, filepath.Join(repo, "other.txt"), "base\n")
	if _, err := run(ctx, repo, "add", "other.txt"); err != nil {
		t.Fatalf("add base file: %v", err)
	}
	if _, err := run(ctx, repo, "commit", "-q", "-m", "base moved"); err != nil {
		t.Fatalf("commit base file: %v", err)
	}

	diff, err := Diff(ctx, wt)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if diff.Base == "" || diff.Base == "main" {
		t.Fatalf("diff base = %q, want the resolved merge base", diff.Base)
	}
	for _, want := range []string{"README.md", "+world", "feature.txt", "scratch.txt", "@@"} {
		if !strings.Contains(diff.Patch, want) {
			t.Fatalf("patch missing %q:\n%s", want, diff.Patch)
		}
	}
	if strings.Contains(diff.Patch, "other.txt") {
		t.Fatalf("patch contains a base-branch commit made after the checkout:\n%s", diff.Patch)
	}
	if diff.Truncated {
		t.Fatal("small diff was marked truncated")
	}
}

func TestDiffTruncatesLargePatch(t *testing.T) {
	repo := initRepo(t)
	ctx := context.Background()

	wt, err := Create(ctx, repo, "33334444-0000-0000-0000-000000000000")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	var b strings.Builder
	for i := range 8000 {
		fmt.Fprintf(&b, "line %d with enough text to grow the patch quickly\n", i)
	}
	writeFile(t, filepath.Join(wt.Path, "large.txt"), b.String())

	diff, err := Diff(ctx, wt)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if !diff.Truncated {
		t.Fatal("large patch was not marked truncated")
	}
	if len(diff.Patch) > maxDiffBytes {
		t.Fatalf("patch is %d bytes, want at most %d", len(diff.Patch), maxDiffBytes)
	}
	if !strings.HasSuffix(diff.Patch, "\n") {
		t.Fatal("truncated patch does not end at a line boundary")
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
