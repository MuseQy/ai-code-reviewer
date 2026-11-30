package model

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// TaskMessage 只带版本和任务 ID；Worker 根据 ID 从数据库恢复完整来源/输入。
type TaskMessage struct {
	Version int    `json:"version"` // 协议版本；不支持的版本进入死信，不猜测其含义。
	TaskID  string `json:"task_id"` // review- 加 32 个十六进制字符。
}

var taskIDPattern = regexp.MustCompile(`^review-[0-9a-f]{32}$`)

func ParseTaskMessage(raw []byte) (TaskMessage, error) {
	var message TaskMessage
	if len(raw) > 1024 {
		return message, fmt.Errorf("task message exceeds 1 KiB")
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return message, fmt.Errorf("invalid task JSON")
	}
	if message.Version != 1 || !taskIDPattern.MatchString(message.TaskID) {
		return message, fmt.Errorf("unsupported message version or invalid task ID")
	}
	return message, nil // 允许未来增添可选字段；已有字段的含义不变。
}
