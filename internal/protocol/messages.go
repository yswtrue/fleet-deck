package protocol

import "time"

// ---- Event envelope -------------------------------------------------------

// Event is the WebSocket push envelope sent from the hub to the web UI.
// Type is a string discriminator (e.g. "task.status_changed"); Data carries the
// concrete payload. Concrete payload types are defined below.
//
// Seq (this envelope) and the per-session sequence persisted on the event table
// are distinct; see the Seq field comment.
type Event struct {
	Type string    `json:"type"`
	Data any       `json:"data"`
	Ts   time.Time `json:"ts"`

	// Seq is the hub-wide broadcast ordinal (monotonically increasing across all
	// events). The web uses it to detect gaps in the live WS stream. For
	// session-scoped gap-fill, query /api/sessions/{id}/events which returns
	// store.Event.Seq — a per-session sequence, distinct from this envelope seq.
	Seq int64 `json:"seq,omitempty"`
}

// Event type string constants (hub -> web).
const (
	EvNodeStatusChanged = "node.status_changed"
	EvTaskCreated       = "task.created"
	EvTaskStatusChanged = "task.status_changed"
	// EvTaskTitleChanged reports an agent-generated title replacing the
	// provisional prompt-derived one (see task.title_auto).
	EvTaskTitleChanged        = "task.title_changed"
	EvSubtaskUpdated          = "subtask.updated"
	EvSessionDelta            = "session.delta"
	EvSessionThought          = "session.thought"
	EvSessionMessage          = "session.message"
	EvSessionStateChanged     = "session.state_changed"
	EvSessionUserInputRequest = "session.user_input_requested"
	EvSessionUsage            = "session.usage"
	// EvSessionCommands reports the slash commands the agent advertises for a
	// session (ACP available_commands_update). Commands are invoked by sending
	// their text as a normal prompt; the list only drives discovery in the
	// composer.
	EvSessionCommands = "session.commands"
	// EvTaskWorktreeChanged reports a task's isolated checkout being created
	// (Path/Branch/Base filled) or finalized (MergedAt/DiscardedAt set).
	EvTaskWorktreeChanged = "task.worktree_changed"
)

// TaskWorktreeChanged carries the task's full worktree state after a change.
type TaskWorktreeChanged struct {
	TaskID   string    `json:"task_id"`
	Worktree *Worktree `json:"worktree"`
}

// ---- Hub -> Web event payloads -------------------------------------------

// NodeStatusChanged reports a node going online/offline.
type NodeStatusChanged struct {
	NodeID string     `json:"node_id"`
	Status NodeStatus `json:"status" jsonschema:"enum=online,enum=offline"`
}

// TaskCreated reports a newly created task.
type TaskCreated struct {
	Task Task `json:"task"`
}

// TaskStatusChanged reports a task's state transition.
type TaskStatusChanged struct {
	TaskID string     `json:"task_id"`
	From   TaskStatus `json:"from" jsonschema:"enum=waiting,enum=running,enum=done,enum=awaiting_user"`
	To     TaskStatus `json:"to" jsonschema:"enum=waiting,enum=running,enum=done,enum=awaiting_user"`
}

// TaskTitleChanged reports a task title change: the agent replacing the
// provisional prompt-derived label with its own session title, or a user
// editing a task that has not been dispatched yet.
type TaskTitleChanged struct {
	TaskID string `json:"task_id"`
	Title  string `json:"title"`
}

// SubtaskUpdated reports a subtask being created, updated, or removed. When
// Removed is true the hub deletes the subtask identified by Subtask.ID; when
// false the subtask is upserted by external_id (or by ID for the first time).
type SubtaskUpdated struct {
	TaskID  string  `json:"task_id"`
	Subtask Subtask `json:"subtask"`
	Removed bool    `json:"removed,omitempty"`
}

// SessionDelta is an incremental streamed text chunk from the agent.
type SessionDelta struct {
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
}

// SessionThought is a chunk of the agent's reasoning stream. It is live-only:
// reasoning is content, so the hub broadcasts it without persisting it or
// buffering it (a reload drops the partial trace).
type SessionThought struct {
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
}

// SessionMessage is a complete message appended to the chat history.
type SessionMessage struct {
	SessionID string  `json:"session_id"`
	Message   Message `json:"message"`
}

// SessionStateChanged reports a session's lifecycle state change.
type SessionStateChanged struct {
	SessionID string        `json:"session_id"`
	Status    SessionStatus `json:"status" jsonschema:"enum=waiting,enum=running,enum=done,enum=failed,enum=awaiting_user"`
	// Error is why the session failed: the adapter's exit/stop reason or the
	// hub's own cause ("node offline", "node restarted without the adapter").
	// Set only when Status is failed.
	Error string `json:"error,omitempty"`
}

// SessionUserInputRequested is emitted when the agent pauses and asks the user
// for input (the task moves to awaiting_user).
type SessionUserInputRequested struct {
	SessionID string `json:"session_id"`
	Prompt    string `json:"prompt"`
}

// SessionUsage reports one turn's model token usage. The node relays what the
// agent reported; the hub persists it as a token_usage row. A session with no
// reported usage produces no rows — numbers are never fabricated. The thought
// and cache counters are omitted when the agent does not report them (omission
// and an explicit zero are distinct: the former means the model exposes no
// reasoning or prompt-cache telemetry). PromptTokens is the non-cached input
// portion; TotalTokens includes thought and cached tokens as the agent
// reported them.
type SessionUsage struct {
	SessionID         string `json:"session_id"`
	Model             string `json:"model"`
	PromptTokens      int64  `json:"prompt_tokens"`
	CompletionTokens  int64  `json:"completion_tokens"`
	TotalTokens       int64  `json:"total_tokens"`
	ThoughtTokens     *int64 `json:"thought_tokens,omitempty"`
	CachedReadTokens  *int64 `json:"cached_read_tokens,omitempty"`
	CachedWriteTokens *int64 `json:"cached_write_tokens,omitempty"`
}

// SessionCommand is one slash command an agent advertises for a session
// (ACP `available_commands_update`). Name is the command without its leading
// slash; InputHint is the agent's hint for the argument, empty when the
// command takes none.
type SessionCommand struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputHint   string `json:"input_hint,omitempty"`
}

// SessionCommands carries the session's full command list. Each update
// replaces the previous list: the agent may add, remove, or reword commands
// during a session.
type SessionCommands struct {
	SessionID string           `json:"session_id"`
	Commands  []SessionCommand `json:"commands"`
}

// ---- Hub <-> Node messages ------------------------------------------------

// RegisterRequest is sent by a node when it first connects to the hub.
type RegisterRequest struct {
	Name string `json:"name"`
	Host string `json:"host,omitempty"`
	// AgentTypes are the adapter keys this daemon can run. A daemon that
	// predates this field omits it (nil), in which case the hub keeps the
	// stored list; current daemons always send an array, empty when cleared.
	AgentTypes []string `json:"agent_types"`
	// DefaultAdapter is the config's default_adapter. It is only read when
	// AgentTypes is present: an older daemon that omits the list also omits
	// this and must not clear the stored default.
	DefaultAdapter string `json:"default_adapter,omitempty"`
	// Version is the daemon's release version ("v1.2.3", or "dev" for source
	// builds). Empty means a daemon that predates the field; the hub then
	// keeps the version stored by an earlier handshake.
	Version string `json:"version,omitempty"`
	// Token is the node credential issued by a previous registration.
	Token string `json:"token,omitempty"`
	// JoinToken is the single-use pairing token required for a node that has
	// never registered. It is ignored once the node exists (Token authenticates
	// reconnects).
	JoinToken string `json:"join_token,omitempty"`
	// MachineID is the node's stable machine fingerprint (already hashed by the
	// daemon). The hub allows at most one node per fingerprint, so a second
	// daemon on the same computer cannot register under another name.
	MachineID string `json:"machine_id,omitempty"`
	// Sessions are the sessions whose adapters are still live in this daemon
	// process. Adapters live in-process, so a reconnect keeps them while an
	// upgrade or crash restarts the process and loses them: the hub fails the
	// non-terminal sessions it still believes are running on this node but that
	// are absent from this list. A daemon that predates the field omits it
	// (nil), in which case the hub leaves those sessions alone; current daemons
	// always send an array, empty when no adapter is running.
	Sessions []string `json:"sessions"`
}

// RegisterResponse acknowledges registration and issues a node id/token.
// Error is set when the hub rejects the handshake (e.g. a missing or spent
// join token); the hub closes the socket after sending it.
type RegisterResponse struct {
	NodeID string `json:"node_id,omitempty"`
	Token  string `json:"token,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ---- Hub -> Node commands -------------------------------------------------

// TaskStartCommand tells a node to launch an agent session for a task.
type TaskStartCommand struct {
	TaskID        string `json:"task_id"`
	SessionID     string `json:"session_id"`
	AgentType     string `json:"agent_type"`
	Prompt        string `json:"prompt"`
	WorkspacePath string `json:"workspace_path"`
	// AutoAllowScope is the owning workspace's permission auto-allow range.
	// Older hubs omit it; the node then asks for every permission request.
	AutoAllowScope AutoAllowScope `json:"auto_allow_scope,omitempty" jsonschema:"enum=none,enum=workspace,enum=all"`
	// AutoTitle asks the adapter to obtain the agent's own session title when
	// the task still carries a provisional (prompt-derived) one. ACP agents
	// either name the session themselves or expose a way to ask; request only
	// when the hub would apply the result. Older hubs omit it (false).
	AutoTitle bool `json:"auto_title,omitempty"`
	// UserMessage is the prompt as the hub recorded it (id, timestamp). The
	// node stores it at the head of its live transcript so a browser that
	// attaches later sees the instruction without waiting for adapter output.
	// Older hubs omit it; the node then derives one from Prompt.
	UserMessage *Message `json:"user_message,omitempty"`
	// Worktree asks the node to run this session in a fresh git worktree cut
	// from the workspace repository's current branch. The node resolves the
	// repo root, creates the checkout and reports it via MsgTaskWorktree; the
	// adapter then runs with that directory as its workspace.
	Worktree bool `json:"worktree,omitempty"`
}

// TaskWorktree reports the checkout a node created for a worktree task. Error
// is set when creation failed (the session is failed separately); Path/Branch/
// Base are empty then.
type TaskWorktree struct {
	TaskID    string `json:"task_id"`
	SessionID string `json:"session_id,omitempty"`
	Path      string `json:"path,omitempty"`
	Branch    string `json:"branch,omitempty"`
	Base      string `json:"base,omitempty"`
	Error     string `json:"error,omitempty"`
}

// WorktreeOps are the request operations the hub proxies to the node that owns
// the repository.
const (
	WorktreeOpStatus  = "status"
	WorktreeOpDiff    = "diff"
	WorktreeOpMerge   = "merge"
	WorktreeOpDiscard = "discard"
	WorktreeOpCleanup = "cleanup"
)

// WorktreeRequest asks the owning node to inspect or finalize a task's
// worktree. ReqID correlates the response. Op selects the action:
//
//   - status: report branch/base, commits ahead and working-tree changes.
//   - diff: render the checkout's changes from its divergence point through
//     the working tree as a unified diff (untracked files included).
//   - merge: commit pending changes in the checkout, merge the branch into
//     Base in the main worktree, then remove the checkout (branch kept).
//   - discard: remove the checkout and delete the branch (work is dropped).
//   - cleanup: remove the checkout but keep the branch (archive).
type WorktreeRequest struct {
	ReqID    string `json:"req_id"`
	Op       string `json:"op"`
	TaskID   string `json:"task_id,omitempty"`
	RepoPath string `json:"repo_path"`
	Path     string `json:"path"`
	Branch   string `json:"branch"`
	Base     string `json:"base"`
	Message  string `json:"message,omitempty"`
}

// WorktreeStatus describes a checkout relative to its base branch.
type WorktreeStatus struct {
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	Base       string `json:"base"`
	Commits    int    `json:"commits"`
	DirtyFiles int    `json:"dirty_files"`
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
}

// WorktreeDiff is a checkout's unified diff from the commit it diverged from
// its base branch through the current working tree. Patch is bounded by the
// node; Truncated reports that content was dropped.
type WorktreeDiff struct {
	Base      string `json:"base"`
	Patch     string `json:"patch"`
	Truncated bool   `json:"truncated,omitempty"`
}

// WorktreeResponse is the node's answer to a WorktreeRequest. Error carries a
// human-readable failure (not a merge conflict); Conflicts lists files that
// blocked a merge (the merge was aborted).
type WorktreeResponse struct {
	ReqID     string          `json:"req_id"`
	Error     string          `json:"error,omitempty"`
	Status    *WorktreeStatus `json:"status,omitempty"`
	Diff      *WorktreeDiff   `json:"diff,omitempty"`
	Conflicts []string        `json:"conflicts,omitempty"`
}

// SendMessageCommand resumes an awaiting_user session with the user's reply,
// or redirects a running one (Steer).
type SendMessageCommand struct {
	SessionID string `json:"session_id"`
	Message   string `json:"message"`
	// UserMessage is the hub's recorded copy of the reply; the node appends it
	// to the live transcript under the same id the hub broadcast.
	UserMessage *Message `json:"user_message,omitempty"`
	// Steer marks a message to a *running* session: the node interrupts the
	// in-flight turn, commits the text it had produced, and then prompts with
	// Message. The hub deliberately does not buffer or broadcast the message
	// itself: only the node knows where the interrupted turn ends, and the row
	// must appear after that text. The node echoes UserMessage (or the row it
	// minted) as a session.message once the interruption has settled.
	Steer bool `json:"steer,omitempty"`
	// Queue asks a *running* session to run Message after the in-flight turn
	// finishes, without interrupting it. The adapter holds the prompt and emits
	// UserMessage when that boundary arrives, so the transcript order is the
	// current turn's answer, then the queued user row, then the next answer.
	// Queue and Steer are mutually exclusive.
	Queue bool `json:"queue,omitempty"`
}

// SessionStarted reports the agent-side session id an adapter obtained when it
// opened (session/new) or reattached (session/load) a session. The hub stores
// it so GET /api/sessions/{id}/messages can replay the conversation through the
// owning node after the session finishes: message content is never persisted
// server-side.
type SessionStarted struct {
	SessionID         string `json:"session_id"`
	ExternalSessionID string `json:"external_session_id"`
}

// SessionTitle reports a title the agent assigned to its session (ACP
// session_info_update). The hub applies it to the owning task only while that
// task still carries a provisional title.
type SessionTitle struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
}

// SessionResumeCommand revives a finished (done/failed) session: the node
// reattaches to the agent-side session via session/load and then prompts with
// Message. ExternalSessionID is the agent-side session id recorded when the
// session first ran. The hub sends it for a user follow-up (/send) and for the
// automatic retry of a session lost with the node process (Message is then a
// continuation note, and FallbackPrompt carries the task's first instruction).
type SessionResumeCommand struct {
	SessionID     string `json:"session_id"`
	TaskID        string `json:"task_id"`
	AgentType     string `json:"agent_type"`
	WorkspacePath string `json:"workspace_path"`
	// AutoAllowScope is the owning workspace's permission auto-allow range,
	// re-read on resume so a changed setting applies to the revived session.
	AutoAllowScope    AutoAllowScope `json:"auto_allow_scope,omitempty" jsonschema:"enum=none,enum=workspace,enum=all"`
	ExternalSessionID string         `json:"external_session_id"`
	Message           string         `json:"message"`
	// AutoTitle mirrors TaskStartCommand.AutoTitle: request the agent's title
	// when the task is still provisionally named.
	AutoTitle bool `json:"auto_title,omitempty"`
	// UserMessage is the hub's recorded follow-up; the node appends it to its
	// live transcript under the id the hub broadcast.
	UserMessage *Message `json:"user_message,omitempty"`
	// FallbackPrompt is the task's original instruction, set only by the
	// automatic retry after a node restart. Reattaching can fail (the
	// agent-side conversation was pruned, or the adapter cannot reattach at
	// all); the task is still owed a run, so the node then starts a fresh
	// session with this prompt instead of prompting an empty conversation
	// with Message.
	FallbackPrompt string `json:"fallback_prompt,omitempty"`
}

// CancelCommand terminates a running session.
type CancelCommand struct {
	SessionID string `json:"session_id"`
}

// SessionHistoryRequest asks a node to replay a session's conversation from
// the agent's own session store. The hub proxies it for
// GET /api/sessions/{id}/messages: session content is deliberately never
// persisted server-side (privacy model — the hub stores task metadata and
// status events only), so history is recovered on demand. ReqID correlates
// the node's MsgSessionHistoryResp.
type SessionHistoryRequest struct {
	ReqID             string `json:"req_id"`
	SessionID         string `json:"session_id"`
	AgentType         string `json:"agent_type"`
	ExternalSessionID string `json:"external_session_id"`
	WorkspacePath     string `json:"workspace_path"`
}

// SessionHistoryResponse carries the replayed conversation (oldest first) or
// an Error when the node cannot replay: an adapter without history support, a
// missing agent-side session, or a replay failure. On error Messages is empty.
type SessionHistoryResponse struct {
	ReqID     string    `json:"req_id"`
	SessionID string    `json:"session_id"`
	Messages  []Message `json:"messages"`
	Error     string    `json:"error,omitempty"`
}

// SessionTranscriptRequest asks a node for its in-memory live transcript of a
// session. The node is the authoritative buffer while a session runs: every
// user message, complete assistant message and tool call is stored there in
// arrival order, so a browser that (re)opens the session reads an intact
// transcript even when the hub restarted or dropped WS frames. ReqID
// correlates the node's MsgSessionTranscriptResp.
type SessionTranscriptRequest struct {
	ReqID     string `json:"req_id"`
	SessionID string `json:"session_id"`
}

// SessionTranscriptResponse carries a live session's cached transcript
// (oldest first), the streaming assistant text of the in-progress turn, and
// the prompt of the unanswered user-input ask. An empty transcript is a valid
// answer: a session may be live before its first event.
type SessionTranscriptResponse struct {
	ReqID          string    `json:"req_id"`
	SessionID      string    `json:"session_id"`
	Messages       []Message `json:"messages"`
	PartialOutput  string    `json:"partial_output"`
	PartialThought string    `json:"partial_thought"`
	PendingInput   string    `json:"pending_input"`
	Error          string    `json:"error,omitempty"`
}

// FSListRequest asks a node to enumerate the directories under Path so the
// web UI can offer a folder picker instead of a blind absolute path. An empty
// Path means the node's home directory. ReqID correlates MsgFSListResp.
type FSListRequest struct {
	ReqID string `json:"req_id"`
	Path  string `json:"path,omitempty"`
}

// FSDirEntry is one directory inside a listed path. Only directories are
// reported: workspace paths must be directories, so file names are noise.
type FSDirEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// FSListResponse carries one directory listing. Path is the absolute,
// symlink-resolved directory that was listed and Parent its parent (empty at
// a filesystem root). Error is set when the node could not read the path.
type FSListResponse struct {
	ReqID   string       `json:"req_id"`
	Path    string       `json:"path,omitempty"`
	Parent  string       `json:"parent,omitempty"`
	Entries []FSDirEntry `json:"entries"`
	Error   string       `json:"error,omitempty"`
}

// ---- Node -> Hub events (reported up) ------------------------------------

// Todo is one item in the agent's todo list, mirrored to a Subtask.
type Todo struct {
	ID     string        `json:"id"`
	Title  string        `json:"title"`
	Status SubtaskStatus `json:"status" jsonschema:"enum=pending,enum=in_progress,enum=done"`
}

// TodoUpdate is the full todo list snapshot for a session after a change.
type TodoUpdate struct {
	SessionID string `json:"session_id"`
	Todos     []Todo `json:"todos"`
}
