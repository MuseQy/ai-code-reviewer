package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ai-code-reviewer/internal/model"
)

const MaxDiffBytes = 64 * 1024      // 全部待审查 patch 的 UTF-8 字节上限，不是 Token 上限。
const MaxFiles = 50                 // 单次变更审查的文件上限；超限整次失败，不静默截断。
const maxAPIBytes = 2 * 1024 * 1024 // 包括 commits 等 API 元数据的外层响应限制。
const maxDrainBytes = 8 * 1024      // 非 200 响应体排空上限，确保 Keep-Alive 连接可复用。
const APIVersion = "2026-03-10"     // 显式版本，避免跟随隐式默认；升级时复跑协议测试。

type Client struct {
	baseURL        string       // 仅来自启动配置，不能来自 Webhook 的 compare_url/diff_url。
	token          string       // 只发到配置根地址的 Authorization；公开仓库可不提供。
	http           *http.Client // 复用连接池；拒绝重定向防止转发凭证。
	MaxSourceFiles int          // 单次固定提交预加载 Go 文件上限；<=0 时默认 48，最大 64。
}

func NewClient(baseURL, token string, timeout time.Duration) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || timeout <= 0 {
		return nil, fmt.Errorf("GITHUB_API_URL 或超时不合法")
	}
	ip := net.ParseIP(u.Hostname())
	local := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, fmt.Errorf("GitHub API 必须为 HTTPS；仅 loopback 测试允许 HTTP")
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// compareResponse 只保存必要字段；commits 分页不影响第一页中的 files 列表。
type compareResponse struct {
	Base struct {
		SHA string `json:"sha"`
	} `json:"base_commit"`
	MergeBase struct {
		SHA string `json:"sha"`
	} `json:"merge_base_commit"`
	Files *[]struct {
		Filename  string `json:"filename"`
		Previous  string `json:"previous_filename"`
		Status    string `json:"status"`
		Patch     string `json:"patch"`
		Additions int    `json:"additions"`
		Deletions int    `json:"deletions"`
	} `json:"files"` // 指针区分缺失/null 与确实没有变化的 []。
}

// Fetch 把固定提交变成统一快照。push 仅支持祖先→后代；PR 明确从 merge-base 比到 head。
func (c *Client) Fetch(ctx context.Context, source model.GitHubSource) (model.ChangeSet, error) {
	if err := source.Validate(); err != nil {
		return model.ChangeSet{}, err
	}
	comparison, err := c.compare(ctx, source.Repo, source.BaseSHA, source.HeadSHA)
	if err != nil {
		return model.ChangeSet{}, err
	}
	merge := comparison.MergeBase.SHA // 即使 API 比较语义有差异，下面也显式固定 PR 真正起点。
	if source.Event == "push" && merge != source.BaseSHA {
		return model.ChangeSet{}, fmt.Errorf("%w: 不支持非祖先 push 比较", model.ErrDiffLimit)
	}
	if source.Event == "pull_request" && merge != source.BaseSHA {
		comparison, err = c.compare(ctx, source.Repo, merge, source.HeadSHA) // 分支分叉时审共同祖先→PR head。
		if err != nil {
			return model.ChangeSet{}, err
		}
		if comparison.MergeBase.SHA != merge {
			return model.ChangeSet{}, model.ErrGitHub
		}
	}
	if len(*comparison.Files) >= 300 {
		return model.ChangeSet{}, model.ErrDiffLimit
	} // GitHub 最多给 300；恰好 300 也保守拒绝。
	changes := model.ChangeSet{MergeBaseSHA: merge, Files: []model.ChangedFile{}, Skipped: []model.SkippedFile{}}
	total := 0
	seen := map[string]bool{} // 防止异常响应含同名文件，造成定位歧义。
	for _, file := range *comparison.Files {
		if !validPath(file.Filename) || (file.Previous != "" && !validPath(file.Previous)) || seen[file.Filename] {
			return model.ChangeSet{}, model.ErrGitHub
		}
		seen[file.Filename] = true
		reason := ""
		switch {
		case file.Status == "removed":
			reason = "removed"
		case file.Patch == "":
			reason = "patch_unavailable" // 可能是二进制、重命名或 API 没提供，不能猜测为已审查。
		}
		if reason != "" {
			changes.Skipped = append(changes.Skipped, model.SkippedFile{Path: file.Filename, Reason: reason})
			continue
		}
		total += len(file.Patch)
		if total > MaxDiffBytes {
			return model.ChangeSet{}, model.ErrDiffLimit
		}
		if !utf8.ValidString(file.Patch) || strings.ContainsRune(file.Patch, '\x00') {
			return model.ChangeSet{}, model.ErrGitHub
		}
		added, removed, err := ParsePatch(file.Patch)
		if err != nil {
			return model.ChangeSet{}, err
		}
		if len(added) != file.Additions || removed != file.Deletions {
			return model.ChangeSet{}, invalidPatch()
		} // 还能检测整个 hunk 被遗漏。
		if len(added) == 0 {
			changes.Skipped = append(changes.Skipped, model.SkippedFile{Path: file.Filename, Reason: "no_added_lines"})
			continue
		}
		changes.Files = append(changes.Files, model.ChangedFile{Path: file.Filename, PreviousPath: file.Previous, Status: file.Status, Patch: file.Patch, AddedLines: added})
		if len(changes.Files) > MaxFiles {
			return model.ChangeSet{}, model.ErrDiffLimit
		}
	}
	return changes, nil
}

func (c *Client) compare(ctx context.Context, repo, base, head string) (compareResponse, error) {
	var result compareResponse
	// 路径各部分先经过 Validate；不使用任何 payload URL。per_page=1 减少无用的提交列表。
	endpoint := c.baseURL + "/repos/" + repo + "/compare/" + base + "..." + head + "?per_page=1&page=1"
	if err := c.getJSON(ctx, endpoint, &result); err != nil {
		return result, err
	}
	if result.Files == nil || result.Base.SHA != base {
		return result, model.ErrGitHub
	}
	probe := model.GitHubSource{DeliveryID: "check", Event: "push", Repo: repo, Ref: "refs/heads/check", BaseSHA: result.MergeBase.SHA, HeadSHA: head}
	if probe.Validate() != nil {
		return result, model.ErrGitHub
	} // 不允许上游提供任意路径作为下一次 compare 起点。
	return result, nil
}

func (c *Client) getJSON(ctx context.Context, endpoint string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return model.ErrGitHub
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", APIVersion)
	req.Header.Set("User-Agent", "ai-code-reviewer")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	response, err := c.http.Do(req)
	if err != nil {
		return githubTransportError(ctx, err)
	}
	defer response.Body.Close()
	if response.StatusCode == 429 || (response.StatusCode == 403 && (response.Header.Get("X-RateLimit-Remaining") == "0" || response.Header.Get("Retry-After") != "")) {
		drainBody(response.Body)
		return model.ErrGitHubBusy
	}
	if response.StatusCode != http.StatusOK {
		drainBody(response.Body)
		return fmt.Errorf("%w: 上游 HTTP %d", model.ErrGitHub, response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxAPIBytes+1))
	if err != nil {
		return githubTransportError(ctx, err)
	}
	if len(raw) > maxAPIBytes {
		return model.ErrDiffLimit
	}
	if !utf8.Valid(raw) || json.Unmarshal(raw, dest) != nil {
		return model.ErrGitHub
	}
	return nil
}

func validPath(path string) bool {
	return path != "" && len(path) <= 512 && utf8.ValidString(path) && !strings.ContainsRune(path, '\x00')
}

func githubTransportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return context.DeadlineExceeded
	}
	return model.ErrGitHub // 不泄露 URL、令牌、网络内部信息或上游响应体。
}

func drainBody(r io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r, maxDrainBytes))
}

type prReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

type prReviewRequest struct {
	CommitID string            `json:"commit_id"`
	Event    string            `json:"event"`
	Body     string            `json:"body"`
	Comments []prReviewComment `json:"comments,omitempty"`
}

// ReviewMarker 生成稳定去重标记，嵌入评论末尾以便重试恢复时跳过已发送的报告。
func ReviewMarker(taskID, headSHA string) string {
	if strings.TrimSpace(taskID) == "" || !objectID.MatchString(headSHA) {
		return ""
	}
	return fmt.Sprintf("<!-- ai-code-reviewer:task=%s:head=%s -->", taskID, headSHA)
}

// CheckPRHead 读取 PR 当前最新 head SHA，避免较慢的旧提交审查在 PR 更新后覆盖或污染新版本讨论。
func (c *Client) CheckPRHead(ctx context.Context, source model.GitHubSource) (string, error) {
	if err := source.Validate(); err != nil {
		return "", err
	}
	if source.Event != "pull_request" || source.PRNumber < 1 {
		return "", nil
	}
	var pr struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	endpoint := c.baseURL + "/repos/" + source.Repo + "/pulls/" + strconv.Itoa(source.PRNumber)
	if err := c.getJSON(ctx, endpoint, &pr); err != nil {
		return "", err
	}
	if !objectID.MatchString(pr.Head.SHA) {
		return "", model.ErrGitHub
	}
	return pr.Head.SHA, nil
}

const maxMarkerPages = 10

func (c *Client) hasMarkerInPagedList(ctx context.Context, baseEndpoint, marker string) (bool, error) {
	for page := 1; page <= maxMarkerPages; page++ {
		var items []struct {
			Body string `json:"body"`
		}
		endpoint := fmt.Sprintf("%s?per_page=100&page=%d", baseEndpoint, page)
		if err := c.getJSON(ctx, endpoint, &items); err != nil {
			return false, err
		}
		for _, item := range items {
			if strings.Contains(item.Body, marker) {
				return true, nil
			}
		}
		if len(items) < 100 {
			return false, nil
		}
	}
	return false, nil
}

// HasPostedReviewMarker 检查同一 PR 的既有 Review 或 Issue 评论中是否已存在本任务的去重标记（支持有界分页）。
func (c *Client) HasPostedReviewMarker(ctx context.Context, source model.GitHubSource, marker string) (bool, error) {
	if marker == "" || source.Event != "pull_request" || source.PRNumber < 1 {
		return false, nil
	}
	reviewsBase := c.baseURL + "/repos/" + source.Repo + "/pulls/" + strconv.Itoa(source.PRNumber) + "/reviews"
	found, err := c.hasMarkerInPagedList(ctx, reviewsBase, marker)
	if err != nil || found {
		return found, err
	}
	commentsBase := c.baseURL + "/repos/" + source.Repo + "/issues/" + strconv.Itoa(source.PRNumber) + "/comments"
	return c.hasMarkerInPagedList(ctx, commentsBase, marker)
}

// PostPRReviewForTask 在回写前校验 PR 最新 head SHA 并执行去重检测，确保不发布过期或重复评论。
func (c *Client) PostPRReviewForTask(ctx context.Context, taskID string, source model.GitHubSource, result model.ReviewResult) error {
	if err := source.Validate(); err != nil {
		return err
	}
	if source.Event != "pull_request" || source.PRNumber < 1 {
		return nil
	}
	currentHead, err := c.CheckPRHead(ctx, source)
	if err != nil {
		return err
	}
	if currentHead != source.HeadSHA {
		return model.ErrPRHeadStale
	}
	marker := ReviewMarker(taskID, source.HeadSHA)
	if marker != "" {
		exists, err := c.HasPostedReviewMarker(ctx, source, marker)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
	}
	return c.postPRReviewWithMarker(ctx, source, result, marker, true)
}

// PostPRReview 将通过行号校验的审查报告回写到 GitHub Pull Request：
// 优先调用 Pull Request Reviews API（按文件和行号挂行内评论）；若因 diff 位置边界返回 422，自动降级为 PR 汇总评论。
func (c *Client) PostPRReview(ctx context.Context, source model.GitHubSource, result model.ReviewResult) error {
	return c.postPRReviewWithMarker(ctx, source, result, "", false)
}

func (c *Client) postPRReviewWithMarker(ctx context.Context, source model.GitHubSource, result model.ReviewResult, marker string, verifyHeadOnFallback bool) error {
	if err := source.Validate(); err != nil {
		return err
	}
	if source.Event != "pull_request" || source.PRNumber < 1 {
		return nil
	}
	comments := make([]prReviewComment, 0, len(result.Issues))
	for _, issue := range result.Issues {
		if issue.File == "" || issue.Line < 1 {
			continue
		}
		comments = append(comments, prReviewComment{
			Path: issue.File,
			Line: issue.Line,
			Side: "RIGHT",
			Body: fmt.Sprintf("**[%s]** %s\n\n**建议**：%s", strings.ToUpper(issue.Severity), issue.Message, issue.Suggestion),
		})
	}
	summaryBody := formatPRSummary(result, false, marker)
	reviewPayload := prReviewRequest{
		CommitID: source.HeadSHA,
		Event:    "COMMENT",
		Body:     summaryBody,
		Comments: comments,
	}
	endpoint := c.baseURL + "/repos/" + source.Repo + "/pulls/" + strconv.Itoa(source.PRNumber) + "/reviews"
	status, err := c.postJSON(ctx, endpoint, reviewPayload)
	if err == nil {
		return nil
	}
	if status == http.StatusUnprocessableEntity {
		if verifyHeadOnFallback {
			// 422 可能由 PR 刚刚推进到新提交引起；降级发不绑定 commit_id 的汇总评论前再次确认最新 head。
			currentHead, checkErr := c.CheckPRHead(ctx, source)
			if checkErr != nil {
				return checkErr
			}
			if currentHead != source.HeadSHA {
				return model.ErrPRHeadStale
			}
		}
		// 行内评论遇到 GitHub diff 位置校验失败（422）时，优雅降级为普通 PR Issue Comment，确保报告不丢失。
		fallbackEndpoint := c.baseURL + "/repos/" + source.Repo + "/issues/" + strconv.Itoa(source.PRNumber) + "/comments"
		_, fallbackErr := c.postJSON(ctx, fallbackEndpoint, map[string]string{"body": formatPRSummary(result, true, marker)})
		return fallbackErr
	}
	return err
}

func (c *Client) postJSON(ctx context.Context, endpoint string, payload any) (int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("%w: encode payload", model.ErrGitHub)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, model.ErrGitHub
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", APIVersion)
	req.Header.Set("User-Agent", "ai-code-reviewer")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, githubTransportError(ctx, err)
	}
	defer resp.Body.Close()
	drainBody(resp.Body)
	if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && (resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "")) {
		return resp.StatusCode, model.ErrGitHubBusy
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%w: 上游 HTTP %d", model.ErrGitHub, resp.StatusCode)
	}
	return resp.StatusCode, nil
}

func formatPRSummary(result model.ReviewResult, includeIssues bool, marker string) string {
	var b strings.Builder
	b.WriteString("## AI Code Review\n\n")
	b.WriteString(result.Summary)
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "- Model: `%s` (`%s`)\n- Issues found: **%d**\n", result.Metadata.Model, result.Metadata.Provider, len(result.Issues))
	if includeIssues && len(result.Issues) > 0 {
		b.WriteString("\n### Detailed Findings\n")
		for _, issue := range result.Issues {
			loc := fmt.Sprintf("L%d", issue.Line)
			if issue.File != "" {
				loc = fmt.Sprintf("`%s:%d`", issue.File, issue.Line)
			}
			fmt.Fprintf(&b, "- **[%s]** %s — %s（建议：%s）\n", strings.ToUpper(issue.Severity), loc, issue.Message, issue.Suggestion)
		}
	}
	if marker != "" {
		b.WriteString("\n")
		b.WriteString(marker)
		b.WriteString("\n")
	}
	return b.String()
}
