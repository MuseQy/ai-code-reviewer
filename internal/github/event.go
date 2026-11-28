// Package github 负责 GitHub 的协议翻译；它不执行代码、不写数据库、不调用模型。
package github

import (
	"encoding/json" // Webhook 原始 JSON 解码为需要的少量字段。
	"fmt"           // 返回固定的字段校验说明。
	"strings"       // 识别分支 ref、全零 SHA 和仓库大小写。
	"unicode/utf8"  // 在解码前拒绝无效 UTF-8 字节。

	"ai-code-reviewer/internal/model"
)

// eventPayload 故意不列出 GitHub 所有字段；未来新增不相关字段不会使接收器失效。
type eventPayload struct {
	Action     string `json:"action"`
	Ref        string `json:"ref"`
	Before     string `json:"before"`
	After      string `json:"after"`
	Created    bool   `json:"created"`
	Deleted    bool   `json:"deleted"`
	Forced     bool   `json:"forced"`
	Number     int    `json:"number"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	PullRequest struct {
		Draft bool `json:"draft"`
		Base  struct {
			SHA string `json:"sha"`
		} `json:"base"`
		Head struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
}

// Parse 返回 source 或非空的忽略原因。调用前必须先验签，不能信任客户端的事件头。
// allowed 来自服务器配置，比较 owner/repo 时不区分大小写；不访问 payload 中的 URL。
func Parse(event, delivery string, raw []byte, allowed []string) (*model.GitHubSource, string, error) {
	var payload *eventPayload // 指针让 JSON null 与对象分开；null 不是有效事件。
	if !utf8.Valid(raw) {
		return nil, "", badEvent()
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return nil, "", badEvent() // Unmarshal 拒绝两个 JSON 对象；未知字段则按协议兼容地忽略。
	}
	if delivery == "" || len(delivery) > 128 || event == "" || len(event) > 64 {
		return nil, "", badEvent()
	}
	if event == "ping" {
		return nil, "ping", nil
	} // GitHub 保存 Webhook 时的连通性探测，不创建任务。
	if event != "push" && event != "pull_request" {
		return nil, "unsupported_event", nil
	}
	if !model.ValidRepo(payload.Repository.FullName) {
		return nil, "", badEvent()
	}
	permitted := false
	for _, repo := range allowed {
		if strings.EqualFold(repo, payload.Repository.FullName) {
			permitted = true
			break
		}
	}
	if !permitted {
		return nil, "", fmt.Errorf("%w: 仓库不在 GITHUB_ALLOWED_REPOS 中", model.ErrInvalidInput)
	}
	source := &model.GitHubSource{DeliveryID: delivery, Event: event, Repo: payload.Repository.FullName}
	if event == "push" {
		switch {
		case payload.Deleted || payload.After == strings.Repeat("0", 40):
			return nil, "branch_deleted", nil
		case !strings.HasPrefix(payload.Ref, "refs/heads/"):
			return nil, "not_a_branch", nil
		case payload.Created || payload.Before == strings.Repeat("0", 40):
			return nil, "branch_created_no_base", nil
		case payload.Forced:
			return nil, "force_push_not_supported", nil
		}
		source.BaseSHA, source.HeadSHA, source.Ref = payload.Before, payload.After, payload.Ref
	} else {
		switch payload.Action {
		case "opened", "reopened", "synchronize", "ready_for_review": // 仅这些操作引起新审查。
		default:
			return nil, "unsupported_action", nil
		}
		if payload.PullRequest.Draft {
			return nil, "draft_pr", nil
		}
		source.BaseSHA, source.HeadSHA = payload.PullRequest.Base.SHA, payload.PullRequest.Head.SHA
		source.Ref, source.Action, source.PRNumber = payload.PullRequest.Head.Ref, payload.Action, payload.Number
	}
	if err := source.Validate(); err != nil {
		return nil, "", err
	}
	if source.BaseSHA == source.HeadSHA {
		return nil, "unchanged_commits", nil
	}
	return source, "", nil // 值已经规范化，之后不再依赖原始 HTTP 请求体。
}

func badEvent() error {
	return fmt.Errorf("%w: Webhook 必须包含合法的事件头与单个 JSON 对象", model.ErrInvalidInput)
}
