package repository

import (
	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
	"context"
	"database/sql"
	"encoding/json"
)

// 与任务读取使用同一个只读事务，避免把不同时间的调用记录拼在一起。
func readCalls(ctx context.Context, tx *sql.Tx, task *model.Review) error {
	rows, err := tx.QueryContext(ctx, `SELECT record FROM review_calls WHERE task_id=$1 ORDER BY attempt,chunk,started_at,tier`, task.ID)
	if err != nil {
		return database.SafeError("read calls", err)
	}
	defer rows.Close()
	for rows.Next() {
		var data []byte
		var call model.CallRecord
		if err := rows.Scan(&data); err != nil {
			return database.SafeError("scan call", err)
		}
		if err := json.Unmarshal(data, &call); err != nil {
			return database.SafeError("decode call", err)
		}
		task.Calls = append(task.Calls, call)
	}
	return database.SafeError("read calls", rows.Err())
}

// BeginCall 在模型请求前提交意图，复用当前领取凭据检查租约。
// 不使用 ON CONFLICT 覆盖：同一 attempt/chunk/tier 不能悄悄发起第二次调用。
func (p *PostgresRepository) BeginCall(ctx context.Context, record model.CallRecord) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if record.Attempt != p.attempt || record.Status != "started" {
		return model.ErrStateConflict
	}
	data, err := json.Marshal(record)
	if err != nil {
		return database.SafeError("encode call", err)
	}
	changed, err := p.db.ExecContext(ctx, `INSERT INTO review_calls(task_id,attempt,chunk,tier,status,record)
        SELECT id,$2,$3,$4,'started',$5::jsonb FROM review_tasks
        WHERE id=$1 AND status='running' AND
        (($2=0 AND attempts=0 AND lease_until IS NULL) OR ($2>0 AND attempts=$2 AND lease_until>clock_timestamp()))`, record.TaskID, record.Attempt, record.Chunk, record.Tier, string(data))
	return changedOne(changed, err)
}

// FinishCall 允许已过期执行者补记它自己的调用事实，不能写其他 attempt，也不能改变任务状态。
// 这与 Complete 的租约限制不同：旧调用可能确实已计费，丢掉它会低估费用。
func (p *PostgresRepository) FinishCall(ctx context.Context, record model.CallRecord) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if record.Attempt != p.attempt || (record.Status != "succeeded" && record.Status != "failed") {
		return model.ErrStateConflict
	}
	data, err := json.Marshal(record)
	if err != nil {
		return database.SafeError("encode call", err)
	}
	changed, err := p.db.ExecContext(ctx, `UPDATE review_calls SET status=$5,record=$6::jsonb,finished_at=clock_timestamp()
        WHERE task_id=$1 AND attempt=$2 AND chunk=$3 AND tier=$4 AND status='started'`, record.TaskID, record.Attempt, record.Chunk, record.Tier, record.Status, string(data))
	return changedOne(changed, err)
}

// FindSucceededCall 查询同一任务在历史 attempt 中已成功且缓存了已校验结果的同指纹分块记录，
// 让多 Chunk 任务在后半段偶发失败重试时可以跳过已成功分块，避免重复计费。
func (p *PostgresRepository) FindSucceededCall(ctx context.Context, taskID, inputSHA256, tier, policyVersion, promptVersion string) (model.CallRecord, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var data []byte
	err := p.db.QueryRowContext(ctx, `SELECT record FROM review_calls
        WHERE task_id=$1
          AND status='succeeded'
          AND tier=$2
          AND record->>'input_sha256'=$3
          AND record->>'policy_version'=$4
          AND record #>> '{metadata,prompt_version}'=$5
          AND record->'cached_result' IS NOT NULL
        ORDER BY attempt DESC
        LIMIT 1`, taskID, tier, inputSHA256, policyVersion, promptVersion).Scan(&data)
	if err == sql.ErrNoRows {
		return model.CallRecord{}, false, nil
	}
	if err != nil {
		return model.CallRecord{}, false, database.SafeError("find succeeded call", err)
	}
	var record model.CallRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return model.CallRecord{}, false, database.SafeError("decode cached call", err)
	}
	if record.CachedResult == nil {
		return model.CallRecord{}, false, nil
	}
	return record, true, nil
}
