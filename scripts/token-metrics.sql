-- 1. 所有尝试的调用账本（包括失败、重试、升级和崩溃遗留的 started）。不要只 SUM 最终成功报告。
-- NULL 不转为零。known_* 只是已知部分；unknown_usage_calls > 0 时不能称为完整账单。
SELECT COALESCE(NULLIF(tier, ''), record ->> 'tier', 'single') AS tier,
       COALESCE(record #>> '{metadata,provider}', 'unknown') AS provider,
       COALESCE(record #>> '{metadata,model}', 'unknown') AS model,
       COUNT(*) AS call_intents,
       COUNT(*) FILTER (WHERE status = 'started') AS unfinished_intents,
       COUNT(*) FILTER (WHERE status = 'failed') AS failed_calls,
       COUNT(*) FILTER (WHERE record #>> '{metadata,usage,total_tokens}' IS NULL) AS unknown_usage_calls,
       SUM((record #>> '{metadata,usage,prompt_tokens}')::bigint) AS known_prompt_tokens,
       SUM((record #>> '{metadata,usage,completion_tokens}')::bigint) AS known_completion_tokens,
       SUM((record #>> '{metadata,usage,total_tokens}')::bigint) AS known_total_tokens,
       SUM((record ->> 'estimated_cost_usd')::numeric) AS known_estimated_cost_usd,
       COUNT(*) FILTER (WHERE record ->> 'estimated_cost_usd' IS NULL) AS unknown_cost_calls,
       AVG((record #>> '{metadata,latency_ms}')::numeric) FILTER (WHERE status <> 'started') AS mean_finished_call_ms
FROM review_calls
GROUP BY 1,2,3 ORDER BY 1,2,3;

-- 2. 模型分级路由聚合（按 (task_id, attempt, chunk) 统计普通命中率、升级率与直达旗舰数）。
-- 未启用路由的旧记录（tier=''）不纳入路由分母；无路由数据时比率返回 NULL。
WITH normalized_calls AS (
    SELECT task_id, attempt, chunk, status, record,
           COALESCE(NULLIF(tier, ''), record ->> 'tier', '') AS eff_tier
    FROM review_calls
), routed_units AS (
    SELECT task_id, attempt, chunk,
           bool_or(eff_tier = 'cheap') AS has_cheap,
           bool_or(eff_tier = 'flagship') AS has_flagship,
           bool_or(eff_tier = 'cheap' AND COALESCE((record ->> 'escalated')::boolean, false))
               OR (bool_or(eff_tier = 'cheap') AND bool_or(eff_tier = 'flagship')) AS escalated
    FROM normalized_calls
    WHERE eff_tier IN ('cheap', 'flagship')
    GROUP BY task_id, attempt, chunk
)
SELECT COUNT(*) AS routed_units,
       COUNT(*) FILTER (WHERE has_cheap) AS cheap_initial,
       COUNT(*) FILTER (WHERE has_cheap AND NOT escalated) AS cheap_final,
       COUNT(*) FILTER (WHERE has_flagship AND NOT has_cheap) AS flagship_direct,
       COUNT(*) FILTER (WHERE escalated) AS escalated_units,
       CASE WHEN COUNT(*) > 0
            THEN ROUND(100.0 * COUNT(*) FILTER (WHERE has_cheap) / COUNT(*), 2)
       END AS cheap_hit_rate_pct,
       CASE WHEN COUNT(*) > 0
            THEN ROUND(100.0 * COUNT(*) FILTER (WHERE has_cheap AND NOT escalated) / COUNT(*), 2)
       END AS cheap_final_rate_pct,
       CASE WHEN COUNT(*) FILTER (WHERE has_cheap) > 0
            THEN ROUND(100.0 * COUNT(*) FILTER (WHERE escalated) / COUNT(*) FILTER (WHERE has_cheap), 2)
       END AS escalation_rate_pct
FROM routed_units;

-- 3. 只有一个任务的所有调用用量都已知，才纳入完整任务平均值。
-- 统计单位是任务，包含该任务所有 attempt；零调用任务单独统计，避免误当未知/免费。
WITH per_task AS (
    SELECT task_id, COUNT(*) AS calls,
           COUNT(*) FILTER (WHERE record #>> '{metadata,usage,total_tokens}' IS NULL) AS unknown_calls,
           SUM((record #>> '{metadata,usage,total_tokens}')::bigint) AS tokens
    FROM review_calls GROUP BY task_id
)
SELECT t.status, COUNT(*) AS tasks,
       COUNT(*) FILTER (WHERE c.task_id IS NULL) AS tasks_without_calls,
       COUNT(*) FILTER (WHERE c.unknown_calls = 0) AS tasks_with_complete_usage,
       AVG(c.tokens) FILTER (WHERE c.unknown_calls = 0) AS mean_known_tokens_per_task
FROM review_tasks t LEFT JOIN per_task c ON c.task_id = t.id
GROUP BY t.status ORDER BY t.status;
