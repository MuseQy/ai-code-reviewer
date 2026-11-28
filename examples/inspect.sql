-- 只读排查查询：在 ai_code_reviewer 数据库中执行。
SELECT id, status, attempts, lease_until, next_attempt_at, last_error_code,
       error_code, created_at, updated_at
FROM review_tasks ORDER BY created_at DESC LIMIT 20;

-- published_at=NULL 是尚未确认发布；未来 available_at 表示重试等待。
SELECT id, task_id, kind, generation, available_at, published_at
FROM review_outbox ORDER BY id DESC LIMIT 30;

-- 尚待发布的积压。该计数不是 RabbitMQ 队列长度。
SELECT kind, count(*) AS unsent, min(available_at) AS earliest
FROM review_outbox WHERE published_at IS NULL GROUP BY kind;

-- 需要 relay 恢复的任务，不能据此手工无条件重置全部 running。
SELECT id, attempts, lease_until FROM review_tasks
WHERE status='running' AND lease_until<=clock_timestamp();

-- 对照固定 SHA、Diff、报告与已知用量；NULL 用量不能当作零。
SELECT t.id, t.github_source, t.changes, r.summary, r.provider, r.total_tokens
FROM review_tasks t LEFT JOIN review_results r ON r.task_id=t.id
ORDER BY t.created_at DESC LIMIT 5;

-- 检查是否存在同一 delivery_id 重复建任务的异常记录（正常应为空结果集）。
SELECT github_source->>'delivery_id' AS delivery, count(*)
FROM review_tasks WHERE github_source IS NOT NULL
GROUP BY github_source->>'delivery_id' HAVING count(*)>1;
