-- +goose Up
-- Per-task git worktree isolation: a task may run in its own checkout so
-- parallel tasks in one workspace do not share a working tree. The hub stores
-- only bookkeeping; the node owns the directory. worktree_merged_at /
-- worktree_discarded_at record the operator's review outcome.
ALTER TABLE task
    ADD COLUMN worktree_enabled boolean NOT NULL DEFAULT false,
    ADD COLUMN worktree_path text,
    ADD COLUMN worktree_branch text,
    ADD COLUMN worktree_base text,
    ADD COLUMN worktree_merged_at timestamptz,
    ADD COLUMN worktree_discarded_at timestamptz;

-- +goose Down
ALTER TABLE task
    DROP COLUMN IF EXISTS worktree_discarded_at,
    DROP COLUMN IF EXISTS worktree_merged_at,
    DROP COLUMN IF EXISTS worktree_base,
    DROP COLUMN IF EXISTS worktree_branch,
    DROP COLUMN IF EXISTS worktree_path,
    DROP COLUMN IF EXISTS worktree_enabled;
