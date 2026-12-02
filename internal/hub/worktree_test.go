package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"fleetdeck/internal/protocol"
)

// TestTaskWorktreeLifecycle wires a scripted node that reports a checkout on
// task.start and answers worktree.req. It pins the hub contract: the create
// flag survives, the reported path is stored and exposed, status is proxied,
// and merge finalizes the checkout and completes the review-parked task.
func TestTaskWorktreeLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("hub integration test needs a live Postgres; skipped under -short")
	}

	_, st, ts, auth := newTestHub(t)
	c, nodeID := dialNode(t, ts, st, uniqueName("worktree-node"))
	defer func() { _ = c.Close() }()

	// gorilla/websocket allows one writer at a time; the scripted node and the
	// test both write (task reports vs. session events).
	var writeMu sync.Mutex
	write := func(env protocol.Envelope) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return c.WriteJSON(env)
	}

	go func() {
		for {
			var env protocol.Envelope
			if err := c.ReadJSON(&env); err != nil {
				return
			}
			switch env.Type {
			case protocol.MsgTaskStart:
				var cmd protocol.TaskStartCommand
				if env.Decode(&cmd) != nil || !cmd.Worktree {
					continue
				}
				short := cmd.TaskID
				if len(short) > 8 {
					short = short[:8]
				}
				write(protocol.NewEnvelope(protocol.MsgTaskWorktree, protocol.TaskWorktree{
					TaskID:    cmd.TaskID,
					SessionID: cmd.SessionID,
					Path:      "/tmp/fleetdeck-wt/" + short,
					Branch:    "fleetdeck/" + short,
					Base:      "main",
				}))
			case protocol.MsgWorktree:
				var req protocol.WorktreeRequest
				if env.Decode(&req) != nil {
					continue
				}
				resp := protocol.WorktreeResponse{ReqID: req.ReqID}
				if req.Op == protocol.WorktreeOpStatus {
					resp.Status = &protocol.WorktreeStatus{
						Path: req.Path, Branch: req.Branch, Base: req.Base,
						Commits: 2, DirtyFiles: 1, Insertions: 4,
					}
				}
				if req.Op == protocol.WorktreeOpDiff {
					resp.Diff = &protocol.WorktreeDiff{
						Base:  "0123456789abcdef",
						Patch: "diff --git a/a.txt b/a.txt\n+added\n",
					}
				}
				if req.Op == protocol.WorktreeOpMerge && strings.HasPrefix(req.Message, "fail-merge") {
					resp.Error = "treefmt: files were modified by this hook"
				}
				write(protocol.NewEnvelope(protocol.MsgWorktreeResp, resp))
			}
		}
	}()

	workspace := postJSON[protocol.Workspace](t, auth.token, ts.URL+"/api/workspaces", map[string]string{
		"node_id": nodeID, "name": uniqueName("worktree-ws"), "path": "/tmp/worktree-ws",
	})
	task := postJSON[protocol.Task](t, auth.token, ts.URL+"/api/tasks", map[string]any{
		"workspace_id": workspace.ID,
		"title":        uniqueName("worktree-task"),
		"prompt":       "do it",
		"agent_type":   "fake",
		"worktree":     true,
	})
	if task.Worktree == nil {
		t.Fatalf("task is not worktree-enabled: %+v", task.Worktree)
	}
	if task.SessionID == "" {
		t.Fatalf("task has no session: %+v", task)
	}

	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	var stored protocol.Task
	for {
		got, err := st.Queries().GetTask(ctx, task.ID)
		if err == nil {
			stored = got
		}
		if err == nil && stored.Worktree != nil && stored.Worktree.Path != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worktree was not recorded: %+v", stored.Worktree)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if stored.Worktree.Base != "main" || stored.Worktree.Branch == "" {
		t.Fatalf("worktree = %+v, want branch and main base", stored.Worktree)
	}

	// A finished turn parks the task for review (the merge precondition).
	if err := write(protocol.NewEnvelope(protocol.MsgEvent, protocol.Event{
		Type: protocol.EvSessionStateChanged,
		Data: protocol.SessionStateChanged{SessionID: task.SessionID, Status: protocol.SessionDone},
		Ts:   time.Now().UTC(),
	})); err != nil {
		t.Fatalf("write session done: %v", err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		got, err := st.Queries().GetTask(ctx, task.ID)
		if err == nil && got.Status == protocol.TaskAwaitingUser {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("task did not park for review; status %q (err %v)", got.Status, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	resp, raw := getRaw(t, auth.token, ts.URL+"/api/tasks/"+task.ID+"/worktree")
	requireStatus(t, "worktree status", resp, raw, http.StatusOK)
	var status protocol.WorktreeStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatalf("decode status: %v (%s)", err, raw)
	}
	if status.Commits != 2 || status.DirtyFiles != 1 {
		t.Fatalf("status = %+v, want the node's proxied summary", status)
	}

	resp, raw = getRaw(t, auth.token, ts.URL+"/api/tasks/"+task.ID+"/worktree/diff")
	requireStatus(t, "worktree diff", resp, raw, http.StatusOK)
	var diff protocol.WorktreeDiff
	if err := json.Unmarshal(raw, &diff); err != nil {
		t.Fatalf("decode diff: %v (%s)", err, raw)
	}
	if diff.Base != "0123456789abcdef" || !strings.Contains(diff.Patch, "+added") {
		t.Fatalf("diff = %+v, want the node's proxied patch", diff)
	}

	resp, raw = postRaw(t, auth.token, ts.URL+"/api/tasks/"+task.ID+"/worktree/merge", map[string]any{})
	requireStatus(t, "merge worktree", resp, raw, http.StatusOK)
	var merged protocol.Task
	if err := json.Unmarshal(raw, &merged); err != nil {
		t.Fatalf("decode merged task: %v (%s)", err, raw)
	}
	if merged.Status != protocol.TaskDone {
		t.Fatalf("task status after merge = %q, want done", merged.Status)
	}
	if merged.Worktree == nil || merged.Worktree.MergedAt == nil {
		t.Fatalf("merge outcome not recorded: %+v", merged.Worktree)
	}

	// The checkout is gone; a diff request must not reach the node.
	resp, raw = getRaw(t, auth.token, ts.URL+"/api/tasks/"+task.ID+"/worktree/diff")
	requireStatus(t, "diff after merge", resp, raw, http.StatusConflict)

	// Finalizing twice is rejected.
	resp, raw = postRaw(t, auth.token, ts.URL+"/api/tasks/"+task.ID+"/worktree/merge", map[string]any{})
	requireStatus(t, "merge twice", resp, raw, http.StatusConflict)

	// Discard path: a second task's checkout is removed and marked discarded.
	second := postJSON[protocol.Task](t, auth.token, ts.URL+"/api/tasks", map[string]any{
		"workspace_id": workspace.ID,
		"title":        uniqueName("worktree-discard"),
		"prompt":       "do it",
		"agent_type":   "fake",
		"worktree":     true,
	})
	deadline = time.Now().Add(10 * time.Second)
	for {
		got, err := st.Queries().GetTask(ctx, second.ID)
		if err == nil && got.Worktree != nil && got.Worktree.Path != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("second worktree was not recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := write(protocol.NewEnvelope(protocol.MsgEvent, protocol.Event{
		Type: protocol.EvSessionStateChanged,
		Data: protocol.SessionStateChanged{SessionID: second.SessionID, Status: protocol.SessionDone},
		Ts:   time.Now().UTC(),
	})); err != nil {
		t.Fatalf("write second session done: %v", err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		got, err := st.Queries().GetTask(ctx, second.ID)
		if err == nil && got.Status == protocol.TaskAwaitingUser {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("second task did not park for review")
		}
		time.Sleep(20 * time.Millisecond)
	}

	resp, raw = postRaw(t, auth.token, ts.URL+"/api/tasks/"+second.ID+"/worktree/discard", map[string]any{})
	requireStatus(t, "discard worktree", resp, raw, http.StatusOK)
	var discarded protocol.Task
	if err := json.Unmarshal(raw, &discarded); err != nil {
		t.Fatalf("decode discarded task: %v (%s)", err, raw)
	}
	if discarded.Status != protocol.TaskDone || discarded.Worktree == nil || discarded.Worktree.DiscardedAt == nil {
		t.Fatalf("discard outcome not recorded: %+v", discarded)
	}

	// A task without a worktree has no checkout to inspect.
	plain := createWorkspaceAndTask(t, auth.token, ts, nodeID)
	resp, raw = getRaw(t, auth.token, ts.URL+"/api/tasks/"+plain.ID+"/worktree")
	requireStatus(t, "plain task worktree", resp, raw, http.StatusConflict)

	// A repository-state failure (here: a rejected commit hook) is returned
	// with the node's exact error text, so the operator can act on it.
	failed := postJSON[protocol.Task](t, auth.token, ts.URL+"/api/tasks", map[string]any{
		"workspace_id": workspace.ID,
		"title":        uniqueName("fail-merge"),
		"prompt":       "do it",
		"agent_type":   "fake",
		"worktree":     true,
	})
	deadline = time.Now().Add(10 * time.Second)
	for {
		got, err := st.Queries().GetTask(ctx, failed.ID)
		if err == nil && got.Worktree != nil && got.Worktree.Path != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failing worktree was not recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := write(protocol.NewEnvelope(protocol.MsgEvent, protocol.Event{
		Type: protocol.EvSessionStateChanged,
		Data: protocol.SessionStateChanged{SessionID: failed.SessionID, Status: protocol.SessionDone},
		Ts:   time.Now().UTC(),
	})); err != nil {
		t.Fatalf("write failing session done: %v", err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		got, err := st.Queries().GetTask(ctx, failed.ID)
		if err == nil && got.Status == protocol.TaskAwaitingUser {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failing task did not park for review")
		}
		time.Sleep(20 * time.Millisecond)
	}
	resp, raw = postRaw(t, auth.token, ts.URL+"/api/tasks/"+failed.ID+"/worktree/merge", map[string]any{})
	requireStatus(t, "merge node error", resp, raw, http.StatusConflict)
	var failedBody map[string]string
	if err := json.Unmarshal(raw, &failedBody); err != nil {
		t.Fatalf("decode merge error: %v (%s)", err, raw)
	}
	if failedBody["error"] != "treefmt: files were modified by this hook" {
		t.Fatalf("merge error body = %q, want the node's message", failedBody["error"])
	}
}
