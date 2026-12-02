package hub

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"fleetdeck/internal/protocol"
)

// worktreeRequestTimeout bounds one proxied git operation (status is fast,
// merge can take longer on a large repository).
const worktreeRequestTimeout = 2 * time.Minute

// applyTaskWorktree records the checkout a node created for a worktree task.
// The node reports it right after cutting the branch, before the adapter runs.
func (h *Hub) applyTaskWorktree(ctx context.Context, report protocol.TaskWorktree) {
	if report.TaskID == "" {
		return
	}
	if report.Error != "" {
		// The node already failed the session with the same reason; the task
		// itself keeps awaiting_user/enabled state so a retry can try again.
		h.log.Warn("node could not create worktree",
			"task_id", report.TaskID, "err", report.Error)
		return
	}
	updated, err := h.store.Queries().SetTaskWorktree(ctx, report.TaskID, report.Path, report.Branch, report.Base)
	if err != nil {
		h.log.Warn("store task worktree", "task_id", report.TaskID, "err", err)
		return
	}
	h.invalidateTasks(ctx, updated.WorkspaceID)
	h.publishWorktree(updated)
}

func (h *Hub) publishWorktree(task protocol.Task) {
	h.bus.Publish(protocol.Event{
		Type: protocol.EvTaskWorktreeChanged,
		Data: protocol.TaskWorktreeChanged{TaskID: task.ID, Worktree: task.Worktree},
	})
}

// requestWorktree sends one worktree.req to a node and waits for the matching
// response. It is the git twin of requestFSList.
func (h *Hub) requestWorktree(ctx context.Context, nodeID string, req protocol.WorktreeRequest) (protocol.WorktreeResponse, error) {
	req.ReqID = fmt.Sprintf("wt-%d", time.Now().UnixNano())
	ch := make(chan protocol.WorktreeResponse, 1)
	h.wtMu.Lock()
	h.wtWait[req.ReqID] = ch
	h.wtMu.Unlock()
	defer func() {
		h.wtMu.Lock()
		delete(h.wtWait, req.ReqID)
		h.wtMu.Unlock()
	}()

	if !h.sendToNode(nodeID, protocol.NewEnvelope(protocol.MsgWorktree, req)) {
		return protocol.WorktreeResponse{}, fmt.Errorf("%w: %s", errNodeOffline, nodeID)
	}
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return protocol.WorktreeResponse{}, fmt.Errorf("worktree request timed out: %w", ctx.Err())
	}
}

// handleWorktreeResponse routes a node's answer to its waiter.
func (h *Hub) handleWorktreeResponse(resp protocol.WorktreeResponse) {
	h.wtMu.Lock()
	ch := h.wtWait[resp.ReqID]
	h.wtMu.Unlock()
	if ch == nil {
		h.log.Debug("dropping worktree response with no waiter", "req_id", resp.ReqID)
		return
	}
	select {
	case ch <- resp:
	default:
	}
}

// worktreeTarget resolves the owning workspace and the active checkout of a
// task, or writes the HTTP error and reports false.
func (h *Hub) worktreeTarget(w http.ResponseWriter, task protocol.Task) (protocol.Workspace, protocol.Worktree, bool) {
	wt := task.Worktree
	if wt == nil || wt.Path == "" {
		writeError(w, http.StatusConflict, "task has no worktree checkout")
		return protocol.Workspace{}, protocol.Worktree{}, false
	}
	ws, err := h.store.Queries().GetWorkspace(context.Background(), task.WorkspaceID)
	if err != nil {
		h.serverError(w, "get workspace", err)
		return protocol.Workspace{}, protocol.Worktree{}, false
	}
	return ws, *wt, true
}

// handleGetTaskWorktree serves GET /api/tasks/{id}/worktree: branch/base and
// the pending change summary, computed live by the owning node.
func (h *Hub) handleGetTaskWorktree(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	task, err := h.taskVisibleTo(ctx, userOf(r), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	ws, wt, ok := h.worktreeTarget(w, task)
	if !ok {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, worktreeRequestTimeout)
	defer cancel()
	resp, err := h.requestWorktree(reqCtx, ws.NodeID, protocol.WorktreeRequest{
		Op:       protocol.WorktreeOpStatus,
		TaskID:   task.ID,
		RepoPath: ws.Path,
		Path:     wt.Path,
		Branch:   wt.Branch,
		Base:     wt.Base,
	})
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if resp.Error != "" {
		writeError(w, http.StatusBadGateway, resp.Error)
		return
	}
	writeJSON(w, http.StatusOK, resp.Status)
}

// handleGetTaskWorktreeDiff serves GET /api/tasks/{id}/worktree/diff: the
// checkout's unified patch, rendered on demand by the owning node. Keeping it
// separate from the status probe means the session page can poll the summary
// without transferring a diff on every refresh.
func (h *Hub) handleGetTaskWorktreeDiff(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	task, err := h.taskVisibleTo(ctx, userOf(r), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	ws, wt, ok := h.worktreeTarget(w, task)
	if !ok {
		return
	}
	if wt.MergedAt != nil || wt.DiscardedAt != nil {
		writeError(w, http.StatusConflict, "worktree already finalized")
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, worktreeRequestTimeout)
	defer cancel()
	resp, err := h.requestWorktree(reqCtx, ws.NodeID, protocol.WorktreeRequest{
		Op:       protocol.WorktreeOpDiff,
		TaskID:   task.ID,
		RepoPath: ws.Path,
		Path:     wt.Path,
		Branch:   wt.Branch,
		Base:     wt.Base,
	})
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if resp.Error != "" {
		writeError(w, http.StatusBadGateway, resp.Error)
		return
	}
	if resp.Diff == nil {
		writeError(w, http.StatusBadGateway, "node returned no diff")
		return
	}
	writeJSON(w, http.StatusOK, resp.Diff)
}

// finalizeWorktree serves merge and discard: the node performs the git work,
// then the hub records the outcome and completes a review-parked task.
func (h *Hub) finalizeWorktree(w http.ResponseWriter, r *http.Request, op string) {
	ctx := r.Context()
	task, err := h.taskVisibleTo(ctx, userOf(r), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	ws, wt, ok := h.worktreeTarget(w, task)
	if !ok {
		return
	}
	if wt.MergedAt != nil || wt.DiscardedAt != nil {
		writeError(w, http.StatusConflict, "worktree already finalized")
		return
	}
	if task.Status == protocol.TaskRunning || task.Status == protocol.TaskWaiting {
		writeError(w, http.StatusConflict, "finish or park the task before finalizing its worktree")
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, worktreeRequestTimeout)
	defer cancel()
	resp, err := h.requestWorktree(reqCtx, ws.NodeID, protocol.WorktreeRequest{
		Op:       op,
		TaskID:   task.ID,
		RepoPath: ws.Path,
		Path:     wt.Path,
		Branch:   wt.Branch,
		Base:     wt.Base,
		Message:  task.Title,
	})
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if len(resp.Conflicts) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":     resp.Error,
			"conflicts": resp.Conflicts,
		})
		return
	}
	if resp.Error != "" {
		// The node reached the request and reported a repository-state failure
		// (dirty base, wrong branch, commit hook rejection). Return the exact
		// git/hook message as a conflict, not a gateway error: the node is
		// reachable and the caller needs the reason to act on it.
		writeError(w, http.StatusConflict, resp.Error)
		return
	}

	var updated protocol.Task
	if op == protocol.WorktreeOpMerge {
		updated, err = h.store.Queries().SetTaskWorktreeMerged(ctx, task.ID)
	} else {
		updated, err = h.store.Queries().SetTaskWorktreeDiscarded(ctx, task.ID)
	}
	if err != nil {
		h.serverError(w, "record worktree outcome", err)
		return
	}
	h.invalidateTasks(ctx, updated.WorkspaceID)
	h.publishWorktree(updated)
	// Finalizing is the operator's review decision: the task is complete.
	if updated.Status == protocol.TaskAwaitingUser {
		h.moveTaskTo(ctx, updated, protocol.TaskDone)
		if fresh, err := h.store.Queries().GetTask(ctx, updated.ID); err == nil {
			updated = fresh
		}
	}
	writeJSON(w, http.StatusOK, updated)
}

// cleanupTaskWorktree removes an archived task's checkout while keeping its
// branch (the commits stay reachable). Best-effort: the archive already
// succeeded and an offline node must not fail it.
func (h *Hub) cleanupTaskWorktree(ctx context.Context, task protocol.Task) {
	wt := task.Worktree
	if wt == nil || wt.Path == "" || wt.MergedAt != nil || wt.DiscardedAt != nil {
		return
	}
	ws, err := h.store.Queries().GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, worktreeRequestTimeout)
	defer cancel()
	resp, err := h.requestWorktree(reqCtx, ws.NodeID, protocol.WorktreeRequest{
		Op:       protocol.WorktreeOpCleanup,
		TaskID:   task.ID,
		RepoPath: ws.Path,
		Path:     wt.Path,
		Branch:   wt.Branch,
		Base:     wt.Base,
	})
	if err != nil {
		h.log.Debug("worktree cleanup skipped", "task_id", task.ID, "err", err)
		return
	}
	if resp.Error != "" {
		h.log.Warn("worktree cleanup failed", "task_id", task.ID, "err", resp.Error)
		return
	}
	// The directory is gone; clear the path so a later resume runs in the
	// shared workspace instead of a missing checkout. Branch/base stay as the
	// record of what was created.
	if updated, err := h.store.Queries().SetTaskWorktree(ctx, task.ID, "", wt.Branch, wt.Base); err == nil {
		h.invalidateTasks(ctx, updated.WorkspaceID)
		h.publishWorktree(updated)
	}
}

// handleMergeTaskWorktree serves POST /api/tasks/{id}/worktree/merge.
func (h *Hub) handleMergeTaskWorktree(w http.ResponseWriter, r *http.Request) {
	h.finalizeWorktree(w, r, protocol.WorktreeOpMerge)
}

// handleDiscardTaskWorktree serves POST /api/tasks/{id}/worktree/discard.
func (h *Hub) handleDiscardTaskWorktree(w http.ResponseWriter, r *http.Request) {
	h.finalizeWorktree(w, r, protocol.WorktreeOpDiscard)
}
