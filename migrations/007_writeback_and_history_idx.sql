-- 支持 PR 审查结果回写状态追踪、异步补发重试，以及同 PR 历史审查查询索引。
ALTER TABLE review_tasks
    ADD COLUMN writeback_status TEXT NOT NULL DEFAULT ''
        CHECK (writeback_status IN ('', 'pending', 'posted', 'stale', 'failed')),
    ADD COLUMN writeback_attempts INTEGER NOT NULL DEFAULT 0 CHECK (writeback_attempts >= 0),
    ADD COLUMN writeback_next_at TIMESTAMPTZ,
    ADD COLUMN writeback_error TEXT NOT NULL DEFAULT '';

CREATE INDEX review_tasks_writeback_pending_idx
    ON review_tasks (writeback_next_at, id)
    WHERE status = 'completed' AND writeback_status = 'pending';

CREATE INDEX review_tasks_pr_history_idx
    ON review_tasks ((github_source->>'repo'), (github_source->>'pr_number'), created_at DESC, id DESC)
    WHERE status = 'completed' AND github_source->>'event' = 'pull_request';
