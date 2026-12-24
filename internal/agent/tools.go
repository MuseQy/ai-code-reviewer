package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
)

const maxToolResultBytes = 4096

// 模型只能提供数据参数。仓库、SHA、PR 编号、数据库连接均由 Worker 绑定。
type Tools struct {
	Changes *model.ChangeSet
	Index   func(context.Context) (*repocontext.Index, bool, string)
	History func(context.Context) (*model.PreviousReview, error)
}

type Definition struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}
type Function struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Parameters  Parameters `json:"parameters"`
}
type Parameters struct {
	Type       string              `json:"type"`
	Properties map[string]property `json:"properties"`
	Required   []string            `json:"required"`
	Additional bool                `json:"additionalProperties"`
}
type property struct {
	Type      string `json:"type"`
	MaxLength int    `json:"maxLength,omitempty"`
	Minimum   int    `json:"minimum,omitempty"`
	Maximum   int    `json:"maximum,omitempty"`
}

func define(name, description string, required []string, keys ...string) Definition {
	p := Parameters{Type: "object", Required: required, Properties: map[string]property{}}
	for _, key := range keys {
		switch key {
		case "start_line":
			p.Properties[key] = property{Type: "integer", Minimum: 1}
		case "max_lines":
			p.Properties[key] = property{Type: "integer", Minimum: 1, Maximum: 40}
		case "path":
			p.Properties[key] = property{Type: "string", MaxLength: 512}
		default:
			p.Properties[key] = property{Type: "string", MaxLength: 128}
		}
	}
	return Definition{Type: "function", Function: Function{name, description, p}}
}

var Definitions = []Definition{
	define("get_file", "读取当前提交的 Go 文件（含按需读取未预加载文件），从 start_line（默认 1）起最多 max_lines（默认 40）行。", []string{"path"}, "path", "start_line", "max_lines"),
	define("get_function", "按 Go 函数名或 Type.Method 查定义；不确定定义所在文件时请省略 path。", []string{"symbol"}, "symbol", "path"),
	define("get_symbol", "按 Go 符号名查函数、结构体、接口、类型、常量或变量定义；不确定定义所在文件时请省略 path。", []string{"symbol"}, "symbol", "path"),
	define("find_references", "按 Go 符号查 AST 引用候选；path 仅在确定定义文件时传入，否则省略。", []string{"symbol"}, "symbol", "path"),
	define("search_code", "在当前提交的 Go 索引中逐行搜索区分大小写的字面量；不确定文件时省略 path。", []string{"query"}, "query", "path"),
	define("get_diff", "省略 path 可列出经过过滤的 PR 文件，指定 path 可读该文件的 patch。start_line 为结果列表或 patch 的行序号，从 1 开始，可选 max_lines（1..40）。", []string{}, "path", "start_line", "max_lines"),
	define("get_review_history", "获取同仓库同 PR 早前不同提交最近一次已完成审查的总结。", []string{}),
}

type arguments struct {
	Path     string `json:"path"`
	Symbol   string `json:"symbol"`
	Query    string `json:"query"`
	Start    int    `json:"start_line"`
	MaxLines int    `json:"max_lines"`
}

func parseArgs(name, raw string, p Parameters) (arguments, bool) {
	a := arguments{Start: 1, MaxLines: 40}
	if strings.TrimSpace(raw) == "" && len(p.Required) == 0 {
		raw = "{}"
	}
	var fields map[string]json.RawMessage
	if len(raw) > 2048 || json.Unmarshal([]byte(raw), &fields) != nil || fields == nil {
		return a, false
	}
	for _, k := range p.Required {
		if fields[k] == nil {
			return a, false
		}
	}
	for k, v := range fields {
		prop, ok := p.Properties[k]
		if !ok || string(v) == "null" {
			return a, false
		}
		if prop.Type == "string" {
			var s string
			if json.Unmarshal(v, &s) != nil || strings.TrimSpace(s) == "" || len(s) > prop.MaxLength {
				return a, false
			}
			allowTab := name == "search_code" && k == "query"
			if strings.IndexFunc(s, func(r rune) bool {
				return unicode.IsControl(r) && !(allowTab && r == '\t')
			}) >= 0 {
				return a, false
			}
		}
	}
	if json.Unmarshal([]byte(raw), &a) != nil || a.Start < 1 || a.Start > 1_000_000 || a.MaxLines < 1 || a.MaxLines > 40 {
		return a, false
	}
	if a.Path != "" {
		if strings.ContainsAny(a.Path, "\\:") {
			return a, false
		}
		for _, part := range strings.Split(a.Path, "/") {
			if part == "" || part == "." || part == ".." {
				return a, false
			}
		}
	}
	return a, true
}

type toolResult struct {
	Status  string                `json:"status"`
	Partial bool                  `json:"partial,omitempty"`
	Hits    []repocontext.Hit     `json:"hits,omitempty"`
	History *model.PreviousReview `json:"history,omitempty"`
}

func marshalCompact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func trimUTF8(s string, target int) string {
	if target <= 0 {
		return ""
	}
	if target >= len(s) {
		return s
	}
	cut := target
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// fitToolResult 按最终 JSON 编码体积自适应裁剪文本，避免因转义膨胀把合法查询整段打成 too_large。
func fitToolResult(res *toolResult) ([]byte, bool) {
	for step := 0; step < 16; step++ {
		data, err := marshalCompact(res)
		if err != nil {
			return nil, false
		}
		if len(data) <= maxToolResultBytes {
			return data, true
		}
		excess := len(data) - maxToolResultBytes
		trimmed := false
		if len(res.Hits) > 0 {
			longest := -1
			for i := range res.Hits {
				if len(res.Hits[i].Text) > 0 && (longest < 0 || len(res.Hits[i].Text) > len(res.Hits[longest].Text)) {
					longest = i
				}
			}
			if longest >= 0 {
				h := &res.Hits[longest]
				shrink := max(excess/2+32, len(h.Text)/4)
				if shrink < 64 {
					shrink = 64
				}
				nextLen := len(h.Text) - shrink
				if nextLen < 0 {
					nextLen = 0
				}
				h.Text = trimUTF8(h.Text, nextLen)
				h.Truncated = true
				if h.Line > 0 {
					if lines := strings.Count(h.Text, "\n"); lines > 0 {
						h.NextLine = h.Line + lines
					} else if h.NextLine > 0 {
						h.NextLine = h.Line + 1
					}
				}
				trimmed = true
			} else if len(res.Hits) > 1 {
				res.Hits = res.Hits[:len(res.Hits)-1]
				trimmed = true
			}
		} else if res.History != nil && len(res.History.Summary) > 0 {
			shrink := max(excess/2+32, len(res.History.Summary)/4)
			nextLen := len(res.History.Summary) - shrink
			if nextLen < 0 {
				nextLen = 0
			}
			h := *res.History
			h.Summary = trimUTF8(h.Summary, nextLen)
			res.History = &h
			trimmed = true
		}
		if !trimmed {
			return nil, false
		}
	}
	data, err := marshalCompact(res)
	return data, err == nil && len(data) <= maxToolResultBytes
}

// Execute 仅将有限、结构化的数据发回模型。工具错误使用固定状态，不转发上游错误。
func (t Tools) Execute(ctx context.Context, name, raw string) (string, model.ToolEvent) {
	event := model.ToolEvent{Name: "unknown", Status: "denied"}
	var res toolResult
	for _, def := range Definitions {
		if def.Function.Name != name {
			continue
		}
		event.Name = name
		args, ok := parseArgs(name, raw, def.Function.Parameters)
		if !ok {
			event.Status = "invalid_arguments"
			break
		}
		res = t.run(ctx, name, args)
		event.Status, event.Partial = res.Status, res.Partial
		if len(res.Hits) > 0 {
			event.Path, event.Line = res.Hits[0].Path, res.Hits[0].Line
		}
		break
	}
	res.Status = event.Status
	data, ok := fitToolResult(&res)
	if !ok {
		event.Status = "too_large"
		return `{"status":"too_large"}`, event
	}
	return string(data), event
}

func (t Tools) run(ctx context.Context, name string, a arguments) toolResult {
	res := toolResult{Status: "not_found"}
	if ctx.Err() != nil {
		return toolResult{Status: "unavailable"}
	}
	switch name {
	case "get_diff":
		res.Hits = t.diff(a)
	case "get_review_history":
		if t.History == nil {
			return toolResult{Status: "unavailable"}
		}
		history, err := t.History(ctx)
		if err != nil {
			return toolResult{Status: "unavailable"}
		}
		res.History = history
	default:
		if t.Index == nil {
			return toolResult{Status: "unavailable"}
		}
		index, partial, status := t.Index(ctx)
		if index == nil {
			return toolResult{Status: status}
		}
		res.Partial = partial
		if name == "get_file" {
			res.Hits = index.ReadFile(ctx, a.Path, a.Start, a.MaxLines)
		} else if name == "search_code" {
			res.Hits = index.Query(ctx, name, a.Path, a.Query)
		} else {
			res.Hits = index.Query(ctx, name, a.Path, a.Symbol)
		}
	}
	if len(res.Hits) > 0 || res.History != nil {
		res.Status = "ok"
	}
	return res
}

func (t Tools) diff(a arguments) []repocontext.Hit {
	if t.Changes == nil {
		return nil
	}
	var lines []string
	for _, f := range t.Changes.Files {
		if a.Path == "" {
			lines = append(lines, f.Path)
		} else if a.Path == f.Path {
			lines = strings.Split(f.Patch, "\n")
			break
		}
	}
	if a.Start > len(lines) {
		return nil
	}
	maxLines := a.MaxLines
	if maxLines < 1 || maxLines > 40 {
		maxLines = 40
	}
	end := min(a.Start+maxLines-1, len(lines))
	text := strings.Join(lines[a.Start-1:end], "\n")
	nextLine := 0
	if end < len(lines) {
		nextLine = end + 1
	}
	cut := min(len(text), 2800)
	for cut > 0 && cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut--
	}
	truncated := end < len(lines) || cut < len(text)
	if cut < len(text) {
		if included := strings.Count(text[:cut], "\n"); a.Start+included < len(lines) {
			nextLine = a.Start + included
			if nextLine <= a.Start {
				nextLine = a.Start + 1
			}
		}
	}
	return []repocontext.Hit{{Path: a.Path, Line: a.Start, NextLine: nextLine, Text: text[:cut], Truncated: truncated}}
}
