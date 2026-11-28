package tokenreview

import (
	"fmt"
	"path"
	"strings"

	"ai-code-reviewer/internal/model"
)

const RoutingPolicyVersion = "risk-route-v1"

// DefaultSensitivePaths 默认视为高风险的路径关键词（按路径段或文件名子串匹配，宁可误升、绝不误降）。
var DefaultSensitivePaths = []string{
	"auth", "security", "payment", "billing", "migrations",
	"middleware", "crypto", "token", "permission", "rbac", "session",
}

// RoutingPolicy 控制“简单代码走普通模型、复杂/高危代码走旗舰模型”的确定性策略。
type RoutingPolicy struct {
	Enabled           bool
	MaxCheapFiles     int      // 过滤后文件数超过此阈值则直达旗舰。
	MaxCheapLines     int      // 过滤后变更行数（或手动代码行数）超过此阈值则直达旗舰。
	SensitivePaths    []string // 命中任一路径关键词即直达旗舰。
	EscalateOnInvalid bool     // 普通模型输出不合规（ErrInvalidResult）时自动升级旗舰。
	EscalateOnHigh    bool     // 普通模型报出 high 严重度问题时自动升级旗舰复审。
}

func DefaultRoutingPolicy() RoutingPolicy {
	return RoutingPolicy{
		Enabled:           false,
		MaxCheapFiles:     2,
		MaxCheapLines:     80,
		SensitivePaths:    append([]string(nil), DefaultSensitivePaths...),
		EscalateOnInvalid: true,
		EscalateOnHigh:    false,
	}
}

func (p RoutingPolicy) Validate() error {
	if !p.Enabled {
		return nil
	}
	if p.MaxCheapFiles < 1 || p.MaxCheapFiles > 50 {
		return fmt.Errorf("invalid routing policy: max cheap files must be 1..50")
	}
	if p.MaxCheapLines < 1 || p.MaxCheapLines > 10000 {
		return fmt.Errorf("invalid routing policy: max cheap lines must be 1..10000")
	}
	return nil
}

type riskPattern struct {
	label  string
	needle string
	nocase bool
}

var highRiskPatterns = []riskPattern{
	{label: "concurrency:go_func", needle: "go func"},
	{label: "concurrency:mutex", needle: "sync.Mutex"},
	{label: "concurrency:rwmutex", needle: "sync.RWMutex"},
	{label: "concurrency:waitgroup", needle: "sync.WaitGroup"},
	{label: "concurrency:atomic", needle: "atomic."},
	{label: "concurrency:chan", needle: "make(chan"},
	{label: "concurrency:synchronized", needle: "synchronized"},
	{label: "concurrency:pthread", needle: "pthread_"},
	{label: "db:transaction", needle: "BeginTx"},
	{label: "db:ddl_drop", needle: "DROP TABLE", nocase: true},
	{label: "db:ddl_alter", needle: "ALTER TABLE", nocase: true},
	{label: "security:crypto", needle: "crypto/"},
	{label: "security:hmac", needle: "hmac."},
	{label: "security:tls_insecure", needle: "InsecureSkipVerify"},
	{label: "security:jwt", needle: "jwt", nocase: true},
	{label: "security:bcrypt", needle: "bcrypt", nocase: true},
	{label: "security:exec", needle: "exec.Command"},
	{label: "security:eval", needle: "eval("},
	{label: "unsafe:pointer", needle: "unsafe.Pointer"},
	{label: "unsafe:reflect", needle: "reflect."},
	{label: "api:interface", needle: "interface {"},
}

// Classify 根据过滤后的待审代码做出确定性分级决策（纯计算、不联网、不修改输入）。
func Classify(policy RoutingPolicy, input model.ReviewInput, cheapModel, flagshipModel string) model.RoutingDecision {
	decision := model.RoutingDecision{
		Enabled:       policy.Enabled,
		PolicyVersion: RoutingPolicyVersion,
		InitialTier:   model.ModelTierCheap,
		FinalTier:     model.ModelTierCheap,
		Reasons:       []string{},
		CheapModel:    cheapModel,
		FlagshipModel: flagshipModel,
	}
	if !policy.Enabled {
		return decision
	}
	reasons := []string{}
	seenReason := map[string]bool{}
	addReason := func(r string) {
		if r == "" || seenReason[r] {
			return
		}
		seenReason[r] = true
		reasons = append(reasons, r)
	}

	if input.Changes != nil {
		files := input.Changes.Files
		if len(files) > policy.MaxCheapFiles {
			addReason(fmt.Sprintf("file_count:%d>%d", len(files), policy.MaxCheapFiles))
		}
		totalChanged := 0
		allTests := len(files) > 0
		for _, f := range files {
			if kw := matchSensitivePath(f.Path, policy.SensitivePaths); kw != "" {
				addReason("sensitive_path:" + f.Path)
			}
			isTest := isTestPath(f.Path)
			if !isTest {
				allTests = false
			}
			changed, addedText := extractPatchStats(f.Patch)
			totalChanged += changed
			if !isTest {
				for _, hit := range matchRiskPatterns(addedText) {
					addReason(hit)
				}
			}
		}
		if totalChanged > policy.MaxCheapLines {
			addReason(fmt.Sprintf("changed_lines:%d>%d", totalChanged, policy.MaxCheapLines))
		}
		if len(reasons) > 0 {
			decision.InitialTier = model.ModelTierFlagship
			decision.FinalTier = model.ModelTierFlagship
			decision.Reasons = reasons
			return decision
		}
		if allTests {
			decision.Reasons = []string{"test_only_change"}
		} else {
			decision.Reasons = []string{"simple_change"}
		}
		return decision
	}

	// 手动粘贴代码模式
	if input.File != "" {
		if kw := matchSensitivePath(input.File, policy.SensitivePaths); kw != "" {
			addReason("sensitive_path:" + input.File)
		}
	}
	code := strings.ReplaceAll(input.Code, "\r\n", "\n")
	lines := strings.Count(code, "\n") + 1
	if strings.TrimSpace(code) == "" {
		lines = 0
	}
	if lines > policy.MaxCheapLines {
		addReason(fmt.Sprintf("code_lines:%d>%d", lines, policy.MaxCheapLines))
	}
	if !isTestPath(input.File) {
		for _, hit := range matchRiskPatterns(code) {
			addReason(hit)
		}
	}
	if len(reasons) > 0 {
		decision.InitialTier = model.ModelTierFlagship
		decision.FinalTier = model.ModelTierFlagship
		decision.Reasons = reasons
		return decision
	}
	if isTestPath(input.File) {
		decision.Reasons = []string{"test_only_change"}
	} else {
		decision.Reasons = []string{"simple_change"}
	}
	return decision
}

func matchSensitivePath(filePath string, keywords []string) string {
	normalized := strings.ToLower(strings.ReplaceAll(filePath, "\\", "/"))
	if strings.HasSuffix(normalized, ".sql") {
		return "sql"
	}
	parts := strings.Split(normalized, "/")
	for _, kw := range keywords {
		kw = strings.ToLower(strings.TrimSpace(kw))
		if kw == "" {
			continue
		}
		for _, seg := range parts {
			if seg == kw || strings.Contains(seg, kw) {
				return kw
			}
		}
	}
	return ""
}

func isTestPath(filePath string) bool {
	if filePath == "" {
		return false
	}
	base := strings.ToLower(path.Base(strings.ReplaceAll(filePath, "\\", "/")))
	return strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".spec.js") ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".spec.ts") ||
		strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")
}

func extractPatchStats(patch string) (changedLines int, addedContent string) {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "@@") || line == `\ No newline at end of file` {
			continue
		}
		switch line[0] {
		case '+':
			changedLines++
			b.WriteString(line[1:])
			b.WriteByte('\n')
		case '-':
			changedLines++
		}
	}
	return changedLines, b.String()
}

func matchRiskPatterns(text string) []string {
	if text == "" {
		return nil
	}
	lower := strings.ToLower(text)
	var hits []string
	for _, p := range highRiskPatterns {
		matched := false
		if p.nocase {
			matched = strings.Contains(lower, strings.ToLower(p.needle))
		} else {
			matched = strings.Contains(text, p.needle)
		}
		if matched {
			hits = append(hits, p.label)
		}
	}
	return hits
}
