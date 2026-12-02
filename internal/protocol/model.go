// Package protocol is the single source of truth for the wire contract
// shared by the hub, nodes, and the web UI. Go structs here are exported to
// JSON Schema via `fleetctl schema export`, and the web generates TypeScript
// types from that schema. Do not define message shapes anywhere else.
package protocol

import "time"

// ---- Status enums ---------------------------------------------------------

// TaskStatus is the fixed 4-state lifecycle of a kanban task.
type TaskStatus string

const (
	TaskWaiting      TaskStatus = "waiting"
	TaskRunning      TaskStatus = "running"
	TaskDone         TaskStatus = "done"
	TaskAwaitingUser TaskStatus = "awaiting_user"
	// TaskFailed is terminal like done, but the session stopped on an error
	// (agent crash, node offline cascade) and needs the operator's attention.
	TaskFailed TaskStatus = "failed"
)

// SessionStatus mirrors the state of the underlying agent session.
type SessionStatus string

const (
	SessionWaiting      SessionStatus = "waiting"
	SessionRunning      SessionStatus = "running"
	SessionDone         SessionStatus = "done"
	SessionFailed       SessionStatus = "failed"
	SessionAwaitingUser SessionStatus = "awaiting_user"
)

// NodeStatus is the connectivity state of a node daemon.
type NodeStatus string

const (
	NodeOnline  NodeStatus = "online"
	NodeOffline NodeStatus = "offline"
)

// SubtaskStatus mirrors an agent todo item's completion state.
type SubtaskStatus string

const (
	SubtaskPending    SubtaskStatus = "pending"
	SubtaskInProgress SubtaskStatus = "in_progress"
	SubtaskDone       SubtaskStatus = "done"
)

// AutoAllowScope is the workspace-level range in which ACP permission
// requests (session/request_permission) naming file locations are approved
// without asking the operator. "none" keeps the always-ask behavior.
type AutoAllowScope string

const (
	// AutoAllowScopeNone asks the operator for every permission request.
	AutoAllowScopeNone AutoAllowScope = "none"
	// AutoAllowScopeWorkspace auto-approves a request whose reported locations
	// all resolve inside the workspace's path. Requests that report no
	// locations (opaque shell commands) count as inside: the agent runs with
	// the workspace as its working directory.
	AutoAllowScopeWorkspace AutoAllowScope = "workspace"
	// AutoAllowScopeAll auto-approves every request, including one whose
	// reported locations lie outside the workspace.
	AutoAllowScopeAll AutoAllowScope = "all"
)

// MessageRole is the author of a session message.
type MessageRole string

const (
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleSystem    MessageRole = "system"
	// RoleThinking is the agent's reasoning, replayed from its own session
	// store for finished sessions (live turns stream it as session.thought).
	RoleThinking MessageRole = "thinking"
	// RoleTool is one tool call the agent made during a turn. Tool rows are
	// first-class transcript entries (they are not assistant text) and are
	// updated in place by ToolCall updates, keyed by their stable id.
	RoleTool MessageRole = "tool"
)

// ToolCall is the structured metadata of a tool invocation. Status is the
// agent's reported lifecycle state (ACP: pending, in_progress, completed,
// failed); Title is the human-readable action ("Read file", "Run tests").
type ToolCall struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Status string `json:"status,omitempty"`
}

// ---- Entities (DB-backed) ------------------------------------------------

// Node is a machine running a FleetDeck node daemon.
type Node struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	Host   string     `json:"host,omitempty"`
	Status NodeStatus `json:"status" jsonschema:"enum=online,enum=offline"`
	// AgentTypes are the adapter keys this node registered as runnable. The UI
	// offers exactly these when creating a task.
	AgentTypes []string `json:"agent_types,omitempty"`
	// DefaultAdapter is the node's configured default agent (its config's
	// default_adapter). The task form preselects it; empty when the node has
	// none configured or predates the field.
	DefaultAdapter string `json:"default_adapter,omitempty"`
	// Version is the daemon's release version as reported at its last
	// registration ("v1.2.3", or "dev" for source builds). Empty for daemons
	// that predate the field.
	Version    string    `json:"version,omitempty"`
	LastSeenAt time.Time `json:"last_seen_at,omitempty"`
}

// Workspace is a working directory on a node, rendered as a kanban board (1:1).
type Workspace struct {
	ID     string `json:"id"`
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	// AutoAllowScope is the workspace's permission auto-allow range: ACP
	// permission requests whose reported file locations all fall inside it are
	// answered without pausing the operator. It applies to sessions started
	// (or resumed) after the change.
	AutoAllowScope AutoAllowScope `json:"auto_allow_scope" jsonschema:"enum=none,enum=workspace,enum=all"`
	CreatedAt      time.Time      `json:"created_at"`
}

// Worktree is a task's opt-in isolated git checkout. The hub only bookkeeps
// it: the owning node resolves the repository root, creates the checkout at
// dispatch, and reports the resulting path/branch/base back. MergedAt and
// DiscardedAt record the operator's review outcome; both nil with a non-empty
// Path means the checkout is still active.
type Worktree struct {
	Path   string `json:"path,omitempty"`
	Branch string `json:"branch,omitempty"`
	Base   string `json:"base,omitempty"`
	// MergedAt marks a worktree whose branch was merged into Base.
	MergedAt *time.Time `json:"merged_at,omitempty"`
	// DiscardedAt marks a worktree removed without merging.
	DiscardedAt *time.Time `json:"discarded_at,omitempty"`
}

// Task is a single agent session on a board.
type Task struct {
	ID          string     `json:"id"`
	WorkspaceID string     `json:"workspace_id"`
	Title       string     `json:"title"`
	Prompt      string     `json:"prompt,omitempty"`
	Status      TaskStatus `json:"status" jsonschema:"enum=waiting,enum=running,enum=done,enum=awaiting_user,enum=failed"`
	AgentType   string     `json:"agent_type"`
	SessionID   string     `json:"session_id,omitempty"`
	SortOrder   int        `json:"sort_order"`
	// AutoStart is false for backlog tasks: created but never dispatched
	// until someone starts them explicitly.
	AutoStart bool `json:"auto_start"`
	// ArchivedAt marks a finished task hidden from the default board view.
	ArchivedAt *time.Time `json:"archived_at,omitempty"`
	// CancelledAt records the first manual termination, retained across resumes.
	CancelledAt *time.Time `json:"cancelled_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	// Worktree is set for a task that asked for an isolated git checkout. The
	// path/branch appear once the owning node has created it.
	Worktree *Worktree `json:"worktree,omitempty"`
	// TitleAuto marks a prompt-derived title the agent may replace with its
	// own session title. Server-side only: the hub needs it when dispatching
	// to decide whether to ask the agent for a name, but it is not part of the
	// wire/API contract.
	TitleAuto bool `json:"-"`
}

// Subtask is a task's sub-step, mirrored from the agent session's todo list.
type Subtask struct {
	ID         string        `json:"id"`
	TaskID     string        `json:"task_id"`
	Title      string        `json:"title"`
	Status     SubtaskStatus `json:"status" jsonschema:"enum=pending,enum=in_progress,enum=done"`
	ExternalID string        `json:"external_id,omitempty"`
	SortOrder  int           `json:"sort_order"`
}

// Session is the agent session backing a task.
type Session struct {
	ID                string        `json:"id"`
	TaskID            string        `json:"task_id"`
	NodeID            string        `json:"node_id"`
	AgentType         string        `json:"agent_type"`
	ExternalSessionID string        `json:"external_session_id,omitempty"`
	Status            SessionStatus `json:"status" jsonschema:"enum=waiting,enum=running,enum=done,enum=failed,enum=awaiting_user"`
	// Error is the reason the session last failed, retained so a reload can
	// show it; cleared when the session runs again.
	Error     string     `json:"error,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

// Message is one line in a session's chat history.
type Message struct {
	ID        string      `json:"id"`
	SessionID string      `json:"session_id"`
	Role      MessageRole `json:"role" jsonschema:"enum=user,enum=assistant,enum=system,enum=thinking,enum=tool"`
	Content   string      `json:"content"`
	// Tool is set when Role is tool: the live transcript keeps tool calls as
	// ordered rows so they sit between the assistant's text chunks instead of
	// being buried in a side channel.
	Tool      *ToolCall `json:"tool,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// ---- Token usage stats (GET /api/stats/tokens) -----------------------------

// TokenUsageTotals aggregates token counts across every matching usage row.
// CachedReadTokens/CachedWriteTokens/CachePromptTokens sum only rows that
// reported cache data (CacheReports counts those rows), so a consumer can tell
// "no cache telemetry" (0 reports) from a reported zero. The cache hit rate is
// CachedReadTokens / (CachePromptTokens + CachedReadTokens + CachedWriteTokens):
// ACP reports PromptTokens as the non-cached input portion, and only
// cache-reporting rows belong in the denominator. The full input the model
// processed is PromptTokens + CachedReadTokens + CachedWriteTokens;
// ThoughtTokens is the reported reasoning subtotal (also included in
// TotalTokens).
type TokenUsageTotals struct {
	PromptTokens      int64 `json:"prompt_tokens"`
	CompletionTokens  int64 `json:"completion_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
	ThoughtTokens     int64 `json:"thought_tokens"`
	CachedReadTokens  int64 `json:"cached_read_tokens"`
	CachedWriteTokens int64 `json:"cached_write_tokens"`
	CachePromptTokens int64 `json:"cache_prompt_tokens"`
	CacheReports      int64 `json:"cache_reports"`
}

// TokenUsageByModel aggregates token counts for one model. Turns counts the
// underlying usage rows (one row per reported turn, including internal title
// turns); CacheReports counts how many of those rows carried cache telemetry
// and CachePromptTokens holds their non-cached input subtotal (the cache ratio
// denominator). PromptTokens + CachedReadTokens + CachedWriteTokens is the full
// input, and ThoughtTokens is the reasoning subtotal included in TotalTokens.
type TokenUsageByModel struct {
	Model             string `json:"model"`
	PromptTokens      int64  `json:"prompt_tokens"`
	CompletionTokens  int64  `json:"completion_tokens"`
	TotalTokens       int64  `json:"total_tokens"`
	ThoughtTokens     int64  `json:"thought_tokens"`
	CachedReadTokens  int64  `json:"cached_read_tokens"`
	CachedWriteTokens int64  `json:"cached_write_tokens"`
	CachePromptTokens int64  `json:"cache_prompt_tokens"`
	CacheReports      int64  `json:"cache_reports"`
	Turns             int64  `json:"turns"`
}

// TokenUsageStats is the GET /api/stats/tokens response: the aggregate over
// all usage rows matching the query filters, plus a per-model breakdown
// sorted by total_tokens descending.
type TokenUsageStats struct {
	Total   TokenUsageTotals    `json:"total"`
	ByModel []TokenUsageByModel `json:"by_model"`
}

// ---- Task stats (GET /api/stats/tasks) -------------------------------------

// TaskStatsStatusCount buckets the tasks created in the reporting window by
// their current status.
type TaskStatsStatusCount struct {
	Status TaskStatus `json:"status" jsonschema:"enum=waiting,enum=running,enum=done,enum=awaiting_user"`
	Count  int64      `json:"count"`
}

// TaskStats is the GET /api/stats/tasks response over the query filters:
// Created counts tasks opened in the window, ByStatus splits those tasks by
// their current status, and Completed counts tasks that reached `done` with a
// last update inside the window (a later reopen moves them out again).
type TaskStats struct {
	Created   int64                  `json:"created"`
	Completed int64                  `json:"completed"`
	ByStatus  []TaskStatsStatusCount `json:"by_status"`
}
