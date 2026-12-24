// Package repository 将业务仓库接口翻译成参数化 SQL；HTTP 和 LLM 不需要认识它。
package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
	"github.com/jackc/pgx/v5/pgconn"
)

type PostgresRepository struct {
	attempt         int           // 大于 0 时，本仓库只允许当前执行版本且租约有效的写入。
	enableWriteback bool          // 为 true 时，完成 PR 任务的同时在同事务里登记待回写状态。
	db              *sql.DB       // 共享连接池；仓库不负责关闭它。
	timeout         time.Duration // 一次仓库操作的上限，包含等连接、SQL 和结果读取。
}

func NewPostgres(db *sql.DB, timeout time.Duration) *PostgresRepository {
	return &PostgresRepository{db: db, timeout: timeout} // 由 main 负责组装。
}

// WithPRWriteback 返回开启/关闭 PR 持久化回写意图的仓库副本，不修改原实例。
func (p *PostgresRepository) WithPRWriteback(enabled bool) *PostgresRepository {
	cp := *p
	cp.enableWriteback = enabled
	return &cp
}

func (p *PostgresRepository) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	return database.SafeError("ping", p.db.PingContext(ctx)) // 不调用模型、不改业务数据。
}

// CreateTask 用显式列清单写入输入；时间和 pending 状态由数据库默认值生成。
func (p *PostgresRepository) CreateTask(ctx context.Context, task model.Review) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return database.SafeError("begin submit", err)
	}
	defer tx.Rollback()
	if err := insertTaskTx(ctx, tx, task); err != nil {
		return err
	}
	return database.SafeError("commit submit", tx.Commit())
}

// insertTaskTx 接受调用方的事务：普通提交写两张表，幂等提交写三张表。
// 它不自己 Commit，事务边界始终由最外层仓库方法负责。
func insertTaskTx(ctx context.Context, tx *sql.Tx, task model.Review) error {
	source, err := json.Marshal(task.Source)
	if err != nil {
		return database.SafeError("encode source", err)
	}
	_, err = tx.ExecContext(ctx, `
        INSERT INTO review_tasks (id, language, code, repo, commit_id, file, github_source)
        VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7::jsonb,'null'::jsonb))`,
		task.ID, task.Language, task.Code, task.Repo, task.CommitID, task.File, string(source))
	// $1 等占位符与参数分开发送；即使 code 含引号或 DROP TABLE，也只是文本值。
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return model.ErrAlreadyExists
	}
	if err != nil {
		return database.SafeError("create task", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO review_outbox(task_id,kind,generation) VALUES ($1,'review',0)`, task.ID); err != nil {
		return database.SafeError("create outbox", err)
	}
	return nil // 外层提交事务后，API 才能承诺成功。
}

// Start 的 WHERE 条件就是比较并更新；不能先 SELECT 状态再无条件 UPDATE。
func (p *PostgresRepository) Start(ctx context.Context, id string) error {
	if p.attempt > 0 {
		return p.checkLease(ctx, id)
	} // Worker 已 Claim；此处只检查自己的领取凭据。
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	result, err := p.db.ExecContext(ctx, `UPDATE review_tasks
        SET status = 'running', updated_at = clock_timestamp()
        WHERE id = $1 AND status = 'pending' AND attempts=0 AND lease_until IS NULL`, id)
	return changedOne(result, err) // 两个并发执行者中最多一个影响一行。
}

// Complete 把状态、报告、问题放在同一个短事务内；LLM 调用在进入本方法前就已结束。
func (p *PostgresRepository) Complete(ctx context.Context, id string, report model.ReviewResult) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	tx, err := p.db.BeginTx(ctx, nil) // 默认 READ COMMITTED 足够，条件 UPDATE 会锁定目标行。
	if err != nil {
		return database.SafeError("begin completion", err)
	}
	defer tx.Rollback() // 任意中途错误都回滚；成功 Commit 后 Rollback 只返回 ErrTxDone，可忽略。
	changed, err := tx.ExecContext(ctx, `UPDATE review_tasks
        SET status = 'completed',
            lease_until = NULL,
            last_error_code = NULL,
            writeback_status = CASE
                WHEN $3 AND github_source->>'event' = 'pull_request' AND COALESCE((github_source->>'pr_number')::int, 0) > 0
                THEN 'pending'
                ELSE ''
            END,
            writeback_next_at = CASE
                WHEN $3 AND github_source->>'event' = 'pull_request' AND COALESCE((github_source->>'pr_number')::int, 0) > 0
                THEN clock_timestamp()
                ELSE NULL
            END,
            updated_at = clock_timestamp()
        WHERE id = $1 AND status = 'running' AND (($2=0 AND attempts=0 AND lease_until IS NULL) OR ($2>0 AND attempts=$2 AND lease_until>clock_timestamp()))`, id, p.attempt, p.enableWriteback)
	if err := changedOne(changed, err); err != nil {
		return err
	}
	// 此时 completed 只在当前事务可见，其他连接看不到尚未提交的状态。
	var prompt, completion, total any // any 的 nil 作为 SQL NULL 发送，保留“未知用量”。
	if usage := report.Metadata.Usage; usage != nil {
		prompt, completion, total = usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens
	}
	optimization, err := json.Marshal(report.Metadata.Optimization)
	if err != nil {
		return database.SafeError("encode optimization", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO review_results
        (task_id, summary, provider, model, prompt_version, latency_ms, prompt_tokens, completion_tokens, total_tokens, optimization)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10::jsonb,'null'::jsonb))`, id, report.Summary,
		report.Metadata.Provider, report.Metadata.Model, report.Metadata.PromptVersion,
		report.Metadata.LatencyMS, prompt, completion, total, string(optimization))
	if err != nil {
		return database.SafeError("insert report", err)
	}
	for position, issue := range report.Issues { // 数组下标从 0 开始，用于恢复展示顺序。
		_, err = tx.ExecContext(ctx, `INSERT INTO review_issues
            (task_id, position, severity, line, message, suggestion, file) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			id, position, issue.Severity, issue.Line, issue.Message, issue.Suggestion, issue.File)
		if err != nil {
			return database.SafeError("insert issue", err)
		} // 第 N 条失败，前面所有写入也回滚。
	}
	return database.SafeError("commit completion", tx.Commit()) // 只有 Commit 确认成功才报告保存成功。
}

func (p *PostgresRepository) Fail(ctx context.Context, id string, failure model.Failure) error {
	if p.attempt > 0 {
		return p.finishFailure(ctx, id, failure)
	} // 异步失败需要连同下一次消息一起持久化。
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	result, err := p.db.ExecContext(ctx, `UPDATE review_tasks
        SET status = 'failed', error_code = $2, error_message = $3, updated_at = clock_timestamp()
        WHERE id = $1 AND status = 'running' AND attempts=0 AND lease_until IS NULL`, id, failure.Code, failure.Message)
	return changedOne(result, err) // completed/failed 都不能再被旧执行覆盖。
}

// changedOne 区分 SQL 失败与“SQL 成功执行但状态不允许更新”。
func changedOne(result sql.Result, err error) error {
	if err != nil {
		return database.SafeError("change state", err)
	}
	count, err := result.RowsAffected() // 不关心数据库返回的内部执行信息，只关心影响行数。
	if err != nil {
		return database.SafeError("rows affected", err)
	}
	if count != 1 {
		return model.ErrStateConflict
	} // id 不存在或状态不匹配均视为冲突。
	return nil
}

// GetByID 多次 SELECT 必须看到同一快照；否则恰好完成时可能拼出 running + report。
func (p *PostgresRepository) GetByID(ctx context.Context, id string) (model.Review, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return model.Review{}, database.SafeError("begin read", err)
	}
	defer tx.Rollback() // 只读事务也要及时结束、归还连接。
	var task model.Review
	var source, changes []byte                 // SQL NULL 扫描为 nil 字节切片。
	var errorCode, errorMessage sql.NullString // SQL NULL 不能直接 Scan 到普通 string。
	err = tx.QueryRowContext(ctx, `SELECT id, language, code, repo, commit_id, file,
        status, error_code, error_message, created_at, updated_at, github_source, changes, attempts, lease_until, next_attempt_at, COALESCE(last_error_code,''),
        writeback_status, writeback_attempts, writeback_error FROM review_tasks WHERE id = $1`, id).
		Scan(&task.ID, &task.Language, &task.Code, &task.Repo, &task.CommitID, &task.File,
			&task.Status, &errorCode, &errorMessage, &task.CreatedAt, &task.UpdatedAt, &source, &changes, &task.Attempts, &task.LeaseUntil, &task.NextAttemptAt, &task.LastErrorCode,
			&task.WritebackStatus, &task.WritebackAttempts, &task.WritebackError)
	// Scan 按 SELECT 的列顺序赋值，传 & 地址才能修改 Go 变量。
	if errors.Is(err, sql.ErrNoRows) {
		return model.Review{}, model.ErrNotFound
	}
	if err != nil {
		return model.Review{}, database.SafeError("read task", err)
	}
	if len(source) > 0 {
		if err := json.Unmarshal(source, &task.Source); err != nil {
			return model.Review{}, database.SafeError("decode source", err)
		}
	}
	if len(changes) > 0 {
		if err := json.Unmarshal(changes, &task.Changes); err != nil {
			return model.Review{}, database.SafeError("decode changes", err)
		}
	}
	task.CreatedAt, task.UpdatedAt = task.CreatedAt.UTC(), task.UpdatedAt.UTC() // 统一 API 时间展示。
	if errorCode.Valid {
		task.Error = &model.Failure{Code: errorCode.String, Message: errorMessage.String}
	}
	if err := readCalls(ctx, tx, &task); err != nil {
		return model.Review{}, err
	}
	if task.Status == model.StatusCompleted { // 只有 completed 有报告；其他状态的 result 保持 nil。
		report := model.ReviewResult{Issues: []model.Issue{}} // 零问题仍返回 []。
		var optimization []byte
		var prompt, completion, total sql.NullInt64 // 区分 SQL NULL 与真正的 0。
		err = tx.QueryRowContext(ctx, `SELECT summary, provider, model, prompt_version, latency_ms,
            prompt_tokens, completion_tokens, total_tokens, optimization FROM review_results WHERE task_id = $1`, id).
			Scan(&report.Summary, &report.Metadata.Provider, &report.Metadata.Model, &report.Metadata.PromptVersion,
				&report.Metadata.LatencyMS, &prompt, &completion, &total, &optimization)
		if err != nil {
			return model.Review{}, database.SafeError("read report", err)
		} // completed 缺报告是内部一致性故障。
		if len(optimization) > 0 {
			if err := json.Unmarshal(optimization, &report.Metadata.Optimization); err != nil {
				return model.Review{}, database.SafeError("decode optimization", err)
			}
		}
		if prompt.Valid && completion.Valid && total.Valid {
			report.Metadata.Usage = &model.TokenUsage{PromptTokens: int(prompt.Int64), CompletionTokens: int(completion.Int64), TotalTokens: int(total.Int64)}
		}
		rows, err := tx.QueryContext(ctx, `SELECT severity, line, message, suggestion, file FROM review_issues
            WHERE task_id = $1 ORDER BY position`, id)
		if err != nil {
			return model.Review{}, database.SafeError("read issues", err)
		}
		defer rows.Close() // 提前 return 时也会释放结果集。
		for rows.Next() {  // Next 移动到下一行，Scan 读取当前行。
			var issue model.Issue
			if err := rows.Scan(&issue.Severity, &issue.Line, &issue.Message, &issue.Suggestion, &issue.File); err != nil {
				return model.Review{}, database.SafeError("scan issue", err)
			}
			report.Issues = append(report.Issues, issue) // 扩展 Go 切片，还原原报告数组。
		}
		if err := rows.Err(); err != nil {
			return model.Review{}, database.SafeError("iterate issues", err)
		} // Next=false 也可能是中途失败。
		if err := rows.Close(); err != nil {
			return model.Review{}, database.SafeError("close issues", err)
		}
		task.Result = &report // 将完整报告挂到任务视图。
	}
	if err := tx.Commit(); err != nil {
		return model.Review{}, database.SafeError("finish read", err)
	}
	return task, nil
}

// List 使用一条 SQL 获取摘要，无 N+1 详情查询；两种固定 SQL 形状都可利用相应索引。
func (p *PostgresRepository) List(ctx context.Context, options model.ListOptions) (model.ReviewPage, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	query := `SELECT t.id, t.language, t.repo, t.commit_id, t.file, t.status,
        r.summary, t.error_code, t.error_message, t.created_at, t.updated_at
        FROM review_tasks t LEFT JOIN review_results r ON r.task_id = t.id`
	args := []any{options.Limit + 1, options.Offset} // 多取一项只为判断 has_more。
	if options.Status != "" {
		query += ` WHERE t.status = $3` // 只拼接程序常量，用户值始终放 args。
		args = append(args, options.Status)
	}
	query += ` ORDER BY t.created_at DESC, t.id DESC LIMIT $1 OFFSET $2`
	rows, err := p.db.QueryContext(ctx, query, args...) // ... 把切片展开成可变数量的实参。
	if err != nil {
		return model.ReviewPage{}, database.SafeError("list reviews", err)
	}
	defer rows.Close()
	page := model.ReviewPage{Items: []model.ReviewSummary{}, Limit: options.Limit, Offset: options.Offset}
	for rows.Next() {
		var item model.ReviewSummary
		var summary, errorCode, errorMessage sql.NullString
		if err := rows.Scan(&item.ID, &item.Language, &item.Repo, &item.CommitID, &item.File, &item.Status,
			&summary, &errorCode, &errorMessage, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return model.ReviewPage{}, database.SafeError("scan list", err)
		}
		item.CreatedAt, item.UpdatedAt = item.CreatedAt.UTC(), item.UpdatedAt.UTC()
		if summary.Valid {
			item.Summary = &summary.String
		} // NULL → nil → JSON null。
		if errorCode.Valid {
			item.Error = &model.Failure{Code: errorCode.String, Message: errorMessage.String}
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return model.ReviewPage{}, database.SafeError("iterate list", err)
	}
	if len(page.Items) > options.Limit {
		page.HasMore = true
		page.Items = page.Items[:options.Limit] // 额外那项不返回给用户。
	}
	return page, nil
}
