-- 增量迁移：为任务表扩展 GitHub 来源与 Diff 快照字段。
ALTER TABLE review_tasks
    ADD COLUMN github_source JSONB, -- SQL NULL 代表手动 code 输入。
    ADD COLUMN changes JSONB; -- 获取成功后的不可变 Diff 快照；尚未获取时为 NULL。

-- 来源任务提交时只有 SHA，尚无 code；允许其 code 为空，但保留手动输入的字节边界。
ALTER TABLE review_tasks DROP CONSTRAINT review_tasks_code_check;
ALTER TABLE review_tasks ADD CONSTRAINT review_tasks_input_check CHECK (
    (github_source IS NULL AND octet_length(code) BETWEEN 1 AND 65536 AND changes IS NULL)
    OR (github_source IS NOT NULL AND jsonb_typeof(github_source)='object' AND code='')
);
ALTER TABLE review_tasks ADD CONSTRAINT review_tasks_changes_check CHECK (
    changes IS NULL OR jsonb_typeof(changes)='object'
);

-- 多文件 issue 需要文件路径；旧记录默认空字符串，继续以单片段 code 定位。
ALTER TABLE review_issues ADD COLUMN file TEXT NOT NULL DEFAULT '' CHECK (octet_length(file)<=512);
-- 普通索引用于按 delivery_id 排查历史投递记录；唯一幂等约束见 004_idempotency.sql。
CREATE INDEX review_tasks_delivery_idx ON review_tasks ((github_source->>'delivery_id'))
    WHERE github_source IS NOT NULL;
