-- 增量迁移：扩展异步执行租约、重试字段及 Transactional Outbox 表。
ALTER TABLE review_tasks
    ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 3),
    ADD COLUMN lease_until TIMESTAMPTZ, -- 执行权截止时间；使用数据库时钟统一判断。
    ADD COLUMN next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    ADD COLUMN last_error_code TEXT; -- 重试期间也能查询最近一次失败类别。

-- Outbox 是“待寄信箱”：业务数据与待发事件必须在同一事务里提交。
CREATE TABLE review_outbox (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES review_tasks(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('review','dead')), -- 正常调度 / 最终失败通知。
    generation INTEGER NOT NULL CHECK (generation >= 0), -- 哪一次执行结束后产生的事件。
    available_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), -- 重试到期才可发布。
    published_at TIMESTAMPTZ, -- NULL 表示尚未确认投递；不是“尚未消费”。
    UNIQUE (task_id, kind, generation) -- 同一状态转移不能产生两条相同待发事件。
);
CREATE INDEX review_outbox_pending_idx ON review_outbox (available_at, id)
    WHERE published_at IS NULL;
CREATE INDEX review_tasks_expired_idx ON review_tasks (lease_until)
    WHERE status='running';
