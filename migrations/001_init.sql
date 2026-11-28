-- 一次 POST 对应一条任务，不以相同 code 或 repo 自动去重。
CREATE TABLE review_tasks (
    id TEXT PRIMARY KEY, -- 主键自带唯一 B-tree 索引。
    language TEXT NOT NULL CHECK (octet_length(language) BETWEEN 1 AND 32), -- 按字节限制。
    code TEXT NOT NULL CHECK (octet_length(code) BETWEEN 1 AND 65536), -- 原始代码。
    repo TEXT NOT NULL DEFAULT '' CHECK (octet_length(repo) <= 256), -- 可选来源标签。
    commit_id TEXT NOT NULL DEFAULT '' CHECK (octet_length(commit_id) <= 128),
    file TEXT NOT NULL DEFAULT '' CHECK (octet_length(file) <= 512), -- 单片段所属文件标签。
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','running','completed','failed')),
    error_code TEXT, -- SQL NULL 表示无失败，不是空字符串或 'null' 字符串。
    error_message TEXT, -- 只保存业务层生成的安全文案。
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), -- 实际时间点。
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), -- UPDATE 时显式更新。
    CHECK ((status = 'failed' AND error_code IS NOT NULL AND error_message IS NOT NULL)
        OR (status <> 'failed' AND error_code IS NULL AND error_message IS NULL)) -- 防止状态自相矛盾。
);

-- 一份完成任务只有一份报告，task_id 同时是主键和外键，表达一对一关系。
CREATE TABLE review_results (
    task_id TEXT PRIMARY KEY REFERENCES review_tasks(id) ON DELETE CASCADE,
    summary TEXT NOT NULL CHECK (octet_length(summary) BETWEEN 1 AND 4000),
    provider TEXT NOT NULL, -- demo / openai-compatible，由适配器提供。
    model TEXT NOT NULL, -- 实际模型标识。
    prompt_version TEXT NOT NULL, -- 区分后续实验版本。
    latency_ms BIGINT NOT NULL CHECK (latency_ms >= 0), -- 审查器耗时，不含落库。
    prompt_tokens BIGINT CHECK (prompt_tokens >= 0), -- 未报告用量时三个字段一起为 NULL。
    completion_tokens BIGINT CHECK (completion_tokens >= 0),
    total_tokens BIGINT CHECK (total_tokens >= 0), -- 保留供应商总量，不擅自重算。
    CHECK ((prompt_tokens IS NULL AND completion_tokens IS NULL AND total_tokens IS NULL)
        OR (prompt_tokens IS NOT NULL AND completion_tokens IS NOT NULL AND total_tokens IS NOT NULL))
);

-- 报告与问题是一对多；零问题报告依然可表示已完成。
CREATE TABLE review_issues (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, -- 数据库分配明细内部 ID。
    task_id TEXT NOT NULL REFERENCES review_results(task_id) ON DELETE CASCADE,
    position INTEGER NOT NULL CHECK (position >= 0), -- SQL 无默认行序，显式保存原数组顺序。
    severity TEXT NOT NULL CHECK (severity IN ('high','medium','low')),
    line INTEGER NOT NULL CHECK (line >= 1), -- 相对于本次 code 的行号，不是 Diff 行号。
    message TEXT NOT NULL CHECK (octet_length(message) BETWEEN 1 AND 4000),
    suggestion TEXT NOT NULL CHECK (octet_length(suggestion) BETWEEN 1 AND 4000),
    UNIQUE (task_id, position) -- 同时支持按 task_id 查询并依 position 排序。
);

-- 相同 created_at 用 id 决定顺序，避免同时间记录顺序随机。
CREATE INDEX review_tasks_history_idx ON review_tasks (created_at DESC, id DESC);
-- 状态过滤后按时间取前几条；只为实际查询加索引，索引也有写入维护成本。
CREATE INDEX review_tasks_status_history_idx ON review_tasks (status, created_at DESC, id DESC);
