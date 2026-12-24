// Package repocontext 只解析内存中的 Go 源码，不加载依赖、不执行构建脚本。
package repocontext

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"ai-code-reviewer/internal/model"
)

type Snapshot struct {
	Files      map[string]string
	Partial    bool
	ModulePath string
	AllPaths   []string
	ReadFile   func(ctx context.Context, path string) (string, error)
}

type Source interface {
	LoadGo(context.Context, model.GitHubSource, []string) (Snapshot, error)
}

func Eligible(name string) bool {
	if !strings.HasSuffix(name, ".go") || path.Clean(name) != name || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return false
	}
	for _, suffix := range []string{".pb.go", "_generated.go", ".generated.go"} {
		if strings.HasSuffix(name, suffix) {
			return false
		}
	}
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") || seg == "vendor" || seg == "node_modules" || seg == "testdata" {
			return false
		}
	}
	return true
}

type importSpec struct {
	alias string // 显式别名；空表示未指定别名。
	path  string
}

type file struct {
	name, dir, pkgName, pkg, text string
	rawImports                    []importSpec
	imports                       map[string]string
	lines                         []string
	decls                         []*declaration
}

type typeRef struct {
	pkg  string // 内部包 key（dir:pkgName）；为空表示未知或外部类型。
	name string // 类型名，不含指针/包前缀。
}

type declaration struct {
	file         *file
	symbol       string
	aliases      []string // 多变量/多常量声明中的其他名称。
	kind         string   // func / type / value
	node         ast.Node
	start, end   int // 声明主体物理行号。
	docStart     int // 含简短前置注释与 type/const/var 关键字的起始物理行号。
	snippetStart int // 源码偏移起点（含 type/const/var 关键字）。
	snippetEnd   int // 源码偏移终点。
	paramCount   int // 仅函数/方法有效，用于接口实现粗匹配。
	refs         []reference
	callers      []*declaration
}

type reference struct {
	target *declaration
	line   int
}

type key struct{ pkg, symbol string }

type ifaceMethod struct {
	decl       *declaration
	paramCount int
}

type Index struct {
	mu            sync.RWMutex
	modulePath    string
	allPaths      []string
	onDemand      func(context.Context, string) (string, error)
	files         map[string]*file
	pkgDirs       map[string][]string // dir -> 非 _test 包 key 列表
	symbols       map[key]*declaration
	structFields  map[key]map[string]typeRef
	ifaceMethods  map[key]map[string]ifaceMethod
	funcReturns   map[key]typeRef
	methodsByName map[string][]*declaration
	fset          *token.FileSet
}

func Build(ctx context.Context, snapshot Snapshot) (*Index, error) {
	x := &Index{
		modulePath:    snapshot.ModulePath,
		allPaths:      append([]string(nil), snapshot.AllPaths...),
		onDemand:      snapshot.ReadFile,
		files:         make(map[string]*file),
		pkgDirs:       make(map[string][]string),
		symbols:       make(map[key]*declaration),
		structFields:  make(map[key]map[string]typeRef),
		ifaceMethods:  make(map[key]map[string]ifaceMethod),
		funcReturns:   make(map[key]typeRef),
		methodsByName: make(map[string][]*declaration),
		fset:          token.NewFileSet(),
	}
	names := make([]string, 0, len(snapshot.Files))
	for name := range snapshot.Files {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !Eligible(name) {
			continue
		}
		x.parseFile(name, snapshot.Files[name])
	}

	// Pass 1.5：解析每个文件的导入映射（支持包名与目录名不一致及根包），随后提取结构体字段与函数返回类型。
	for _, name := range names {
		f := x.files[name]
		if f == nil {
			continue
		}
		x.resolveFileImports(f)
	}
	for _, name := range names {
		f := x.files[name]
		if f == nil {
			continue
		}
		x.indexTypesAndSignatures(f)
	}

	// Pass 2：建立声明间引用和反向调用关系。
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f := x.files[name]
		if f == nil {
			continue
		}
		for _, d := range f.decls {
			x.link(d)
		}
	}
	return x, nil
}

func (x *Index) parseFile(name, text string) *file {
	tree, err := parser.ParseFile(x.fset, name, text, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return nil
	}
	dir := path.Dir(name)
	pkgKey := dir + ":" + tree.Name.Name
	f := &file{
		name:    name,
		dir:     dir,
		pkgName: tree.Name.Name,
		pkg:     pkgKey,
		text:    text,
		lines:   strings.Split(text, "\n"),
		imports: map[string]string{},
	}
	x.files[name] = f
	if !strings.HasSuffix(tree.Name.Name, "_test") {
		x.registerPkgDir(dir, pkgKey)
	}
	for _, imp := range tree.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if len(p) == 0 || len(p) > 512 {
			continue
		}
		alias := ""
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		if alias == "." || alias == "_" {
			continue
		}
		f.rawImports = append(f.rawImports, importSpec{alias: alias, path: p})
	}
	for _, node := range tree.Decls {
		switch d := node.(type) {
		case *ast.FuncDecl:
			sym := d.Name.Name
			isMethod := false
			if d.Recv != nil && len(d.Recv.List) > 0 {
				sym = typeName(d.Recv.List[0].Type) + "." + sym
				isMethod = true
			}
			decl := x.add(f, sym, "func", d, d.Pos(), d.End(), docLine(x, d.Doc, d.Pos()))
			if decl != nil {
				decl.paramCount = countFields(d.Type.Params)
				if isMethod {
					x.methodsByName[d.Name.Name] = append(x.methodsByName[d.Name.Name], decl)
				}
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					startPos := s.Pos()
					if !d.Lparen.IsValid() {
						startPos = d.Pos() // 单行 type 声明保留 type 关键字。
					}
					doc := s.Doc
					if doc == nil && !d.Lparen.IsValid() {
						doc = d.Doc
					}
					x.add(f, s.Name.Name, "type", s, startPos, s.End(), docLine(x, doc, startPos))
				case *ast.ValueSpec:
					// 多变量/多常量声明保留所有名称为别名，避免只按第一个名称查询而漏掉后续符号。
					startPos := s.Pos()
					if !d.Lparen.IsValid() {
						startPos = d.Pos() // 单条 const/var 保留关键字。
					}
					doc := s.Doc
					if doc == nil && !d.Lparen.IsValid() {
						doc = d.Doc
					}
					var decl *declaration
					for _, n := range s.Names {
						if n.Name == "_" {
							continue
						}
						if decl == nil {
							decl = x.add(f, n.Name, "value", s, startPos, s.End(), docLine(x, doc, startPos))
						} else {
							decl.aliases = append(decl.aliases, n.Name)
							x.bind(key{f.pkg, n.Name}, decl)
						}
					}
				}
			}
		}
	}
	return f
}

func (x *Index) registerPkgDir(dir, pkgKey string) {
	for _, existing := range x.pkgDirs[dir] {
		if existing == pkgKey {
			return
		}
	}
	x.pkgDirs[dir] = append(x.pkgDirs[dir], pkgKey)
}

func (x *Index) resolveFileImports(f *file) {
	for _, imp := range f.rawImports {
		if imp.alias != "" {
			f.imports[imp.alias] = imp.path
			continue
		}
		f.imports[path.Base(imp.path)] = imp.path
		// 若目录名与 package 名不一致（如 pkg/str-util -> package strutil），补充按真实包名绑定。
		for _, pkgKey := range x.resolveImportPkgs(imp.path) {
			if _, pkgName, ok := strings.Cut(pkgKey, ":"); ok && pkgName != "" {
				f.imports[pkgName] = imp.path
			}
		}
	}
}

func (x *Index) resolveImportPkgs(importPath string) []string {
	if x.modulePath != "" {
		if importPath == x.modulePath {
			return x.pkgDirs["."]
		}
		if rel, ok := strings.CutPrefix(importPath, x.modulePath+"/"); ok && rel != "" {
			if pkgs := x.pkgDirs[rel]; len(pkgs) > 0 {
				return pkgs
			}
		}
	}
	var matches []string
	for dir := importPath; dir != ""; {
		if pkgs := x.pkgDirs[dir]; len(pkgs) > 0 {
			matches = append(matches, pkgs...)
			break
		}
		_, dir, _ = strings.Cut(dir, "/")
	}
	if len(matches) == 0 {
		// 兼容无 go.mod 时导入仓库根包（dir == "."）。
		base := path.Base(importPath)
		for _, pkgKey := range x.pkgDirs["."] {
			if _, pkgName, ok := strings.Cut(pkgKey, ":"); ok && pkgName == base {
				matches = append(matches, pkgKey)
			}
		}
	}
	return matches
}

func (x *Index) indexTypesAndSignatures(f *file) {
	for _, d := range f.decls {
		switch node := d.node.(type) {
		case *ast.TypeSpec:
			tk := key{f.pkg, node.Name.Name}
			switch t := node.Type.(type) {
			case *ast.StructType:
				if t.Fields == nil {
					continue
				}
				fields := x.structFields[tk]
				if fields == nil {
					fields = map[string]typeRef{}
					x.structFields[tk] = fields
				}
				for _, field := range t.Fields.List {
					tr := x.resolveTypeExpr(f, field.Type)
					if tr.name == "" {
						continue
					}
					if len(field.Names) == 0 {
						fields[tr.name] = tr // 匿名嵌入字段以类型名作为访问名。
						continue
					}
					for _, ident := range field.Names {
						fields[ident.Name] = tr
					}
				}
			case *ast.InterfaceType:
				if t.Methods == nil {
					continue
				}
				methods := x.ifaceMethods[tk]
				if methods == nil {
					methods = map[string]ifaceMethod{}
					x.ifaceMethods[tk] = methods
				}
				for _, m := range t.Methods.List {
					ft, ok := m.Type.(*ast.FuncType)
					if !ok || len(m.Names) == 0 {
						continue
					}
					for _, ident := range m.Names {
						methods[ident.Name] = ifaceMethod{decl: d, paramCount: countFields(ft.Params)}
					}
				}
			}
		case *ast.FuncDecl:
			if node.Type.Results == nil {
				continue
			}
			for _, res := range node.Type.Results.List {
				tr := x.resolveTypeExpr(f, res.Type)
				if tr.name != "" && tr.name != "error" {
					x.funcReturns[key{f.pkg, d.symbol}] = tr
					break
				}
			}
		}
	}
}

func (x *Index) resolveTypeExpr(f *file, expr ast.Expr) typeRef {
	for {
		switch t := expr.(type) {
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			expr = t.X
		case *ast.IndexListExpr:
			expr = t.X
		case *ast.ParenExpr:
			expr = t.X
		case *ast.Ident:
			return typeRef{pkg: f.pkg, name: t.Name}
		case *ast.SelectorExpr:
			id, ok := t.X.(*ast.Ident)
			if !ok {
				return typeRef{}
			}
			impPath := f.imports[id.Name]
			if impPath == "" {
				return typeRef{}
			}
			pkgs := x.resolveImportPkgs(impPath)
			if len(pkgs) == 1 {
				return typeRef{pkg: pkgs[0], name: t.Sel.Name}
			}
			return typeRef{}
		default:
			return typeRef{}
		}
	}
}

func countFields(fl *ast.FieldList) int {
	if fl == nil {
		return 0
	}
	n := 0
	for _, f := range fl.List {
		if len(f.Names) == 0 {
			n++
		} else {
			n += len(f.Names)
		}
	}
	return n
}

func docLine(x *Index, doc *ast.CommentGroup, start token.Pos) int {
	base := x.line(start)
	if doc == nil {
		return base
	}
	for _, c := range doc.List {
		if strings.HasPrefix(c.Text, "//line ") || strings.HasPrefix(c.Text, "/*line ") {
			return base
		}
	}
	dl := x.line(doc.Pos())
	// 仅纳入紧邻声明上方且不超过 4 行的注释，避免把整段文件版权头带入片段。
	if dl > 0 && dl < base && base-dl <= 4 {
		return dl
	}
	return base
}

func (x *Index) FileCount() int {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return len(x.files)
}

// 不使用 //line 伪指令映射的行号，始终与 GitHub 新文件物理行对齐。
func (x *Index) line(p token.Pos) int { return x.fset.PositionFor(p, false).Line }

func (x *Index) add(f *file, symbol, kind string, node ast.Node, snippetStart, snippetEnd token.Pos, docStart int) *declaration {
	if symbol == "_" {
		return nil
	}
	d := &declaration{
		file:         f,
		symbol:       symbol,
		kind:         kind,
		node:         node,
		start:        x.line(node.Pos()),
		end:          x.line(node.End()),
		docStart:     docStart,
		snippetStart: x.fset.PositionFor(snippetStart, false).Offset,
		snippetEnd:   x.fset.PositionFor(snippetEnd, false).Offset,
	}
	f.decls = append(f.decls, d)
	x.bind(key{f.pkg, symbol}, d)
	return d
}

func (x *Index) bind(k key, d *declaration) {
	if _, exists := x.symbols[k]; exists {
		x.symbols[k] = nil
		return
	} // 构建标签等导致歧义时不猜测。
	x.symbols[k] = d
}

func typeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return typeName(t.X)
	case *ast.IndexExpr:
		return typeName(t.X)
	case *ast.IndexListExpr:
		return typeName(t.X)
	case *ast.ParenExpr:
		return typeName(t.X)
	}
	return ""
}

// 按导入路径定位仓内包（兼容模块根包与目录名≠包名）。别名只在当前文件生效。
func (x *Index) imported(p, symbol string) *declaration {
	var result *declaration
	for _, pkgKey := range x.resolveImportPkgs(p) {
		if d := x.symbols[key{pkgKey, symbol}]; d != nil {
			if result != nil && result != d {
				return nil
			}
			result = d
		}
	}
	return result
}

func (x *Index) exprType(f *file, expr ast.Expr, locals map[string]typeRef) typeRef {
	switch v := expr.(type) {
	case *ast.Ident:
		return locals[v.Name]
	case *ast.UnaryExpr:
		return x.exprType(f, v.X, locals)
	case *ast.ParenExpr:
		return x.exprType(f, v.X, locals)
	case *ast.CompositeLit:
		return x.resolveTypeExpr(f, v.Type)
	case *ast.SelectorExpr:
		if id, ok := v.X.(*ast.Ident); ok {
			if impPath := f.imports[id.Name]; impPath != "" {
				return typeRef{}
			}
		}
		base := x.exprType(f, v.X, locals)
		if base.pkg != "" && base.name != "" {
			if fields := x.structFields[key{base.pkg, base.name}]; fields != nil {
				if ft, ok := fields[v.Sel.Name]; ok {
					return ft
				}
			}
		}
		return typeRef{}
	case *ast.CallExpr:
		switch fun := v.Fun.(type) {
		case *ast.Ident:
			return x.funcReturns[key{f.pkg, fun.Name}]
		case *ast.SelectorExpr:
			if id, ok := fun.X.(*ast.Ident); ok {
				if impPath := f.imports[id.Name]; impPath != "" {
					for _, pkgKey := range x.resolveImportPkgs(impPath) {
						if tr, ok := x.funcReturns[key{pkgKey, fun.Sel.Name}]; ok {
							return tr
						}
					}
					return typeRef{}
				}
			}
			base := x.exprType(f, fun.X, locals)
			if base.pkg != "" && base.name != "" {
				return x.funcReturns[key{base.pkg, base.name + "." + fun.Sel.Name}]
			}
		}
	}
	return typeRef{}
}

func (x *Index) collectLocals(f *file, fn *ast.FuncDecl) map[string]typeRef {
	locals := map[string]typeRef{}
	for _, fields := range []*ast.FieldList{fn.Recv, fn.Type.Params} {
		if fields == nil {
			continue
		}
		for _, field := range fields.List {
			tr := x.resolveTypeExpr(f, field.Type)
			if tr.name == "" {
				continue
			}
			for _, ident := range field.Names {
				locals[ident.Name] = tr
			}
		}
	}
	if fn.Body == nil {
		return locals
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.ValueSpec:
			if stmt.Type != nil {
				tr := x.resolveTypeExpr(f, stmt.Type)
				if tr.name != "" {
					for _, ident := range stmt.Names {
						if ident.Name != "_" {
							locals[ident.Name] = tr
						}
					}
				}
			} else if len(stmt.Values) > 0 {
				for i, ident := range stmt.Names {
					if ident.Name == "_" || i >= len(stmt.Values) {
						continue
					}
					if tr := x.exprType(f, stmt.Values[i], locals); tr.name != "" {
						locals[ident.Name] = tr
					}
				}
			}
		case *ast.AssignStmt:
			if stmt.Tok != token.DEFINE && stmt.Tok != token.ASSIGN {
				return true
			}
			if len(stmt.Rhs) == 1 && len(stmt.Lhs) >= 1 {
				if id, ok := stmt.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
					if tr := x.exprType(f, stmt.Rhs[0], locals); tr.name != "" {
						locals[id.Name] = tr
					}
				}
			} else {
				for i, lhs := range stmt.Lhs {
					if i >= len(stmt.Rhs) {
						break
					}
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						if tr := x.exprType(f, stmt.Rhs[i], locals); tr.name != "" {
							locals[id.Name] = tr
						}
					}
				}
			}
		}
		return true
	})
	return locals
}

func (x *Index) link(d *declaration) {
	f := d.file
	var fnDecl *ast.FuncDecl
	locals := map[string]typeRef{}
	if fn, ok := d.node.(*ast.FuncDecl); ok {
		fnDecl = fn
		locals = x.collectLocals(f, fn)
	}
	calls := map[token.Pos]bool{}
	recordRef := func(target *declaration, pos token.Pos, isCall bool) {
		if target == nil || target == d {
			return
		}
		d.refs = append(d.refs, reference{target, x.line(pos)})
		if isCall {
			target.callers = append(target.callers, d)
		}
	}
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.CallExpr:
			calls[v.Fun.Pos()] = true
			return true
		case *ast.SelectorExpr:
			isCall := calls[v.Pos()]
			// 情况 1：pkg.Symbol（导入包引用）
			if id, ok := v.X.(*ast.Ident); ok {
				if _, isLocal := locals[id.Name]; !isLocal {
					if p := f.imports[id.Name]; p != "" {
						recordRef(x.imported(p, v.Sel.Name), v.Pos(), isCall)
						return false
					}
				}
			}
			// 情况 2：receiver / 参数 / 局部变量 / 结构体字段链的方法调用（如 s.check()、s.repo.Complete()、NewFoo().Run()）
			base := x.exprType(f, v.X, locals)
			if base.pkg != "" && base.name != "" {
				if target := x.symbols[key{base.pkg, base.name + "." + v.Sel.Name}]; target != nil {
					recordRef(target, v.Pos(), isCall)
					if _, isIdent := v.X.(*ast.Ident); !isIdent {
						ast.Inspect(v.X, visit)
					}
					return false
				}
				if methods := x.ifaceMethods[key{base.pkg, base.name}]; methods != nil {
					if im, ok := methods[v.Sel.Name]; ok {
						recordRef(im.decl, v.Pos(), isCall)
						// 同时链接方法名和形参数一致的仓内具体实现，支持接口解耦场景的反向调用者发现。
						for _, impl := range x.methodsByName[v.Sel.Name] {
							if impl.paramCount == im.paramCount {
								recordRef(impl, v.Pos(), isCall)
							}
						}
						if _, isIdent := v.X.(*ast.Ident); !isIdent {
							ast.Inspect(v.X, visit)
						}
						return false
					}
				}
			}
			// 情况 3：包级变量的字段/方法访问（如 globalCfg.Timeout），不要吞掉 v.X。
			if id, ok := v.X.(*ast.Ident); ok {
				if _, isLocal := locals[id.Name]; !isLocal {
					if target := x.symbols[key{f.pkg, id.Name}]; target != nil {
						recordRef(target, id.Pos(), false)
					}
				}
				return false
			}
			// 其他链式表达式（如 lookup(id).Name）：仅继续遍历 v.X，避免把字段名 v.Sel 当成包级 Ident。
			ast.Inspect(v.X, visit)
			return false
		case *ast.Ident:
			// 跳过方法自身的名字，避免 func (s *S) Close() 误指向同包 func Close()。
			if fnDecl != nil && v == fnDecl.Name {
				return false
			}
			if _, isLocal := locals[v.Name]; isLocal {
				return false
			}
			recordRef(x.symbols[key{f.pkg, v.Name}], v.Pos(), calls[v.Pos()])
			return true
		default:
			return true
		}
	}
	ast.Inspect(d.node, visit)
}

func aligned(f *file, diff model.ChangedFile) bool {
	i := 0
	for _, line := range strings.Split(diff.Patch, "\n") {
		if !strings.HasPrefix(line, "+") {
			continue
		}
		if i >= len(diff.AddedLines) {
			return false
		}
		n := diff.AddedLines[i]
		if n < 1 || n > len(f.lines) || strings.TrimSuffix(f.lines[n-1], "\r") != strings.TrimSuffix(line[1:], "\r") {
			return false
		}
		i++
	}
	return i > 0 && i == len(diff.AddedLines)
}

// Candidates 只从本块真实新增行出发，按直接依赖、反向调用者、所在声明、间接引用排序。
func (x *Index) Candidates(changes *model.ChangeSet) []model.CodeSnippet {
	x.mu.RLock()
	defer x.mu.RUnlock()

	const (
		direct = iota
		caller
		enclosing
		related
	)
	reasons := []string{"definition", "caller", "enclosing", "related"}
	ranks := map[*declaration]int{}
	visible := map[string]string{}
	offer := func(d *declaration, rank int) {
		if old, ok := ranks[d]; !ok || rank < old {
			ranks[d] = rank
		}
	}
	for _, diff := range changes.Files {
		f := x.files[diff.Path]
		if f == nil || !aligned(f, diff) {
			continue
		}
		var text strings.Builder
		for _, line := range strings.Split(diff.Patch, "\n") {
			line = strings.TrimSuffix(line, "\r")
			switch {
			case strings.HasPrefix(line, "+"), strings.HasPrefix(line, " "):
				text.WriteString(line[1:])
				text.WriteByte('\n')
			case strings.HasPrefix(line, "@@"):
				text.WriteByte(0)
			}
		}
		visible[diff.Path] = text.String()
		added := map[int]bool{}
		for _, n := range diff.AddedLines {
			added[n] = true
		}
		for _, d := range f.decls {
			i := sort.SearchInts(diff.AddedLines, d.start)
			if i == len(diff.AddedLines) || diff.AddedLines[i] > d.end {
				continue
			}
			for _, r := range d.refs {
				if added[r.line] {
					offer(r.target, direct)
				} else {
					offer(r.target, related)
				}
			}
			for _, c := range d.callers {
				offer(c, caller)
			}
			if !added[d.start] || !added[d.end] {
				offer(d, enclosing)
			}
		}
	}
	list := make([]*declaration, 0, len(ranks))
	for d := range ranks {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if ranks[a] != ranks[b] {
			return ranks[a] < ranks[b]
		}
		if a.file.name != b.file.name {
			return a.file.name < b.file.name
		}
		if a.start != b.start {
			return a.start < b.start
		}
		return a.symbol < b.symbol
	})
	var out []model.CodeSnippet
	seen := map[token.Pos]bool{}
	for _, d := range list {
		if seen[d.node.Pos()] {
			continue
		}
		seen[d.node.Pos()] = true
		code := d.file.text[d.snippetStart:d.snippetEnd]
		normalized := strings.ReplaceAll(code, "\r\n", "\n")
		if len(code) > 8192 || strings.Contains(visible[d.file.name], normalized) {
			continue
		}
		out = append(out, model.CodeSnippet{ContextRef: model.ContextRef{Path: d.file.name, Start: d.start, End: d.end, Symbol: d.symbol, Reason: reasons[ranks[d]]}, Code: code})
		if len(out) == 32 {
			break
		}
	}
	return out
}
