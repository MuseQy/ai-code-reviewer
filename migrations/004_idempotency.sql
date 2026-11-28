-- Redis 的 TTL 只控制短锁；这里的记录决定同一投递是否已被可靠接收。
CREATE TABLE github_deliveries (
    delivery_id TEXT PRIMARY KEY CHECK (length(delivery_id) BETWEEN 1 AND 128),
    fingerprint TEXT NOT NULL CHECK (fingerprint ~ '^[0-9a-f]{64}$'),
    task_id TEXT NOT NULL UNIQUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    -- 同一事务先占 delivery 唯一键，再创建 task；提交时再检查外键。
    FOREIGN KEY (task_id) REFERENCES review_tasks(id) DEFERRABLE INITIALLY DEFERRED
);
-- 不自动删除记录：本 Demo 的去重窗口等于任务/投递记录的保留期。
