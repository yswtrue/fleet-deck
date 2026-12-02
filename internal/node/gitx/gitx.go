// Package gitx creates and finalizes the per-task git worktrees FleetDeck
// runs isolated agent sessions in. Every operation shells out to git on the
// node host; the hub only bookkeeps the resulting path/branch.
//
// Layout: a task's checkout lives next to the repository root (never inside
// it, which would pollute the main worktree's status):
//
//	<parent of repo root>/.fleetdeck-worktrees/<task-short>-<base>
//
// The branch is cut from the repository's currently checked-out branch, so a
// merge target always exists and is a branch (a detached HEAD is rejected).
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"fleetdeck/internal/protocol"
)

// Worktree identifies one task checkout.
type Worktree struct {
	// Repo is the resolved repository root the checkout was cut from.
	Repo string
	// Path is the checkout directory.
	Path string
	// Branch is the task branch (fleetdeck/<task-short>).
	Branch string
	// Base is the repository branch the task branch was cut from.
	Base string
}

// ErrNotARepository reports a workspace that is not inside a git repository.
var ErrNotARepository = errors.New("workspace is not inside a git repository")

// repoLocks serializes git operations per repository: two tasks merging into
// the same base branch at once would race on the index.
var repoLocks sync.Map // map[string]*sync.Mutex

func lockFor(repo string) *sync.Mutex {
	m, _ := repoLocks.LoadOrStore(repo, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// ResolveRepo returns the repository root containing the workspace directory.
func ResolveRepo(ctx context.Context, workspacePath string) (string, error) {
	out, err := run(ctx, workspacePath, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNotARepository, err)
	}
	return strings.TrimSpace(out), nil
}

// Create cuts a new worktree for taskID from the repository's current branch.
// An already-registered checkout at the computed path is reused (a retried
// task must not fail because its checkout survived).
func Create(ctx context.Context, workspacePath, taskID string) (Worktree, error) {
	repo, err := ResolveRepo(ctx, workspacePath)
	if err != nil {
		return Worktree{}, err
	}
	mu := lockFor(repo)
	mu.Lock()
	defer mu.Unlock()

	base, err := currentBranch(ctx, repo)
	if err != nil {
		return Worktree{}, err
	}

	short := shortID(taskID)
	branch, err := availableBranch(ctx, repo, short)
	if err != nil {
		return Worktree{}, err
	}
	path := filepath.Join(filepath.Dir(repo), ".fleetdeck-worktrees", short+"-"+base)

	registered, err := worktreeRegistered(ctx, repo, path)
	if err != nil {
		return Worktree{}, err
	}
	if !registered {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return Worktree{}, fmt.Errorf("create worktree parent: %w", err)
		}
		// Reuse an existing branch (a retry after the checkout was removed).
		if _, err := run(ctx, repo, "rev-parse", "--verify", "refs/heads/"+branch); err == nil {
			_, err = run(ctx, repo, "worktree", "add", path, branch)
		} else {
			_, err = run(ctx, repo, "worktree", "add", "-b", branch, path, base)
		}
		if err != nil {
			return Worktree{}, fmt.Errorf("git worktree add: %w", err)
		}
	}
	return Worktree{Repo: repo, Path: path, Branch: branch, Base: base}, nil
}

// Status reports how far the checkout moved from its base and how much work
// is uncommitted.
func Status(ctx context.Context, wt Worktree) (protocol.WorktreeStatus, error) {
	status := protocol.WorktreeStatus{Path: wt.Path, Branch: wt.Branch, Base: wt.Base}

	if out, err := run(ctx, wt.Path, "rev-list", "--count", wt.Base+"..HEAD"); err == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil {
			status.Commits = n
		}
	}
	if out, err := run(ctx, wt.Path, "status", "--porcelain"); err == nil {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				status.DirtyFiles++
			}
		}
	}
	// Diff from the divergence point through the working tree: committed and
	// uncommitted changes in one number (untracked files are covered by
	// DirtyFiles only).
	if out, err := run(ctx, wt.Path, "diff", "--shortstat", diffBase(ctx, wt)); err == nil {
		status.Insertions, status.Deletions = parseShortstat(out)
	}
	return status, nil
}

// Diff bounds one checkout patch returned to the hub. A generated lockfile or
// vendored tree must not make the session page allocate megabytes.
const maxDiffBytes = 256 << 10

// maxUntrackedFileBytes skips an untracked file large enough that rendering
// its first 256 KiB would only produce a truncated wall of text.
const maxUntrackedFileBytes = 1 << 20

// Diff renders the checkout's changes as a unified diff: everything since the
// commit it diverged from Base, plus untracked files (which a plain
// `git diff` omits). The patch is capped at maxDiffBytes; Truncated reports
// that content (including skipped large untracked files) was dropped.
func Diff(ctx context.Context, wt Worktree) (protocol.WorktreeDiff, error) {
	base := diffBase(ctx, wt)
	diff := protocol.WorktreeDiff{Base: base}
	out := &limitedBuffer{limit: maxDiffBytes}

	// Exit code 1 is normal for --no-index diffs; for a plain diff it would
	// mean "differences found", so both are accepted here.
	if err := runDiff(ctx, wt.Path, out,
		"diff", "--no-color", "--no-ext-diff", "--unified=3", base, "--"); err != nil {
		return diff, fmt.Errorf("git diff: %w", err)
	}
	if untracked, err := run(ctx, wt.Path, "ls-files", "--others", "--exclude-standard", "-z"); err == nil {
		for _, rel := range strings.Split(untracked, "\x00") {
			if rel == "" || out.full() {
				break
			}
			info, err := os.Lstat(filepath.Join(wt.Path, rel))
			if err != nil || info.Size() > maxUntrackedFileBytes {
				out.truncated = true
				continue
			}
			// New files have no index entry, so render them against /dev/null.
			if err := runDiff(ctx, wt.Path, out,
				"diff", "--no-index", "--no-color", "--unified=3", "--", "/dev/null", rel); err != nil {
				out.truncated = true
			}
		}
	}
	diff.Patch = out.String()
	diff.Truncated = out.truncated
	return diff, nil
}

// diffBase resolves the commit the checkout diverged from its base branch, so
// a base branch that moved on after the checkout was cut does not show other
// people's commits in reverse. Falls back to the base branch name (or HEAD)
// when git cannot resolve the merge base.
func diffBase(ctx context.Context, wt Worktree) string {
	if wt.Base == "" {
		return "HEAD"
	}
	if out, err := run(ctx, wt.Path, "merge-base", wt.Base, "HEAD"); err == nil {
		if base := strings.TrimSpace(out); base != "" {
			return base
		}
	}
	return wt.Base
}

// runDiff streams one git diff into w. Exit code 1 means the paths differ and
// is not an error (git diff --no-index), while a normal diff exits 0.
func runDiff(ctx context.Context, dir string, w *limitedBuffer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Stdout = w
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return nil
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = err.Error()
	}
	return errors.New(msg)
}

// limitedBuffer keeps at most limit bytes and records that it dropped any
// excess, so a huge diff costs bounded memory while git still finishes.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	room := w.limit - w.buf.Len()
	if room <= 0 {
		w.truncated = true
		return len(p), nil
	}
	if len(p) > room {
		_, _ = w.buf.Write(p[:room])
		w.truncated = true
		return len(p), nil
	}
	_, _ = w.buf.Write(p)
	return len(p), nil
}

func (w *limitedBuffer) full() bool { return w.truncated || w.buf.Len() >= w.limit }

func (w *limitedBuffer) String() string {
	out := w.buf.String()
	if w.truncated {
		if i := strings.LastIndexByte(out, '\n'); i >= 0 {
			out = out[:i+1]
		}
	}
	return out
}

// Merge commits any pending work in the checkout, merges its branch into the
// base branch in the main worktree, then removes the checkout (the branch is
// kept). A conflict aborts the merge and returns the conflicting paths.
func Merge(ctx context.Context, wt Worktree, message string) ([]string, error) {
	mu := lockFor(wt.Repo)
	mu.Lock()
	defer mu.Unlock()

	if out, err := run(ctx, wt.Repo, "status", "--porcelain"); err != nil {
		return nil, fmt.Errorf("inspect repository: %w", err)
	} else if strings.TrimSpace(out) != "" {
		return nil, errors.New("the repository has uncommitted changes; commit or stash them first")
	}
	current, err := currentBranch(ctx, wt.Repo)
	if err != nil {
		return nil, err
	}
	if current != wt.Base {
		return nil, fmt.Errorf("the repository is on branch %q, not the worktree base %q", current, wt.Base)
	}

	// Everything the agent produced must be on the branch before merging.
	if _, err := run(ctx, wt.Path, "add", "-A"); err != nil {
		return nil, fmt.Errorf("stage worktree changes: %w", err)
	}
	if out, err := run(ctx, wt.Path, "status", "--porcelain"); err != nil {
		return nil, fmt.Errorf("inspect worktree changes: %w", err)
	} else if strings.TrimSpace(out) != "" {
		msg := strings.TrimSpace(message)
		if msg == "" {
			msg = "FleetDeck task changes"
		}
		if _, err := run(ctx, wt.Path,
			"-c", "user.name=FleetDeck", "-c", "user.email=fleetdeck@localhost",
			"commit", "-m", msg); err != nil {
			return nil, fmt.Errorf("commit worktree changes: %w", err)
		}
	}

	if _, err := run(ctx, wt.Repo, "merge", "--no-ff", "-m",
		fmt.Sprintf("fleetdeck: merge %s", wt.Branch), wt.Branch); err != nil {
		conflicts := conflictedFiles(ctx, wt.Repo)
		_, _ = run(ctx, wt.Repo, "merge", "--abort")
		if len(conflicts) > 0 {
			return conflicts, err
		}
		return nil, fmt.Errorf("merge %s: %w", wt.Branch, err)
	}
	// The merge landed; a stale checkout is noise from here on.
	_, _ = run(ctx, wt.Repo, "worktree", "remove", "--force", wt.Path)
	_, _ = run(ctx, wt.Repo, "worktree", "prune")
	return nil, nil
}

// Discard removes the checkout and deletes its branch.
func Discard(ctx context.Context, wt Worktree) error {
	mu := lockFor(wt.Repo)
	mu.Lock()
	defer mu.Unlock()

	_, _ = run(ctx, wt.Repo, "worktree", "remove", "--force", wt.Path)
	_, _ = run(ctx, wt.Repo, "worktree", "prune")
	if wt.Branch != "" {
		if _, err := run(ctx, wt.Repo, "branch", "-D", wt.Branch); err != nil {
			return fmt.Errorf("delete branch %s: %w", wt.Branch, err)
		}
	}
	return nil
}

// Cleanup removes the checkout but keeps its branch, so an archived task's
// commits are still reachable while the directory is freed.
func Cleanup(ctx context.Context, wt Worktree) error {
	mu := lockFor(wt.Repo)
	mu.Lock()
	defer mu.Unlock()

	_, _ = run(ctx, wt.Repo, "worktree", "remove", "--force", wt.Path)
	_, _ = run(ctx, wt.Repo, "worktree", "prune")
	return nil
}

// ---- helpers ---------------------------------------------------------------

func run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	return string(out), nil
}

func currentBranch(ctx context.Context, repo string) (string, error) {
	out, err := run(ctx, repo, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve base branch: %w", err)
	}
	branch := strings.TrimSpace(out)
	if branch == "HEAD" {
		return "", errors.New("the repository is in detached HEAD state; check out a branch before using worktrees")
	}
	return branch, nil
}

func shortID(taskID string) string {
	id := strings.ReplaceAll(taskID, "-", "")
	if len(id) > 8 {
		id = id[:8]
	}
	if id == "" {
		id = "task"
	}
	return id
}

func availableBranch(ctx context.Context, repo, short string) (string, error) {
	for i := range 20 {
		name := "fleetdeck/" + short
		if i > 0 {
			name = fmt.Sprintf("fleetdeck/%s-%d", short, i)
		}
		if _, err := run(ctx, repo, "rev-parse", "--verify", "refs/heads/"+name); err != nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("no free branch name for fleetdeck/%s", short)
}

func worktreeRegistered(ctx context.Context, repo, path string) (bool, error) {
	out, err := run(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("list worktrees: %w", err)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "worktree ") && strings.TrimSpace(strings.TrimPrefix(line, "worktree ")) == path {
			return true, nil
		}
	}
	return false, nil
}

func conflictedFiles(ctx context.Context, repo string) []string {
	out, err := run(ctx, repo, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	return files
}

var shortstatRe = regexp.MustCompile(`(\d+) insertions?\(\+\)|(\d+) deletions?\(-\)`)

func parseShortstat(out string) (insertions, deletions int) {
	for _, m := range shortstatRe.FindAllStringSubmatch(out, -1) {
		if m[1] != "" {
			insertions, _ = strconv.Atoi(m[1])
		}
		if m[2] != "" {
			deletions, _ = strconv.Atoi(m[2])
		}
	}
	return insertions, deletions
}
