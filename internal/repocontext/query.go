package repocontext

import (
	"context"
	"go/ast"
	"slices"
	"strings"
	"unicode/utf8"
)

// Hit 只在工具会话中传递。行号是提交中物理行号，不能直接作为评论落点。
type Hit struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	NextLine  int    `json:"next_line,omitempty"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

func excerpt(f *file, start, end, limit int) Hit {
	return excerptLines(f, start, end, 40, limit)
}

func excerptLines(f *file, start, end, maxLines, limit int) Hit {
	if maxLines < 1 || maxLines > 40 {
		maxLines = 40
	}
	if start < 1 {
		start = 1
	}
	if end > len(f.lines) {
		end = len(f.lines)
	}
	last := min(end, start+maxLines-1)
	text := strings.Join(f.lines[start-1:last], "\n")
	truncated := last < end
	nextLine := 0
	if last < end {
		nextLine = last + 1
	}
	if len(text) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
		truncated = true
		if linesIncluded := strings.Count(text, "\n"); start+linesIncluded < end {
			nextLine = start + linesIncluded
			if nextLine <= start && start < end {
				nextLine = start + 1
			}
		} else {
			nextLine = 0
		}
	}
	return Hit{Path: f.name, Line: start, NextLine: nextLine, Text: text, Truncated: truncated}
}

// ReadFile 读取已索引文件；若未在初始快照中，则在受限按需回调存在时从同一固定提交读取并缓存。
func (x *Index) ReadFile(ctx context.Context, filePath string, start, maxLines int) []Hit {
	if ctx.Err() != nil {
		return nil
	}
	x.mu.RLock()
	f := x.files[filePath]
	onDemand := x.onDemand
	x.mu.RUnlock()

	if f == nil && onDemand != nil && Eligible(filePath) {
		body, err := onDemand(ctx, filePath)
		if err != nil || body == "" {
			return nil
		}
		x.mu.Lock()
		f = x.files[filePath]
		if f == nil {
			f = &file{name: filePath, text: body, lines: strings.Split(body, "\n")}
			x.files[filePath] = f
		}
		x.mu.Unlock()
	}
	if f == nil || start < 1 || start > len(f.lines) {
		return nil
	}
	return []Hit{excerptLines(f, start, len(f.lines), maxLines, 3000)}
}

func (d *declaration) matchesName(query string) bool {
	if d.symbol == query || strings.HasSuffix(d.symbol, "."+query) {
		return true
	}
	for _, alias := range d.aliases {
		if alias == query {
			return true
		}
	}
	return false
}

// Query 按文件路径、声明顺序稳定返回少量命中。引用是 AST 静态候选，
// 不做全工程类型检查。path 对引用查询限定的是被引用声明所在文件。
func (x *Index) Query(ctx context.Context, kind, filePath, query string) []Hit {
	x.mu.RLock()
	defer x.mu.RUnlock()

	var names []string
	for name := range x.files {
		names = append(names, name)
	}
	slices.Sort(names)
	var hits []Hit
	const maxHits = 5
	matches := func(d *declaration) bool {
		return (filePath == "" || d.file.name == filePath) && d.matchesName(query)
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return nil
		}
		f := x.files[name]
		switch kind {
		case "search_code":
			if filePath != "" && name != filePath {
				continue
			}
			for i, line := range f.lines {
				if strings.Contains(line, query) {
					hits = append(hits, excerpt(f, i+1, i+1, 440))
					if len(hits) == maxHits {
						return hits
					}
				}
			}
		case "get_function":
			for _, d := range f.decls {
				if _, ok := d.node.(*ast.FuncDecl); ok && matches(d) {
					// 同名方法有歧义时返回多个位置，调用方可用 path 或接收者缩小范围。
					hits = append(hits, excerpt(f, d.docStart, d.end, 1200))
					if len(hits) == 2 {
						return hits
					}
				}
			}
		case "get_symbol":
			for _, d := range f.decls {
				if matches(d) {
					hits = append(hits, excerpt(f, d.docStart, d.end, 1200))
					if len(hits) == 2 {
						return hits
					}
				}
			}
		case "find_references":
			last := 0
			for _, d := range f.decls {
				for _, ref := range d.refs {
					if ref.line != last && matches(ref.target) {
						hits = append(hits, excerpt(f, ref.line, ref.line, 440))
						last = ref.line
						if len(hits) == maxHits {
							return hits
						}
					}
				}
			}
		}
	}
	return hits
}
