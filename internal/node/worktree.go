package node

import (
	"context"
	"fmt"
	"time"

	"fleetdeck/internal/node/gitx"
	"fleetdeck/internal/protocol"
)

// worktreeTimeout bounds one proxied git operation. A merge on a large
// repository can take a while, but a wedged node must not hold the HTTP
// request open forever.
const worktreeTimeout = 2 * time.Minute

// handleWorktree serves one worktree.req from the hub: inspect, merge,
// discard, or clean up a task checkout. The result is always answered, so the
// hub's HTTP waiter never hangs on a git failure.
func (n *Node) handleWorktree(req protocol.WorktreeRequest) {
	resp := protocol.WorktreeResponse{ReqID: req.ReqID}
	send := func() { n.enqueue(protocol.NewEnvelope(protocol.MsgWorktreeResp, resp)) }

	ctx, cancel := context.WithTimeout(context.Background(), worktreeTimeout)
	defer cancel()

	repo := req.RepoPath
	if repo == "" {
		resp.Error = "repository path is missing"
		send()
		return
	}
	// Every op except status and diff needs the resolved repository root (the
	// workspace path may be a subdirectory of it).
	if req.Op != protocol.WorktreeOpStatus && req.Op != protocol.WorktreeOpDiff {
		resolved, err := gitx.ResolveRepo(ctx, repo)
		if err != nil {
			resp.Error = err.Error()
			send()
			return
		}
		repo = resolved
	}
	wt := gitx.Worktree{Repo: repo, Path: req.Path, Branch: req.Branch, Base: req.Base}

	switch req.Op {
	case protocol.WorktreeOpStatus:
		status, err := gitx.Status(ctx, wt)
		if err != nil {
			resp.Error = err.Error()
		} else {
			resp.Status = &status
		}
	case protocol.WorktreeOpDiff:
		diff, err := gitx.Diff(ctx, wt)
		if err != nil {
			resp.Error = err.Error()
		} else {
			resp.Diff = &diff
		}
	case protocol.WorktreeOpMerge:
		conflicts, err := gitx.Merge(ctx, wt, req.Message)
		resp.Conflicts = conflicts
		if err != nil {
			resp.Error = err.Error()
		}
	case protocol.WorktreeOpDiscard:
		if err := gitx.Discard(ctx, wt); err != nil {
			resp.Error = err.Error()
		}
	case protocol.WorktreeOpCleanup:
		if err := gitx.Cleanup(ctx, wt); err != nil {
			resp.Error = err.Error()
		}
	default:
		resp.Error = fmt.Sprintf("unknown worktree op %q", req.Op)
	}
	send()
}
