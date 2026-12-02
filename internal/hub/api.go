package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"fleetdeck/internal/protocol"
	"fleetdeck/internal/store"
	"fleetdeck/internal/version"
)

// routes registers every HTTP and WebSocket endpoint on mux. Auth gating is
// declared here, next to the route table, so the permission matrix is visible
// in one place:
//
//   - Open (no auth): GET /api/health, GET /api/auth/status,
//     POST /api/auth/setup, POST /api/auth/login, the SPA static files, and
//     /ws/node (join tokens authorize first registration; node tokens reconnect).
//   - requireAuth: every /api/* endpoint below plus /ws/web (?token=).
//   - requireAdmin: the /api/users* management plane
//     (including node bindings). Non-admin access follows the user<->node
//     binding with subtree inheritance; see canReadNode / canReadWorkspace.
func (h *Hub) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/health", h.handleHealth)

	mux.HandleFunc("GET /api/auth/status", h.handleAuthStatus)
	mux.HandleFunc("POST /api/auth/setup", h.handleAuthSetup)
	mux.HandleFunc("POST /api/auth/login", h.handleAuthLogin)
	mux.HandleFunc("POST /api/auth/logout", h.requireAuth(h.handleAuthLogout))
	mux.HandleFunc("GET /api/auth/me", h.requireAuth(h.handleAuthMe))

	mux.HandleFunc("GET /api/nodes", h.requireAuth(h.handleListNodes))
	mux.HandleFunc("GET /api/nodes/{id}", h.requireAuth(h.handleGetNode))
	mux.HandleFunc("GET /api/nodes/{id}/fs", h.requireAuth(h.handleNodeDirs))
	mux.HandleFunc("POST /api/nodes/join-tokens", h.requireAuth(h.handleCreateNodeJoinToken))

	mux.HandleFunc("GET /api/users", h.requireAdmin(h.handleListUsers))
	mux.HandleFunc("POST /api/users", h.requireAdmin(h.handleCreateUser))
	mux.HandleFunc("PATCH /api/users/{id}", h.requireAdmin(h.handlePatchUser))
	mux.HandleFunc("DELETE /api/users/{id}", h.requireAdmin(h.handleDeleteUser))
	mux.HandleFunc("GET /api/users/{id}/nodes", h.requireAdmin(h.handleGetUserNodes))
	mux.HandleFunc("PUT /api/users/{id}/nodes", h.requireAdmin(h.handleSetUserNodes))

	mux.HandleFunc("GET /api/workspaces", h.requireAuth(h.handleListWorkspaces))
	mux.HandleFunc("GET /api/workspaces/favorites", h.requireAuth(h.handleListFavoriteWorkspaces))
	mux.HandleFunc("GET /api/workspaces/{id}", h.requireWorkspaceAccess(h.handleGetWorkspace))
	// Last command list an agent type advertised in this workspace, used by
	// the new-task prompt before its session exists.
	mux.HandleFunc("GET /api/workspaces/{id}/commands", h.requireWorkspaceAccess(h.handleWorkspaceCommands))
	mux.HandleFunc("POST /api/workspaces", h.requireAuth(h.handleCreateWorkspace))
	mux.HandleFunc("PATCH /api/workspaces/{id}", h.requireWorkspaceAccess(h.handlePatchWorkspace))
	mux.HandleFunc("DELETE /api/workspaces/{id}", h.requireWorkspaceAccess(h.handleDeleteWorkspace))
	mux.HandleFunc("PUT /api/workspaces/{id}/favorite", h.requireWorkspaceAccess(h.handleAddWorkspaceFavorite))
	mux.HandleFunc("DELETE /api/workspaces/{id}/favorite", h.requireWorkspaceAccess(h.handleRemoveWorkspaceFavorite))

	mux.HandleFunc("GET /api/tasks", h.requireAuth(h.handleListTasks))
	mux.HandleFunc("POST /api/tasks", h.requireAuth(h.handleCreateTask))
	mux.HandleFunc("POST /api/tasks/{id}/start", h.requireAuth(h.handleStartTask))
	mux.HandleFunc("PATCH /api/tasks/{id}", h.requireAuth(h.handlePatchTask))
	mux.HandleFunc("GET /api/tasks/{id}/subtasks", h.requireAuth(h.handleListSubtasksByTask))
	mux.HandleFunc("GET /api/tasks/{id}/worktree", h.requireAuth(h.handleGetTaskWorktree))
	mux.HandleFunc("GET /api/tasks/{id}/worktree/diff", h.requireAuth(h.handleGetTaskWorktreeDiff))
	mux.HandleFunc("POST /api/tasks/{id}/worktree/merge", h.requireAuth(h.handleMergeTaskWorktree))
	mux.HandleFunc("POST /api/tasks/{id}/worktree/discard", h.requireAuth(h.handleDiscardTaskWorktree))

	mux.HandleFunc("GET /api/sessions/{id}", h.requireAuth(h.handleGetSession))
	mux.HandleFunc("GET /api/sessions/{id}/messages", h.requireAuth(h.handleListMessages))
	mux.HandleFunc("GET /api/sessions/{id}/events", h.requireAuth(h.handleListEvents))
	mux.HandleFunc("POST /api/sessions/{id}/send", h.requireAuth(h.handleSendMessage))
	mux.HandleFunc("POST /api/sessions/{id}/cancel", h.requireAuth(h.handleCancelSession))

	mux.HandleFunc("GET /api/stats/tokens", h.requireAuth(h.handleStatsTokens))
	mux.HandleFunc("GET /api/stats/tasks", h.requireAuth(h.handleStatsTasks))

	// Web Push: the browser fetches the VAPID key, registers its subscription,
	// and removes it on logout / when notifications are disabled.
	mux.HandleFunc("GET /api/push/public-key", h.requireAuth(h.handlePushPublicKey))
	mux.HandleFunc("POST /api/push/subscriptions", h.requireAuth(h.handleCreatePushSubscription))
	mux.HandleFunc("DELETE /api/push/subscriptions", h.requireAuth(h.handleDeletePushSubscription))

	mux.HandleFunc("GET /ws/web", h.handleWebWS)
	mux.HandleFunc("GET /ws/node", h.handleNodeWS)

	// Unknown API paths (including the removed workspace-member endpoints)
	// answer 404 JSON instead of falling through to the SPA. Each method gets
	// its own fallback so the patterns stay more specific than the catch-all
	// "GET /" below.
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete} {
		mux.HandleFunc(method+" /api/", func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "not found")
		})
	}

	// Embedded web UI; "/" is the catch-all, everything above is more specific.
	mux.HandleFunc("GET /", newSPAHandler(uiFS))
}

// ---- helpers ---------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (h *Hub) serverError(w http.ResponseWriter, msg string, err error) {
	h.log.Warn(msg, "err", err)
	writeError(w, http.StatusInternalServerError, msg)
}

func decodeBody(r *http.Request, v any) error {
	defer func() { _ = r.Body.Close() }()
	return json.NewDecoder(r.Body).Decode(v)
}

// ---- health ----------------------------------------------------------------

// handleHealth is the open liveness probe. version lets the web shell show
// which hub build it is talking to; older hubs omit it.
func (h *Hub) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": version.Version})
}

// ---- nodes -----------------------------------------------------------------

// nodesVisibleTo returns the node list for one user: every node for admins,
// only bound nodes for anyone else. It backs GET /api/nodes and the /ws/web
// hello frame so both report the same view.
func (h *Hub) nodesVisibleTo(ctx context.Context, user *store.User) ([]protocol.Node, error) {
	q := h.store.Queries()
	var (
		nodes []protocol.Node
		err   error
	)
	if user.Role == "admin" {
		nodes, err = q.ListNodes(ctx)
	} else {
		// Non-admins discover only the nodes they are bound to.
		nodes, err = q.ListNodesByUser(ctx, user.ID)
	}
	if err != nil {
		return nil, err
	}
	if nodes == nil {
		nodes = []protocol.Node{}
	}
	// Status is connectivity, not stored metadata: a row can say online from a
	// previous hub process, so always overlay the live registry.
	for i := range nodes {
		nodes[i].Status = h.liveNodeStatus(nodes[i].ID)
	}
	return nodes, nil
}

func (h *Hub) handleListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := h.nodesVisibleTo(r.Context(), userOf(r))
	if err != nil {
		h.serverError(w, "list nodes", err)
		return
	}
	writeJSON(w, http.StatusOK, nodes)
}

// handleGetNode serves GET /api/nodes/{id}: the single-node lookup the web UI
// deep links (/nodes/:nodeId) rely on. Admins see every node; non-admins only
// their bound nodes (unbound -> 404, no existence leak).
func (h *Hub) handleGetNode(w http.ResponseWriter, r *http.Request) {
	node, err := h.nodeVisibleTo(r.Context(), userOf(r), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "node not found")
		return
	}
	writeJSON(w, http.StatusOK, node)
}

// ---- workspaces ------------------------------------------------------------

func (h *Hub) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	nodeID := r.URL.Query().Get("node_id")
	if nodeID == "" {
		writeError(w, http.StatusBadRequest, "node_id is required")
		return
	}
	ctx := r.Context()
	// An unbound node is invisible: 404, never an empty list (no existence
	// leak). A binding covers the node's whole subtree.
	if ok, err := h.canReadNode(ctx, userOf(r), nodeID); err != nil || !ok {
		writeError(w, http.StatusNotFound, "node not found")
		return
	}
	workspaces, err := h.store.Queries().ListWorkspacesByNode(ctx, nodeID)
	if err != nil {
		h.serverError(w, "list workspaces", err)
		return
	}
	writeJSON(w, http.StatusOK, workspaces)
}

// handleListFavoriteWorkspaces returns the caller's bookmarked workspaces
// across every node they can still see, newest first. Favorites are per user
// and grant no access: the store query drops rows whose node binding is gone.
func (h *Hub) handleListFavoriteWorkspaces(w http.ResponseWriter, r *http.Request) {
	user := userOf(r)
	workspaces, err := h.store.Queries().ListFavoriteWorkspaces(r.Context(), user.ID, user.Role == "admin")
	if err != nil {
		h.serverError(w, "list favorite workspaces", err)
		return
	}
	writeJSON(w, http.StatusOK, workspaces)
}

// handleAddWorkspaceFavorite bookmarks one visible workspace for the caller.
// Idempotent: favoriting twice still answers 204.
func (h *Hub) handleAddWorkspaceFavorite(w http.ResponseWriter, r *http.Request, id string) {
	if err := h.store.Queries().AddWorkspaceFavorite(r.Context(), userOf(r).ID, id); err != nil {
		h.serverError(w, "add workspace favorite", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRemoveWorkspaceFavorite removes the caller's bookmark. A row that is
// already gone is not an error (unfavorite is idempotent).
func (h *Hub) handleRemoveWorkspaceFavorite(w http.ResponseWriter, r *http.Request, id string) {
	if err := h.store.Queries().RemoveWorkspaceFavorite(r.Context(), userOf(r).ID, id); err != nil {
		h.serverError(w, "remove workspace favorite", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID string `json:"node_id"`
		Name   string `json:"name"`
		Path   string `json:"path"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.NodeID == "" || req.Name == "" || req.Path == "" {
		writeError(w, http.StatusBadRequest, "node_id, name and path are required")
		return
	}

	// Admins may create anywhere; other users only on nodes they are bound
	// to (unauthorized write -> 403).
	ctx := r.Context()
	if ok, err := h.canReadNode(ctx, userOf(r), req.NodeID); err != nil || !ok {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	workspace, err := h.store.Queries().CreateWorkspace(ctx, store.CreateWorkspaceParams{
		NodeID: req.NodeID,
		Name:   req.Name,
		Path:   req.Path,
	})
	if err != nil {
		h.serverError(w, "create workspace", err)
		return
	}
	writeJSON(w, http.StatusCreated, workspace)
}

// handleGetWorkspace returns one workspace by id — the workspace page header
// resolves its name/path through this. Visibility is the node-binding rule
// via requireWorkspaceAccess (invisible -> 404).
func (h *Hub) handleGetWorkspace(w http.ResponseWriter, r *http.Request, id string) {
	workspace, err := h.store.Queries().GetWorkspace(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	writeJSON(w, http.StatusOK, workspace)
}

// workspaceCommandsResponse is GET /api/workspaces/{id}/commands: the last
// command list the requested agent type advertised in the workspace. An empty
// list is a valid answer (no session of that type has run yet).
type workspaceCommandsResponse struct {
	Commands []protocol.SessionCommand `json:"commands"`
}

// handleWorkspaceCommands serves the new-task form's slash-command hints.
// Commands are advertised per session, so a task that has not started has no
// list of its own; the last list seen for the same workspace and agent type is
// the best available prediction. It only drives completion — the prompt text
// is still sent as-is and the agent decides what a command means.
func (h *Hub) handleWorkspaceCommands(w http.ResponseWriter, r *http.Request, id string) {
	agentType := strings.TrimSpace(r.URL.Query().Get("agent_type"))
	if agentType == "" {
		writeError(w, http.StatusBadRequest, "agent_type is required")
		return
	}
	commands, ok, err := h.store.Queries().LatestSessionCommands(r.Context(), id, agentType)
	if err != nil {
		h.log.Warn("read workspace commands", "workspace_id", id, "agent_type", agentType, "err", err)
		writeError(w, http.StatusInternalServerError, "could not read commands")
		return
	}
	if !ok || commands == nil {
		commands = []protocol.SessionCommand{}
	}
	writeJSON(w, http.StatusOK, workspaceCommandsResponse{Commands: commands})
}

// handlePatchWorkspace updates the workspace name and/or its permission
// policy. The binding model grants read and write together, so
// requireWorkspaceAccess is also the write check: an invisible workspace
// answers 404.
func (h *Hub) handlePatchWorkspace(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Name           *string                  `json:"name"`
		AutoAllowScope *protocol.AutoAllowScope `json:"auto_allow_scope"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Name == nil && req.AutoAllowScope == nil {
		writeError(w, http.StatusBadRequest, "name or auto_allow_scope is required")
		return
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeError(w, http.StatusBadRequest, "name is required")
			return
		}
		req.Name = &name
	}
	if req.AutoAllowScope != nil {
		switch *req.AutoAllowScope {
		case protocol.AutoAllowScopeNone, protocol.AutoAllowScopeWorkspace, protocol.AutoAllowScopeAll:
		default:
			writeError(w, http.StatusBadRequest, "invalid auto_allow_scope")
			return
		}
	}

	ctx := r.Context()
	q := h.store.Queries()
	workspace, err := q.GetWorkspace(ctx, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if req.Name != nil {
		workspace, err = q.UpdateWorkspaceName(ctx, id, *req.Name)
		if err != nil {
			h.serverError(w, "update workspace name", err)
			return
		}
	}
	if req.AutoAllowScope != nil {
		workspace, err = q.UpdateWorkspaceAutoAllowScope(ctx, id, *req.AutoAllowScope)
		if err != nil {
			h.serverError(w, "update workspace auto_allow_scope", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, workspace)
}

// handleDeleteWorkspace removes a workspace registration and (by cascade) its
// tasks, sessions, subtasks, events and usage. Files on the node are never
// touched. A workspace with a live session is refused: deleting its rows would
// orphan the adapter process on the node, so the caller resolves it first.
func (h *Hub) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	q := h.store.Queries()
	active, err := q.CountActiveSessionsByWorkspace(ctx, id)
	if err != nil {
		h.serverError(w, "count active workspace sessions", err)
		return
	}
	if active > 0 {
		writeError(w, http.StatusConflict,
			"workspace has active sessions; finish or cancel them first")
		return
	}
	if err := q.DeleteWorkspace(ctx, id); err != nil {
		h.serverError(w, "delete workspace", err)
		return
	}
	h.invalidateTasks(ctx, id)
	w.WriteHeader(http.StatusNoContent)
}

// ---- tasks -----------------------------------------------------------------

func (h *Hub) handleListTasks(w http.ResponseWriter, r *http.Request) {
	workspaceID := r.URL.Query().Get("workspace_id")
	nodeID := r.URL.Query().Get("node_id")
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	switch {
	case workspaceID == "" && nodeID == "":
		writeError(w, http.StatusBadRequest, "workspace_id or node_id is required")
		return
	case workspaceID != "" && nodeID != "":
		writeError(w, http.StatusBadRequest, "provide only one of workspace_id or node_id")
		return
	}

	// Non-admins reach tasks only through the node binding (subtree
	// inheritance): an unbound workspace or node is invisible -> 404. A
	// binding covers every workspace beneath the node.
	ctx := r.Context()
	user := userOf(r)
	if user.Role != "admin" {
		var (
			ok  bool
			err error
		)
		if workspaceID != "" {
			ok, err = h.canReadWorkspace(ctx, user, workspaceID)
		} else {
			ok, err = h.canReadNode(ctx, user, nodeID)
		}
		if err != nil || !ok {
			if workspaceID != "" {
				writeError(w, http.StatusNotFound, "workspace not found")
			} else {
				writeError(w, http.StatusNotFound, "node not found")
			}
			return
		}
	}

	sq := h.store.Queries()
	var (
		tasks []protocol.Task
		err   error
	)
	// ?archived=1 scopes every list/search path to archived rows only; the
	// default view hides them (archived_at IS NULL in SQL).
	archivedOnly := r.URL.Query().Get("archived") == "1"
	switch {
	case workspaceID != "" && q != "":
		if archivedOnly {
			tasks, err = sq.SearchArchivedTasksByWorkspace(ctx, workspaceID, q)
		} else {
			tasks, err = sq.SearchTasksByWorkspace(ctx, workspaceID, q)
		}
	case workspaceID != "":
		if archivedOnly {
			tasks, err = sq.ListArchivedTasksByWorkspace(ctx, workspaceID)
		} else {
			// Board reads are cached per workspace and invalidated on every task
			// mutation (see invalidateTasks). Fuzzy search and the
			// archived-only view stay uncached.
			cacheKey := "tasks:ws:" + workspaceID
			var cached []protocol.Task
			if h.cachedJSON(ctx, cacheKey, &cached) {
				tasks = cached
			} else {
				tasks, err = sq.ListTasksByWorkspace(ctx, workspaceID)
				if err == nil {
					h.cacheSet(ctx, cacheKey, tasks, taskListTTL)
				}
			}
		}
	case q != "":
		if archivedOnly {
			tasks, err = sq.SearchArchivedTasksByNode(ctx, nodeID, q)
		} else {
			tasks, err = sq.SearchTasksByNode(ctx, nodeID, q)
		}
	default:
		if archivedOnly {
			tasks, err = sq.ListArchivedTasksByNode(ctx, nodeID)
		} else {
			tasks, err = sq.ListTasksByNode(ctx, nodeID)
		}
	}
	if err != nil {
		h.serverError(w, "list tasks", err)
		return
	}
	if tasks == nil {
		tasks = []protocol.Task{}
	}
	writeJSON(w, http.StatusOK, tasks)
}

// taskTitleFromPrompt derives a provisional board label from the prompt: the
// first non-empty line, capped at maxTaskTitle runes. It is what the API
// stores when a caller omits the title; the agent may replace it with its own
// session title (see applySessionTitle).
func taskTitleFromPrompt(prompt string) string {
	const maxTaskTitle = 80
	for _, line := range strings.Split(prompt, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		runes := []rune(line)
		if len(runes) > maxTaskTitle {
			return string(runes[:maxTaskTitle]) + "\u2026"
		}
		return line
	}
	return ""
}

func (h *Hub) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorkspaceID string `json:"workspace_id"`
		Title       string `json:"title"`
		Prompt      string `json:"prompt"`
		AgentType   string `json:"agent_type"`
		// AutoStart is a pointer so a missing field defaults to true while
		// an explicit false creates a backlog task (see handleStartTask).
		AutoStart *bool `json:"auto_start"`
		// Worktree asks the node to run this task in an isolated git worktree
		// cut from the workspace repository's current branch.
		Worktree bool `json:"worktree"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.WorkspaceID == "" {
		writeError(w, http.StatusBadRequest, "workspace_id is required")
		return
	}
	if req.AgentType == "" {
		req.AgentType = "fake"
	}

	ctx := r.Context()
	if ok, err := h.canWriteWorkspace(ctx, userOf(r), req.WorkspaceID); err != nil || !ok {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	// An agent task without an instruction can never finish: the ACP adapter
	// opens a session and never sends session/prompt, leaving it running
	// forever with no output. Validate after authorization so an unbound user
	// still gets 403 rather than a payload error.
	if strings.TrimSpace(req.Prompt) == "" {
		writeError(w, http.StatusBadRequest, "prompt is required: the agent needs an instruction")
		return
	}
	// The prompt is the instruction; the title is only the board label, so
	// derive a provisional one when the caller left it out. The agent may
	// replace a provisional title with its own session title later; a
	// user-supplied title is never overwritten.
	titleAuto := strings.TrimSpace(req.Title) == ""
	if titleAuto {
		req.Title = taskTitleFromPrompt(req.Prompt)
	}
	autoStart := true
	if req.AutoStart != nil {
		autoStart = *req.AutoStart
	}
	task, err := h.store.Queries().CreateTask(ctx, store.CreateTaskParams{
		WorkspaceID:     req.WorkspaceID,
		Title:           req.Title,
		Prompt:          req.Prompt,
		Status:          protocol.TaskWaiting,
		AgentType:       req.AgentType,
		SortOrder:       0,
		AutoStart:       autoStart,
		TitleAuto:       titleAuto,
		WorktreeEnabled: req.Worktree,
	})
	if err != nil {
		h.serverError(w, "create task", err)
		return
	}
	h.invalidateTasks(ctx, req.WorkspaceID)
	h.bus.Publish(protocol.Event{Type: protocol.EvTaskCreated, Data: protocol.TaskCreated{Task: task}})

	// Backlog tasks (auto_start=false) stay waiting until someone starts
	// them explicitly via POST /api/tasks/{id}/start.
	if !autoStart {
		writeJSON(w, http.StatusCreated, task)
		return
	}
	dispatched, err := h.dispatchTask(ctx, task)
	if err != nil {
		// The task still exists; report the dispatch failure in the log and
		// return the task as created. Phase 2 keeps dispatch best-effort.
		h.log.Warn("dispatch task failed", "task_id", task.ID, "err", err)
		dispatched = task
	}
	writeJSON(w, http.StatusCreated, dispatched)
}

// handleStartTask serves POST /api/tasks/{id}/start: dispatch a waiting
// backlog task exactly like creation does (create session + forward pointer +
// running flip in one tx, then task.start to the node). A node that is offline
// leaves the task waiting with a warning.
func (h *Hub) handleStartTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	ctx := r.Context()
	task, err := h.taskVisibleTo(ctx, userOf(r), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if task.SessionID != "" {
		writeError(w, http.StatusConflict, "task already started")
		return
	}
	if task.Status != protocol.TaskWaiting {
		writeError(w, http.StatusConflict,
			fmt.Sprintf("only waiting tasks can be started (status %s)", task.Status))
		return
	}
	// Backlog tasks created before the prompt check (or edited elsewhere) must
	// not start an agent with nothing to do.
	if strings.TrimSpace(task.Prompt) == "" {
		writeError(w, http.StatusBadRequest, "prompt is required: the agent needs an instruction")
		return
	}

	dispatched, err := h.dispatchTask(ctx, task)
	if err != nil {
		h.serverError(w, "start task", err)
		return
	}
	if dispatched.Status != protocol.TaskRunning {
		h.log.Warn("node offline; task stays waiting", "task_id", id)
		writeJSON(w, http.StatusAccepted, map[string]any{"task": dispatched, "warning": "node offline; task stays waiting"})
		return
	}
	writeJSON(w, http.StatusOK, dispatched)
}

func (h *Hub) handlePatchTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Status    *protocol.TaskStatus `json:"status"`
		SortOrder *int                 `json:"sort_order"`
		Archived  *bool                `json:"archived"`
		// Title and Prompt edit the task's own content; only tasks that have
		// not been dispatched yet (no session) accept them.
		Title  *string `json:"title"`
		Prompt *string `json:"prompt"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	ctx := r.Context()
	task, err := h.taskVisibleTo(ctx, userOf(r), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}

	// Content is only editable before dispatch: once a session exists the
	// agent already received the prompt, and the title labels that session.
	if req.Title != nil || req.Prompt != nil {
		if task.SessionID != "" {
			writeError(w, http.StatusConflict, "task already started: prompt and title are fixed")
			return
		}
		if req.Prompt != nil && strings.TrimSpace(*req.Prompt) == "" {
			writeError(w, http.StatusBadRequest, "prompt is required: the agent needs an instruction")
			return
		}
	}

	if req.Status != nil {
		if !validTaskStatus(*req.Status) {
			writeError(w, http.StatusBadRequest, "invalid status")
			return
		}
		if !canTransitionTask(task.Status, *req.Status) {
			writeError(w, http.StatusConflict,
				fmt.Sprintf("invalid task transition %s -> %s", task.Status, *req.Status))
			return
		}
		updated, err := h.store.Queries().UpdateTaskStatusManual(ctx, id, *req.Status)
		if err != nil {
			h.serverError(w, "update task status", err)
			return
		}
		if updated.Status != task.Status {
			h.bus.Publish(protocol.Event{
				Type: protocol.EvTaskStatusChanged,
				Data: protocol.TaskStatusChanged{TaskID: id, From: task.Status, To: updated.Status},
			})
		}
		task = updated
	}

	if req.Title != nil || req.Prompt != nil {
		title, prompt, titleAuto := task.Title, task.Prompt, task.TitleAuto
		if req.Prompt != nil {
			prompt = *req.Prompt
		}
		if req.Title != nil {
			if trimmed := strings.TrimSpace(*req.Title); trimmed != "" {
				title, titleAuto = trimmed, false
			} else {
				// An empty title restores the provisional prompt-derived label.
				title, titleAuto = taskTitleFromPrompt(prompt), true
			}
		} else if titleAuto {
			// The provisional label was derived from the old prompt; follow
			// the edited instruction instead of keeping a stale first line.
			title = taskTitleFromPrompt(prompt)
		}
		updated, err := h.store.Queries().UpdateTaskContent(ctx, id, title, prompt, titleAuto)
		if err != nil {
			h.serverError(w, "update task content", err)
			return
		}
		if updated.Title != task.Title {
			h.bus.Publish(protocol.Event{
				Type: protocol.EvTaskTitleChanged,
				Data: protocol.TaskTitleChanged{TaskID: id, Title: updated.Title},
			})
		}
		task = updated
	}

	if req.Archived != nil {
		// Archiving hides a task from the default board view; unarchiving is
		// always allowed. Only shelved (waiting) or finished (done) tasks may
		// be archived — in-flight states must be resolved first. Reopening a
		// done task goes through the session resume path, never through here.
		if *req.Archived && task.Status != protocol.TaskDone && task.Status != protocol.TaskWaiting &&
			task.Status != protocol.TaskFailed {
			writeError(w, http.StatusConflict, "only waiting or finished tasks can be archived")
			return
		}
		var archivedAt *time.Time
		if *req.Archived {
			now := time.Now().UTC()
			archivedAt = &now
		}
		updated, err := h.store.Queries().UpdateTaskArchivedAt(ctx, id, archivedAt)
		if err != nil {
			h.serverError(w, "update task archived_at", err)
			return
		}
		task = updated
		if *req.Archived {
			// Free the checkout of an archived worktree task; the branch stays
			// so its commits remain reachable.
			h.cleanupTaskWorktree(ctx, task)
		}
	}

	if req.SortOrder != nil {
		if err := h.store.Queries().UpdateTaskSortOrder(ctx, id, *req.SortOrder); err != nil {
			h.serverError(w, "update task sort order", err)
			return
		}
		task.SortOrder = *req.SortOrder
	}

	h.invalidateTasks(ctx, task.WorkspaceID)
	writeJSON(w, http.StatusOK, task)
}

func validTaskStatus(s protocol.TaskStatus) bool {
	switch s {
	case protocol.TaskWaiting, protocol.TaskRunning, protocol.TaskDone, protocol.TaskAwaitingUser, protocol.TaskFailed:
		return true
	default:
		return false
	}
}

// canTransitionTask is the manual (PATCH) transition table. Manual moves are a
// narrow window: running may pause back to waiting or be marked done, and a
// task parked for review may be completed. `waiting` is reserved for dispatch
// (POST .../start owns waiting -> running), `awaiting_user` is entered only by
// the agent's session derivation (a finished turn parks every task there), and
// `done` is terminal. Same-status writes are idempotent. Internal
// session->task derivation (moveTaskTo) bypasses this table.
//
// Review completion is the only manual exit from awaiting_user: the session
// behind a review-parked task has already ended, so "moving it back to
// running" would leave the card pending on work nothing is executing.
func canTransitionTask(from, to protocol.TaskStatus) bool {
	if from == to {
		return true
	}
	switch from {
	case protocol.TaskRunning:
		return to == protocol.TaskWaiting || to == protocol.TaskDone
	case protocol.TaskAwaitingUser:
		return to == protocol.TaskDone
	case protocol.TaskFailed:
		// Failed work is terminal, but the operator may resolve it by hand
		// (the board's move-to-done).
		return to == protocol.TaskDone
	default:
		return false
	}
}

// ---- subtasks --------------------------------------------------------------

// handleListSubtasksByTask returns a task's mirrored todo items. Subtasks are
// written by the node's todo.update mirror; this is the read side the MCP
// server (fleetdeck_subtask_list) consumes.
func (h *Hub) handleListSubtasksByTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var uuid pgtype.UUID
	if err := uuid.Scan(id); err != nil {
		writeError(w, http.StatusBadRequest, "invalid task id")
		return
	}

	if _, err := h.taskVisibleTo(r.Context(), userOf(r), id); err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	subtasks, err := h.store.Queries().ListSubtasksByTask(r.Context(), id)
	if err != nil {
		// A task with no subtasks yields an empty slice, not ErrNoRows, but
		// handle it defensively so the contract stays {"subtasks":[]}.
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusOK, map[string]any{"subtasks": []protocol.Subtask{}})
			return
		}
		h.serverError(w, "list subtasks", err)
		return
	}
	if subtasks == nil {
		subtasks = []protocol.Subtask{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"subtasks": subtasks})
}

// ---- session history / gap-fill -------------------------------------------

// eventDTO is store.Event shaped for the wire: Payload is emitted as raw JSON
// (the stored JSONB payload) instead of Go's default base64 for []byte.
type eventDTO struct {
	ID        string          `json:"id"`
	SessionID string          `json:"session_id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Seq       int64           `json:"seq"`
	Ts        time.Time       `json:"ts"`
}

func (h *Hub) handleListEvents(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	afterSeq := int64(intQuery(r, "after_seq", 0))
	limit := intQuery(r, "limit", 200)

	if _, err := h.sessionVisibleTo(r.Context(), userOf(r), sessionID); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	events, err := h.store.Queries().ListEventsBySession(r.Context(), sessionID, afterSeq, limit)
	if err != nil {
		h.serverError(w, "list events", err)
		return
	}
	out := make([]eventDTO, 0, len(events))
	for _, e := range events {
		payload := e.Payload
		if len(payload) == 0 {
			payload = []byte("{}")
		}
		out = append(out, eventDTO{
			ID:        e.ID,
			SessionID: e.SessionID,
			Type:      e.Type,
			Payload:   json.RawMessage(payload),
			Seq:       e.Seq,
			Ts:        e.Ts,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- session send ----------------------------------------------------------

// sendMessageRequest is the JSON body of POST /api/sessions/{id}/send.
type sendMessageRequest struct {
	Message string `json:"message"`
	// Queue asks a running session to run Message after the current turn
	// finishes instead of steering (interrupting) it.
	Queue bool `json:"queue"`
}

// handleSendMessage chats with a live or finished session:
//   - awaiting_user takes the reply path (session.send_message to the node);
//   - running is steered by default: the node interrupts the current turn and
//     prompts with the new text; with `queue:true` the node holds the prompt
//     until that turn ends and then runs it (see steerRunningSession and
//     queueRunningSession);
//   - done/failed is revived (session.resume: the node reattaches to the
//     agent-side session and prompts with the message).
//
// The first and third paths record the message, flip the session to running,
// move the parent task in lock-step, and broadcast; a node that is offline
// yields 202, never an error. The steer and queue paths leave the row to the
// node (it emits it at the turn boundary) and return 503 when the node is
// offline. Only a session that has not started (waiting) is rejected with 409.
func (h *Hub) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	var req sendMessageRequest
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	msgText := strings.TrimSpace(req.Message)
	if msgText == "" {
		writeError(w, http.StatusBadRequest, "message is required")
		return
	}

	ctx := r.Context()
	session, err := h.sessionVisibleTo(ctx, userOf(r), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	switch session.Status {
	case protocol.SessionAwaitingUser:
		h.resumeAwaitingSession(w, r, ctx, session, msgText)
	case protocol.SessionDone, protocol.SessionFailed:
		h.resumeFinishedSession(w, r, ctx, session, msgText)
	case protocol.SessionRunning:
		if req.Queue {
			h.queueRunningSession(w, session, msgText)
			return
		}
		h.steerRunningSession(w, session, msgText)
	default:
		// Surface a rejected reply: a stale card in the browser is otherwise
		// indistinguishable from a lost click.
		h.log.Warn("send rejected: session is not live",
			"session_id", id, "status", session.Status)
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":  "session is not live",
			"status": string(session.Status),
		})
	}
}

// steerRunningSession redirects a session that is already working: the node
// interrupts the current turn and prompts again with the user's text. The hub
// deliberately neither buffers nor broadcasts the message — the node echoes it
// (with the interrupted turn's text ahead of it) once the interruption settled,
// and only the node knows that boundary. An offline node cannot be steered
// because the command is not queued, so it is a 503 rather than the awaiting
// path's 202.
func (h *Hub) steerRunningSession(w http.ResponseWriter, session protocol.Session, msgText string) {
	msg := normalizeMessage(session.ID, protocol.Message{
		SessionID: session.ID,
		Role:      protocol.RoleUser,
		Content:   msgText,
	}, time.Now().UTC())
	env := protocol.NewEnvelope(protocol.MsgSendMessage, protocol.SendMessageCommand{
		SessionID:   session.ID,
		Message:     msgText,
		UserMessage: &msg,
		Steer:       true,
	})
	if !h.sendToNode(session.NodeID, env) {
		h.log.Warn("could not deliver steering message to node",
			"session_id", session.ID, "node_id", session.NodeID)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "node offline; cannot steer the running session",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

// queueRunningSession asks the owning adapter to run the message after the
// in-flight turn, without interrupting it. Like the steer path the hub does not
// buffer or broadcast the row: the adapter emits it at the turn boundary, which
// only it knows. An offline node cannot accept the prompt (it is not persisted
// hub-side), so it is a 503.
func (h *Hub) queueRunningSession(w http.ResponseWriter, session protocol.Session, msgText string) {
	msg := normalizeMessage(session.ID, protocol.Message{
		SessionID: session.ID,
		Role:      protocol.RoleUser,
		Content:   msgText,
	}, time.Now().UTC())
	env := protocol.NewEnvelope(protocol.MsgSendMessage, protocol.SendMessageCommand{
		SessionID:   session.ID,
		Message:     msgText,
		UserMessage: &msg,
		Queue:       true,
	})
	if !h.sendToNode(session.NodeID, env) {
		h.log.Warn("could not deliver queued message to node",
			"session_id", session.ID, "node_id", session.NodeID)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "node offline; cannot queue the message",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queued": true, "message": msg})
}

// handleCancelSession stops a live session (running or paused on a question).
// The node cancels the agent turn; its terminal report — a failure carrying
// "session stopped by user" — is what moves the session and task to failed. The
// hub does not guess the outcome: a node that cannot take the command yields
// 503 instead of leaving the UI showing a stop that never happened.
func (h *Hub) handleCancelSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := r.Context()
	session, err := h.sessionVisibleTo(ctx, userOf(r), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	if session.Status != protocol.SessionRunning && session.Status != protocol.SessionAwaitingUser {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":  "session is not running",
			"status": string(session.Status),
		})
		return
	}
	env := protocol.NewEnvelope(protocol.MsgCancel, protocol.CancelCommand{SessionID: id})
	if !h.sendToNode(session.NodeID, env) {
		h.log.Warn("could not deliver session.cancel to node",
			"session_id", id, "node_id", session.NodeID)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "node offline; cannot stop the session",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// resumeAwaitingSession is the original /send path: buffer the user reply as a
// session message, flip the session back to running, resume the parent task in
// lock-step, broadcast all changes, and forward the reply to the owning node.
// The reply is content and is deliberately not persisted to Postgres (it is
// broadcast live and held in the ephemeral text buffer). It is best-effort
// with respect to the node: if the node is offline the caller gets 202 instead
// of an error.
func (h *Hub) resumeAwaitingSession(w http.ResponseWriter, r *http.Request, ctx context.Context, session protocol.Session, msgText string) {
	id := session.ID
	if err := h.store.Queries().UpdateSessionStatus(ctx, id, protocol.SessionRunning, nil); err != nil {
		h.serverError(w, "send message", err)
		return
	}
	if err := h.store.Queries().UpdateSessionError(ctx, id, ""); err != nil {
		h.log.Warn("clear session failure reason", "session_id", id, "err", err)
	}
	inserted := h.recordUserMessage(ctx, id, msgText)

	// Locked decision: resume the parent task in lock-step with the session so
	// the board clears the review/paused column immediately.
	h.reopenTaskOnResume(ctx, id)

	// Broadcast only after the status update commits.
	h.bus.Publish(protocol.Event{
		Type: protocol.EvSessionMessage,
		Data: protocol.SessionMessage{SessionID: id, Message: inserted},
	})
	h.bus.Publish(protocol.Event{
		Type: protocol.EvSessionStateChanged,
		Data: protocol.SessionStateChanged{SessionID: id, Status: protocol.SessionRunning},
	})

	// Forward the reply to the node that owns the session. An offline node is
	// not a failure: the caller is told the reply will not run until the node
	// reconnects.
	env := protocol.NewEnvelope(protocol.MsgSendMessage, protocol.SendMessageCommand{
		SessionID:   id,
		Message:     msgText,
		UserMessage: &inserted,
	})
	if !h.sendToNode(session.NodeID, env) {
		h.log.Warn("could not deliver session.send_message to node",
			"session_id", id, "node_id", session.NodeID)
		writeJSON(w, http.StatusAccepted, map[string]string{
			"status":  "queued",
			"warning": "node offline; will not run until reconnect",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": inserted})
}

// resumeFinishedSession revives a finished (done/failed) session with the
// user's follow-up: the reply is buffered as a session message, the session
// flips back to running, the parent task reopens (done -> running via
// moveTaskTo, bypassing the manual PATCH table on purpose), and the owning node
// gets a session.resume command carrying the agent-side external session id so
// it can reattach with session/load. Like the awaiting path, the reply is not
// persisted to Postgres and an offline node yields 202 with a warning, not an
// error.
func (h *Hub) resumeFinishedSession(w http.ResponseWriter, r *http.Request, ctx context.Context, session protocol.Session, msgText string) {
	id := session.ID
	// A resume clears the terminal ended_at: the session is live again.
	if err := h.store.Queries().UpdateSessionStatus(ctx, id, protocol.SessionRunning, nil); err != nil {
		h.serverError(w, "resume session", err)
		return
	}
	if err := h.store.Queries().UpdateSessionError(ctx, id, ""); err != nil {
		h.log.Warn("clear session failure reason", "session_id", id, "err", err)
	}
	inserted := h.recordUserMessage(ctx, id, msgText)

	h.reopenTaskOnResume(ctx, id)

	h.bus.Publish(protocol.Event{
		Type: protocol.EvSessionMessage,
		Data: protocol.SessionMessage{SessionID: id, Message: inserted},
	})
	h.bus.Publish(protocol.Event{
		Type: protocol.EvSessionStateChanged,
		Data: protocol.SessionStateChanged{SessionID: id, Status: protocol.SessionRunning},
	})

	workspacePath := ""
	var autoAllowScope protocol.AutoAllowScope
	autoTitle := false
	taskID := session.TaskID
	if task, err := h.store.Queries().GetTask(ctx, session.TaskID); err == nil {
		taskID = task.ID
		autoTitle = task.TitleAuto
		if ws, err := h.store.Queries().GetWorkspace(ctx, task.WorkspaceID); err == nil {
			workspacePath = ws.Path
			autoAllowScope = ws.AutoAllowScope
		}
		// A worktree task continues in its checkout, not the shared tree; a
		// finalized one has no checkout left, so it runs in the workspace again.
		if wt := task.Worktree; wt != nil && wt.Path != "" && wt.MergedAt == nil && wt.DiscardedAt == nil {
			workspacePath = wt.Path
		}
	}
	env := protocol.NewEnvelope(protocol.MsgSessionResume, protocol.SessionResumeCommand{
		SessionID:         id,
		TaskID:            taskID,
		AgentType:         session.AgentType,
		WorkspacePath:     workspacePath,
		AutoAllowScope:    autoAllowScope,
		AutoTitle:         autoTitle,
		ExternalSessionID: session.ExternalSessionID,
		Message:           msgText,
		UserMessage:       &inserted,
	})
	if !h.sendToNode(session.NodeID, env) {
		h.log.Warn("could not deliver session.resume to node",
			"session_id", id, "node_id", session.NodeID)
		writeJSON(w, http.StatusAccepted, map[string]string{
			"status":  "queued",
			"warning": "node offline; will not run until reconnect",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": inserted})
}

// ---- session snapshot ------------------------------------------------------

// sessionSnapshot is the body of GET /api/sessions/{id}: the session plus its
// owning task. Task is a pointer so an unresolvable parent renders as JSON null,
// matching the web's SessionSnapshot type ({ session, task: Task | null }).
// PendingInput is the prompt of the session's unanswered user-input ask (empty
// when none), PartialOutput the streaming assistant text of the in-progress
// turn, and PartialThought its reasoning trace (bounded): all live in the
// ephemeral text buffer, not the database, and the latter two let a page
// reopened mid-turn keep what the agent already produced.
type sessionSnapshot struct {
	Session        protocol.Session `json:"session"`
	Task           *protocol.Task   `json:"task"`
	PendingInput   string           `json:"pending_input"`
	PartialOutput  string           `json:"partial_output"`
	PartialThought string           `json:"partial_thought"`
	// Commands is the agent-advertised slash-command list (empty when the
	// agent advertises none). The composer offers them for discovery; the
	// command is sent as ordinary prompt text.
	Commands []protocol.SessionCommand `json:"commands"`
}

// snapshotNeedsNodeText reports whether the hub buffer has no live text for a
// running session. Only then is a node round trip worth it: normally every
// delta and ask also reached the hub buffer, so the cold path is limited to a
// hub restart (or a session that has not produced live text yet).
func snapshotNeedsNodeText(session protocol.Session, buffered sessionText) bool {
	if session.Status == protocol.SessionDone || session.Status == protocol.SessionFailed {
		return false
	}
	return buffered.PartialOutput == nil && buffered.PendingInput == ""
}

// handleGetSession returns a session and the task it belongs to in one round
// trip, backing the web's getSession(id) call.
func (h *Hub) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	ctx := r.Context()
	// Read the buffered text state before the session row. applyEvent commits
	// the awaiting_user status before publishing the prompt, so a snapshot can
	// never pair a pending ask with a status that has not caught up yet.
	buffered := h.textBuffer(ctx, id)
	pendingInput := buffered.PendingInput
	session, err := h.sessionVisibleTo(ctx, userOf(r), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}

	partial := string(buffered.PartialOutput)
	partialThought := buffered.PartialThought
	// A hub restart loses its text buffer while the node keeps the live
	// transcript. When the buffer has nothing, read the in-progress turn's
	// text/thought and (only for an already-awaiting session, so a stale status
	// never pairs with a prompt) the pending ask from the node.
	if snapshotNeedsNodeText(session, buffered) {
		if live, ok := h.nodeTranscript(r.Context(), session); ok {
			partial = live.PartialOutput
			partialThought = live.PartialThought
			if session.Status == protocol.SessionAwaitingUser {
				pendingInput = live.PendingInput
			}
		}
	}

	commands := buffered.Commands
	if commands == nil {
		commands = []protocol.SessionCommand{}
	}
	snapshot := sessionSnapshot{
		Session:        session,
		PendingInput:   pendingInput,
		PartialOutput:  partial,
		PartialThought: partialThought,
		Commands:       commands,
	}
	// The parent task should always exist (session.task_id is a FK), but resolve
	// defensively: an unresolvable task yields JSON null rather than an error.
	if task, err := h.store.Queries().GetTask(ctx, session.TaskID); err == nil {
		snapshot.Task = &task
	}

	writeJSON(w, http.StatusOK, snapshot)
}

func intQuery(r *http.Request, key string, fallback int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

// ---- token usage stats -----------------------------------------------------

// handleStatsTokens serves GET /api/stats/tokens: aggregated model token usage
// over the visible subtree with optional filters session_id, workspace_id,
// node_id, from, to (RFC3339). Every explicit id filter must resolve to rows
// the caller may see — invisible or missing ids both render 404 (no existence
// leak). Unfiltered reads aggregate everything for admins and only rows whose
// task belongs to a workspace on a bound node for everyone else.
func (h *Hub) handleStatsTokens(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := userOf(r)

	filter := store.TokenUsageFilter{
		SessionID:   r.URL.Query().Get("session_id"),
		WorkspaceID: r.URL.Query().Get("workspace_id"),
		NodeID:      r.URL.Query().Get("node_id"),
	}
	if filter.SessionID != "" {
		if _, err := h.sessionVisibleTo(ctx, user, filter.SessionID); err != nil {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
	}
	if filter.WorkspaceID != "" {
		if ok, err := h.canReadWorkspace(ctx, user, filter.WorkspaceID); err != nil || !ok {
			writeError(w, http.StatusNotFound, "workspace not found")
			return
		}
	}
	if filter.NodeID != "" {
		if ok, err := h.canReadNode(ctx, user, filter.NodeID); err != nil || !ok {
			writeError(w, http.StatusNotFound, "node not found")
			return
		}
	}
	fromRaw := r.URL.Query().Get("from")
	if fromRaw != "" {
		t, err := time.Parse(time.RFC3339, fromRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "from must be an RFC3339 timestamp")
			return
		}
		filter.From = &t
	}
	toRaw := r.URL.Query().Get("to")
	if toRaw != "" {
		t, err := time.Parse(time.RFC3339, toRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "to must be an RFC3339 timestamp")
			return
		}
		filter.To = &t
	}
	if user.Role != "admin" {
		filter.MemberUserID = user.ID
	}

	byModel, err := h.store.Queries().AggregateTokenUsage(ctx, filter)
	if err != nil {
		h.serverError(w, "aggregate token usage", err)
		return
	}
	stats := protocol.TokenUsageStats{ByModel: byModel}
	if stats.ByModel == nil {
		stats.ByModel = []protocol.TokenUsageByModel{}
	}
	for _, row := range stats.ByModel {
		stats.Total.PromptTokens += row.PromptTokens
		stats.Total.CompletionTokens += row.CompletionTokens
		stats.Total.TotalTokens += row.TotalTokens
		stats.Total.ThoughtTokens += row.ThoughtTokens
		stats.Total.CachedReadTokens += row.CachedReadTokens
		stats.Total.CachedWriteTokens += row.CachedWriteTokens
		stats.Total.CachePromptTokens += row.CachePromptTokens
		stats.Total.CacheReports += row.CacheReports
	}
	writeJSON(w, http.StatusOK, stats)
}

// ---- task stats ------------------------------------------------------------

// handleStatsTasks serves GET /api/stats/tasks: task counts over the visible
// subtree with optional filters workspace_id, node_id, from, to (RFC3339).
// Visibility and error semantics mirror handleStatsTokens: an explicit id
// filter that is invisible or missing renders 404 (no existence leak), an
// unfiltered read covers everything for admins and only bound subtrees for
// everyone else.
func (h *Hub) handleStatsTasks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := userOf(r)

	filter := store.TaskStatsFilter{
		WorkspaceID: r.URL.Query().Get("workspace_id"),
		NodeID:      r.URL.Query().Get("node_id"),
	}
	if filter.WorkspaceID != "" {
		if ok, err := h.canReadWorkspace(ctx, user, filter.WorkspaceID); err != nil || !ok {
			writeError(w, http.StatusNotFound, "workspace not found")
			return
		}
	}
	if filter.NodeID != "" {
		if ok, err := h.canReadNode(ctx, user, filter.NodeID); err != nil || !ok {
			writeError(w, http.StatusNotFound, "node not found")
			return
		}
	}
	fromRaw := r.URL.Query().Get("from")
	if fromRaw != "" {
		t, err := time.Parse(time.RFC3339, fromRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "from must be an RFC3339 timestamp")
			return
		}
		filter.From = &t
	}
	toRaw := r.URL.Query().Get("to")
	if toRaw != "" {
		t, err := time.Parse(time.RFC3339, toRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "to must be an RFC3339 timestamp")
			return
		}
		filter.To = &t
	}
	if user.Role != "admin" {
		filter.MemberUserID = user.ID
	}

	stats, err := h.store.Queries().AggregateTaskStats(ctx, filter)
	if err != nil {
		h.serverError(w, "aggregate task stats", err)
		return
	}
	if stats.ByStatus == nil {
		stats.ByStatus = []protocol.TaskStatsStatusCount{}
	}
	writeJSON(w, http.StatusOK, stats)
}
