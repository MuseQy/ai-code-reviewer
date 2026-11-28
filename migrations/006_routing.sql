-- 支持模型分级路由与同块自动升级：同一 (task_id, attempt, chunk) 下可分别记录 cheap 初审与 flagship 升级复审。
ALTER TABLE review_calls ADD COLUMN tier text NOT NULL DEFAULT '';
ALTER TABLE review_calls DROP CONSTRAINT review_calls_pkey;
ALTER TABLE review_calls ADD PRIMARY KEY (task_id, attempt, chunk, tier);
CREATE INDEX review_calls_tier_idx ON review_calls(tier) WHERE tier <> '';
