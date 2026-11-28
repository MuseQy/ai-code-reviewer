-- 成功报告附带计划；每次调用事实独立保存，失败任务也能统计已知用量。
ALTER TABLE review_results ADD COLUMN optimization jsonb;

CREATE TABLE review_calls (
    task_id text NOT NULL REFERENCES review_tasks(id),
    attempt integer NOT NULL CHECK (attempt >= 0),
    chunk integer NOT NULL CHECK (chunk > 0),
    status text NOT NULL CHECK (status IN ('started','succeeded','failed')),
    record jsonb NOT NULL,
    started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    finished_at timestamptz,
    PRIMARY KEY(task_id, attempt, chunk)
);
CREATE INDEX review_calls_started_at_idx ON review_calls(started_at);
