-- A task can have many calls and only one plan. Aggregate them independently.
-- $1 (nullable timestamptz) restricts the snapshot to tasks created / calls started at or after $1.
WITH window_tasks AS (
    SELECT id,
        status
    FROM review_tasks
    WHERE created_at >= COALESCE($1::timestamptz, '-infinity'::timestamptz)
),
tasks AS (
    SELECT count(*) AS total,
        count(*) FILTER (
            WHERE status = 'pending'
        ) AS pending,
        count(*) FILTER (
            WHERE status = 'running'
        ) AS running,
        count(*) FILTER (
            WHERE status = 'completed'
        ) AS completed,
        count(*) FILTER (
            WHERE status = 'failed'
        ) AS failed
    FROM window_tasks
),
plans AS (
    SELECT count(*) AS reports,
        coalesce(
            sum(
                jsonb_array_length(nullif(r.optimization->'skipped', 'null'::jsonb))
            ),
            0
        ) AS skipped,
        sum(
            (
                r.optimization->>'baseline_estimated_prompt_tokens'
            )::bigint
        ) AS baseline,
        sum(
            (
                r.optimization->>'planned_estimated_prompt_tokens'
            )::bigint
        ) AS planned
    FROM review_results r
        JOIN window_tasks wt ON wt.id = r.task_id
    WHERE jsonb_typeof(r.optimization) = 'object'
),
window_calls AS (
    SELECT task_id,
        attempt,
        chunk,
        tier,
        status,
        record
    FROM review_calls
    WHERE started_at >= COALESCE($1::timestamptz, '-infinity'::timestamptz)
),
per_task AS (
    SELECT task_id,
        count(*) AS intents,
        count(record#>>'{metadata,usage,total_tokens}') AS known_usage,
        sum(
            (record#>>'{metadata,usage,prompt_tokens}')::bigint
        ) AS prompt,
        sum(
            (record#>>'{metadata,usage,completion_tokens}')::bigint
        ) AS completion,
        sum(
            (record#>>'{metadata,usage,total_tokens}')::bigint
        ) AS tokens,
        count(record->>'estimated_cost_usd') AS known_cost,
        sum((record->>'estimated_cost_usd')::numeric) AS cost
    FROM window_calls
    GROUP BY task_id
),
ledger AS (
    SELECT coalesce(sum(intents), 0) AS intents,
        coalesce(sum(known_usage), 0) AS known_usage,
        coalesce(sum(intents - known_usage), 0) AS unknown_usage,
        sum(prompt) AS prompt,
        sum(completion) AS completion,
        sum(tokens) AS tokens,
        coalesce(sum(known_cost), 0) AS known_cost,
        sum(cost)::text AS cost,
        count(*) FILTER (
            WHERE known_usage = intents
        ) AS complete_tasks,
        avg(tokens) FILTER (
            WHERE known_usage = intents
        ) AS mean_tokens
    FROM per_task
),
normalized_calls AS (
    SELECT task_id,
        attempt,
        chunk,
        status,
        record,
        coalesce(nullif(tier, ''), record->>'tier', '') AS eff_tier
    FROM window_calls
),
routed_units AS (
    SELECT task_id,
        attempt,
        chunk,
        bool_or(eff_tier = 'cheap') AS has_cheap,
        bool_or(eff_tier = 'flagship') AS has_flagship,
        bool_or(
            eff_tier = 'cheap'
            AND coalesce((record->>'escalated')::boolean, false)
        )
        OR (
            bool_or(eff_tier = 'cheap')
            AND bool_or(eff_tier = 'flagship')
        ) AS escalated
    FROM normalized_calls
    WHERE eff_tier IN ('cheap', 'flagship')
    GROUP BY task_id,
        attempt,
        chunk
),
routing_summary AS (
    SELECT count(*) AS routed_units,
        count(*) FILTER (
            WHERE has_cheap
        ) AS cheap_initial,
        count(*) FILTER (
            WHERE has_cheap
                AND NOT escalated
        ) AS cheap_final,
        count(*) FILTER (
            WHERE has_flagship
                AND NOT has_cheap
        ) AS flagship_direct,
        count(*) FILTER (
            WHERE escalated
        ) AS escalated_units,
        CASE
            WHEN count(*) > 0 THEN (
                100.0 * count(*) FILTER (
                    WHERE has_cheap
                ) / count(*)
            )::double precision
        END AS cheap_hit_rate,
        CASE
            WHEN count(*) > 0 THEN (
                100.0 * count(*) FILTER (
                    WHERE has_cheap
                        AND NOT escalated
                ) / count(*)
            )::double precision
        END AS cheap_final_rate,
        CASE
            WHEN count(*) FILTER (
                WHERE has_cheap
            ) > 0 THEN (
                100.0 * count(*) FILTER (
                    WHERE escalated
                ) / count(*) FILTER (
                    WHERE has_cheap
                )
            )::double precision
        END AS escalation_rate
    FROM routed_units
),
tier_stats AS (
    SELECT count(*) FILTER (
            WHERE eff_tier = 'cheap'
        ) AS cheap_total,
        count(*) FILTER (
            WHERE eff_tier = 'cheap'
                AND status = 'succeeded'
        ) AS cheap_succeeded,
        count(*) FILTER (
            WHERE eff_tier = 'cheap'
                AND status = 'failed'
        ) AS cheap_failed,
        CASE
            WHEN count(*) FILTER (
                WHERE eff_tier = 'cheap'
                    AND status IN ('succeeded', 'failed')
            ) > 0 THEN (
                100.0 * count(*) FILTER (
                    WHERE eff_tier = 'cheap'
                        AND status = 'failed'
                ) / count(*) FILTER (
                    WHERE eff_tier = 'cheap'
                        AND status IN ('succeeded', 'failed')
                )
            )::double precision
        END AS cheap_failure_rate,
        count(record#>>'{metadata,usage,total_tokens}') FILTER (
            WHERE eff_tier = 'cheap'
        ) AS cheap_known_usage,
        sum(
            (record#>>'{metadata,usage,prompt_tokens}')::bigint
        ) FILTER (
            WHERE eff_tier = 'cheap'
        ) AS cheap_prompt,
        sum(
            (record#>>'{metadata,usage,completion_tokens}')::bigint
        ) FILTER (
            WHERE eff_tier = 'cheap'
        ) AS cheap_completion,
        sum(
            (record#>>'{metadata,usage,total_tokens}')::bigint
        ) FILTER (
            WHERE eff_tier = 'cheap'
        ) AS cheap_tokens,
        count(record->>'estimated_cost_usd') FILTER (
            WHERE eff_tier = 'cheap'
        ) AS cheap_known_cost,
        sum((record->>'estimated_cost_usd')::numeric) FILTER (
            WHERE eff_tier = 'cheap'
        )::text AS cheap_cost,
        count(*) FILTER (
            WHERE eff_tier = 'flagship'
        ) AS flagship_total,
        count(*) FILTER (
            WHERE eff_tier = 'flagship'
                AND status = 'succeeded'
        ) AS flagship_succeeded,
        count(*) FILTER (
            WHERE eff_tier = 'flagship'
                AND status = 'failed'
        ) AS flagship_failed,
        CASE
            WHEN count(*) FILTER (
                WHERE eff_tier = 'flagship'
                    AND status IN ('succeeded', 'failed')
            ) > 0 THEN (
                100.0 * count(*) FILTER (
                    WHERE eff_tier = 'flagship'
                        AND status = 'failed'
                ) / count(*) FILTER (
                    WHERE eff_tier = 'flagship'
                        AND status IN ('succeeded', 'failed')
                )
            )::double precision
        END AS flagship_failure_rate,
        count(record#>>'{metadata,usage,total_tokens}') FILTER (
            WHERE eff_tier = 'flagship'
        ) AS flagship_known_usage,
        sum(
            (record#>>'{metadata,usage,prompt_tokens}')::bigint
        ) FILTER (
            WHERE eff_tier = 'flagship'
        ) AS flagship_prompt,
        sum(
            (record#>>'{metadata,usage,completion_tokens}')::bigint
        ) FILTER (
            WHERE eff_tier = 'flagship'
        ) AS flagship_completion,
        sum(
            (record#>>'{metadata,usage,total_tokens}')::bigint
        ) FILTER (
            WHERE eff_tier = 'flagship'
        ) AS flagship_tokens,
        count(record->>'estimated_cost_usd') FILTER (
            WHERE eff_tier = 'flagship'
        ) AS flagship_known_cost,
        sum((record->>'estimated_cost_usd')::numeric) FILTER (
            WHERE eff_tier = 'flagship'
        )::text AS flagship_cost
    FROM normalized_calls
)
SELECT t.total,
    t.pending,
    t.running,
    t.completed,
    t.failed,
    p.reports,
    p.skipped,
    p.baseline,
    p.planned,
    l.intents,
    l.known_usage,
    l.unknown_usage,
    l.prompt,
    l.completion,
    l.tokens,
    l.known_cost,
    l.cost,
    l.complete_tasks,
    l.mean_tokens,
    r.routed_units,
    r.cheap_initial,
    r.cheap_final,
    r.flagship_direct,
    r.escalated_units,
    r.cheap_hit_rate,
    r.cheap_final_rate,
    r.escalation_rate,
    ts.cheap_total,
    ts.cheap_succeeded,
    ts.cheap_failed,
    ts.cheap_failure_rate,
    ts.cheap_known_usage,
    ts.cheap_prompt,
    ts.cheap_completion,
    ts.cheap_tokens,
    ts.cheap_known_cost,
    ts.cheap_cost,
    ts.flagship_total,
    ts.flagship_succeeded,
    ts.flagship_failed,
    ts.flagship_failure_rate,
    ts.flagship_known_usage,
    ts.flagship_prompt,
    ts.flagship_completion,
    ts.flagship_tokens,
    ts.flagship_known_cost,
    ts.flagship_cost
FROM tasks t
    CROSS JOIN plans p
    CROSS JOIN ledger l
    CROSS JOIN routing_summary r
    CROSS JOIN tier_stats ts;