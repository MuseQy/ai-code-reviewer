package github

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"go/parser"
	"go/token"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
	"golang.org/x/sync/errgroup"
)

const (
	defaultMaxSourceFiles = 48
	hardMaxSourceFiles    = 64
	maxSourceBytes        = 128 << 10
	maxGoModBytes         = 64 << 10
	maxOnDemandFiles      = 8
	maxAllPaths           = 500
)

var objectID = regexp.MustCompile("^[0-9a-f]{40}$")

type treeEntry struct {
	Path, Mode, Type, SHA string
	Size                  int
}

func (c *Client) maxSourceFiles() int {
	if c.MaxSourceFiles <= 0 {
		return defaultMaxSourceFiles
	}
	if c.MaxSourceFiles > hardMaxSourceFiles {
		return hardMaxSourceFiles
	}
	return c.MaxSourceFiles
}

// LoadGo 从事件固定提交沿 commit → tree → blob 读取，绝不跟随响应里的 URL 或分支名。
// 除预加载子集外，还会保留已校验的同提交 Tree 清单，支持 Agent 受限按需补查未预加载文件。
func (c *Client) LoadGo(ctx context.Context, src model.GitHubSource, paths []string) (repocontext.Snapshot, error) {
	var snap repocontext.Snapshot
	if err := src.Validate(); err != nil {
		return snap, err
	}
	root := c.baseURL + "/repos/" + src.Repo + "/git/"
	var commit struct {
		SHA  string
		Tree struct{ SHA string }
	}
	if err := c.getJSON(ctx, root+"commits/"+src.HeadSHA, &commit); err != nil {
		return snap, err
	}
	if commit.SHA != src.HeadSHA || !objectID.MatchString(commit.Tree.SHA) {
		return snap, model.ErrGitHub
	}
	var tree struct {
		SHA       string
		Truncated bool
		Tree      []treeEntry
	}
	if err := c.getJSON(ctx, root+"trees/"+commit.Tree.SHA+"?recursive=1", &tree); err != nil {
		return snap, err
	}
	if tree.SHA != commit.Tree.SHA || tree.Tree == nil || tree.Truncated {
		return snap, model.ErrGitHub
	}

	changed, dirs, topRoots := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range paths {
		changed[p] = true
		d := path.Dir(p)
		dirs[d] = true
		if top, _, ok := strings.Cut(d, "/"); ok && top != "." {
			topRoots[top] = true
		} else if d != "." {
			topRoots[d] = true
		}
	}

	var goMod *treeEntry
	var entries []treeEntry
	treeBlobs := map[string]treeEntry{}
	seen := map[string]bool{}
	for _, e := range tree.Tree {
		if e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") || !validPath(e.Path) {
			continue
		}
		if e.Path == "go.mod" && e.Size > 0 && e.Size <= maxGoModBytes && objectID.MatchString(e.SHA) {
			cp := e
			goMod = &cp
			continue
		}
		if !repocontext.Eligible(e.Path) {
			continue
		}
		if seen[e.Path] || !objectID.MatchString(e.SHA) {
			return snap, model.ErrGitHub
		}
		seen[e.Path] = true
		if e.Size <= 0 || e.Size > maxSourceBytes {
			snap.Partial = true
			continue
		}
		entries = append(entries, e)
		treeBlobs[e.Path] = e
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if len(entries) > 0 {
		all := make([]string, 0, min(len(entries), maxAllPaths))
		for i := 0; i < len(entries) && i < maxAllPaths; i++ {
			all = append(all, entries[i].Path)
		}
		snap.AllPaths = all
	}

	if goMod != nil {
		if body, err := c.readSingleBlob(ctx, root, *goMod); err == nil {
			snap.ModulePath = parseModulePath(body)
		}
	}

	limit := c.maxSourceFiles()
	snap.Files = make(map[string]string)
	if len(entries) <= limit {
		if err := c.readBlobs(ctx, root, entries, snap.Files); err != nil {
			return repocontext.Snapshot{}, err
		}
	} else {
		snap.Partial = true
		var changedEntries, rest []treeEntry
		for _, e := range entries {
			if changed[e.Path] {
				changedEntries = append(changedEntries, e)
			} else {
				rest = append(rest, e)
			}
		}
		if len(changedEntries) > limit {
			changedEntries = changedEntries[:limit]
		}
		if err := c.readBlobs(ctx, root, changedEntries, snap.Files); err != nil {
			return repocontext.Snapshot{}, err
		}
		imports := extractImportDirs(snap.Files, snap.ModulePath)
		selected := selectBalanced(rest, limit-len(changedEntries), dirs, imports, topRoots)
		if err := c.readBlobs(ctx, root, selected, snap.Files); err != nil {
			return repocontext.Snapshot{}, err
		}
	}

	// 允许 Agent 在同一固定提交内受限按需补查尚未预加载的合规 Go 文件，并在任务内复用。
	var mu sync.Mutex
	onDemandCount := 0
	onDemandCache := map[string]string{}
	snap.ReadFile = func(readCtx context.Context, filePath string) (string, error) {
		e, ok := treeBlobs[filePath]
		if !ok {
			return "", nil
		}
		mu.Lock()
		if cached, hit := onDemandCache[filePath]; hit {
			mu.Unlock()
			return cached, nil
		}
		if onDemandCount >= maxOnDemandFiles {
			mu.Unlock()
			return "", nil
		}
		onDemandCount++
		mu.Unlock()

		body, err := c.readSingleBlob(readCtx, root, e)
		if err != nil {
			return "", err
		}
		mu.Lock()
		onDemandCache[filePath] = body
		mu.Unlock()
		return body, nil
	}

	return snap, nil
}

func parseModulePath(goMod string) string {
	for _, raw := range strings.Split(goMod, "\n") {
		line := strings.TrimSpace(raw)
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if strings.HasPrefix(line, "module ") {
			mod := strings.TrimSpace(strings.TrimPrefix(line, "module "))
			if unquoted, err := strconv.Unquote(mod); err == nil {
				mod = unquoted
			}
			if len(mod) > 0 && len(mod) <= 512 && !strings.ContainsAny(mod, " \t") {
				return mod
			}
		}
	}
	return ""
}

func extractImportDirs(files map[string]string, modulePath string) map[string]bool {
	imports := map[string]bool{}
	for name, src := range files {
		tree, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
		if err != nil {
			continue
		}
		for _, imp := range tree.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if len(p) == 0 || len(p) > 512 {
				continue
			}
			if modulePath != "" {
				if p == modulePath {
					imports["."] = true
				} else if rel, ok := strings.CutPrefix(p, modulePath+"/"); ok && rel != "" {
					imports[rel] = true
				}
				continue
			}
			// 无 go.mod 时仅在包含斜杠的导入路径上做后缀匹配，减少标准库单段名误提权。
			if !strings.Contains(p, "/") {
				continue
			}
			for q := p; q != ""; {
				imports[q] = true
				_, q, _ = strings.Cut(q, "/")
			}
		}
	}
	return imports
}

// selectBalanced 在同目录、导入包、兄弟/调用方包和测试文件之间均衡分配名额，
// 防止单一目录或字母顺序靠前的辅助目录挤占掉上层调用方。
func selectBalanced(entries []treeEntry, quota int, dirs, imports, topRoots map[string]bool) []treeEntry {
	if quota <= 0 || len(entries) == 0 {
		return nil
	}
	var sameDir, imported, siblingOther, auxOther, tests []treeEntry
	for _, e := range entries {
		p := e.Path
		if strings.HasSuffix(p, "_test.go") {
			tests = append(tests, e)
			continue
		}
		d := path.Dir(p)
		switch {
		case dirs[d]:
			sameDir = append(sameDir, e)
		case imports[d]:
			imported = append(imported, e)
		case isAuxDir(d):
			auxOther = append(auxOther, e)
		case sharesTopRoot(d, topRoots):
			siblingOther = append(siblingOther, e)
		default:
			auxOther = append(auxOther, e)
		}
	}

	sameDir = roundRobinByDir(sameDir)
	imported = roundRobinByDir(imported)
	siblingOther = roundRobinByDir(siblingOther)
	auxOther = roundRobinByDir(auxOther)
	tests = roundRobinByDir(tests)

	others := append(siblingOther, auxOther...)
	// 当存在候选调用方且同目录+导入包数量较多时，至少为上层/兄弟调用方保留 1/3 名额。
	callerReserve := 0
	if len(others) > 0 && len(sameDir)+len(imported) > quota {
		callerReserve = min(len(others), max(1, quota/3))
	}

	out := make([]treeEntry, 0, min(quota, len(entries)))
	take := func(src []treeEntry, maxTake int) []treeEntry {
		n := min(len(src), min(maxTake, quota-len(out)))
		out = append(out, src[:n]...)
		return src[n:]
	}

	primaryLimit := quota - callerReserve
	sameDirCap := primaryLimit
	if len(sameDir)+len(imported) > primaryLimit {
		sameDirCap = max(primaryLimit/2, primaryLimit-len(imported))
	}
	sameDir = take(sameDir, sameDirCap)
	imported = take(imported, primaryLimit-len(out))
	others = take(others, quota-len(out))
	// 若仍有剩余名额，按原优先级补齐未取完的候选。
	_ = take(sameDir, quota-len(out))
	_ = take(imported, quota-len(out))
	_ = take(tests, quota-len(out))
	return out
}

func sharesTopRoot(dir string, topRoots map[string]bool) bool {
	if len(topRoots) == 0 {
		return true
	}
	if top, _, ok := strings.Cut(dir, "/"); ok {
		return topRoots[top]
	}
	return topRoots[dir]
}

func isAuxDir(dir string) bool {
	for _, seg := range strings.Split(dir, "/") {
		switch seg {
		case "fixture", "fixtures", "testutil", "testutils", "mocks", "mock", "examples", "ab-eval", "bench-webhook", "fake-github", "send-webhook", "token-demo":
			return true
		}
	}
	return false
}

func roundRobinByDir(entries []treeEntry) []treeEntry {
	if len(entries) <= 1 {
		return entries
	}
	byDir := map[string][]treeEntry{}
	var dirNames []string
	for _, e := range entries {
		d := path.Dir(e.Path)
		if _, ok := byDir[d]; !ok {
			dirNames = append(dirNames, d)
		}
		byDir[d] = append(byDir[d], e)
	}
	sort.Strings(dirNames)
	out := make([]treeEntry, 0, len(entries))
	for round := 0; len(out) < len(entries); round++ {
		for _, d := range dirNames {
			if round < len(byDir[d]) {
				out = append(out, byDir[d][round])
			}
		}
	}
	return out
}

func (c *Client) readSingleBlob(ctx context.Context, root string, e treeEntry) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var blob struct{ SHA, Encoding, Content string }
	if err := c.getJSON(ctx, root+"blobs/"+e.SHA, &blob); err != nil {
		return "", err
	}
	if blob.SHA != e.SHA || blob.Encoding != "base64" {
		return "", model.ErrGitHub
	}
	b, err := base64.StdEncoding.DecodeString(blob.Content)
	if err != nil || len(b) != e.Size || !utf8.Valid(b) {
		return "", model.ErrGitHub
	}
	// Git 对象 ID 对应带类型和长度前缀的内容。
	h := sha1.New()
	fmt.Fprintf(h, "blob %d%c", len(b), 0)
	h.Write(b)
	if fmt.Sprintf("%x", h.Sum(nil)) != e.SHA {
		return "", model.ErrGitHub
	}
	return string(b), nil
}

func (c *Client) readBlobs(ctx context.Context, root string, entries []treeEntry, files map[string]string) error {
	if len(entries) == 0 {
		return nil
	}
	bodies := make([]string, len(entries))
	g, fetch := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, e := range entries {
		idx, entry := i, e
		g.Go(func() error {
			body, err := c.readSingleBlob(fetch, root, entry)
			if err != nil {
				return err
			}
			bodies[idx] = body
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for i, e := range entries {
		files[e.Path] = bodies[i]
	}
	return nil
}
