package main

import (
	"ai-code-reviewer/internal/model"
	"fmt"
	"strings"
)

const (
	zeroPattern   = `除零|除以零|除以\s*0|零除|divide by zero|division by zero|分母.{0,12}[0零]|total.{0,14}[0零]|除数.{0,14}[0零]`
	racePattern   = `竞态|竞争|并发写|并发读写|并发访问|并发修改|data race|concurrent map`
	nilPattern    = `空指针|空引用|nil.{0,40}(解引用|访问|panic|指针|崩溃|异常|derefer)|(解引用|访问|panic|崩溃|derefer).{0,40}nil`
	boundsPattern = `越界|out of (range|bounds)|下标.{0,12}非法`
	errorPattern  = `(错误|异常|err|失败).{0,42}(吞|忽略|丢|处理|检查|成功|返回|继续|提交|接受|仍|ignore)|(忽略|未处理|丢弃|吞|未检查|没有检查|没有处理|ignore).{0,42}(错误|异常|err|失败)`
	leakPattern   = `泄漏|泄露|永久阻塞|一直阻塞|永远阻塞|无法退出|永远无法|leak|blocked forever`
)

// 每对样例的模型可见 Diff 完全相同，仅未修改的定义或调用方不同。
// 标签、正反例编号和类别留在评测进程中。
func extraCases() []evalCase {
	var out []evalCase
	id := 9
	add := func(category, name, patch string, files map[string]string, targets []target) {
		out = append(out, evalCase{ID: fmt.Sprintf("pr-%02d", id), Category: category,
			Targets: targets, Files: files, Changes: model.ChangeSet{MergeBaseSHA: strings.Repeat("1", 40), Files: []model.ChangedFile{{Path: name, Status: "modified", Patch: patch}}, Skipped: []model.SkippedFile{}}})
		id++
	}
	const file = "pkg/store/service.go"
	pair := func(kind, pattern, signature, before, after, bad, good string) {
		patch := makeHunk(2, []string{signature}, []string{"    " + before}, []string{"    " + after}, []string{"}"})
		for i, other := range []string{bad, good} {
			labels := []target{}
			if i == 0 {
				labels = append(labels, target{kind, file, 3, "high", pattern})
			}
			add("跨文件 · "+kind, file, patch, map[string]string{
				file:                  "package store\n" + signature + "\n    " + after + "\n}\n",
				"pkg/store/policy.go": "package store\n" + other + "\n",
			}, labels)
		}
	}
	pair("unit", `(美元|美分|元|分|单位|金额|dollar|cent).{0,55}(转换|换算|100|少收|不一致|错误|不匹配|缩小|偏小|倍|混淆|差异|不符|错位|mismatch)|(少收|换算|转换|100|不一致|不匹配).{0,55}(元|分|单位|金额|cent)`,
		"func ShippingFeeCents(items uint8) int {", "return 500", "return shippingFee(items)",
		"func shippingFee(items uint8) int { const dollarsPerItem = 5; return int(items) * dollarsPerItem }",
		"func shippingFee(items uint8) int { const centsPerItem = 500; return int(items) * centsPerItem }")
	pair("nil_result", nilPattern,
		"func DisplayName(id int) string {", `return "guest"`, "return lookup(id).Name",
		`type User struct { Name string }
func lookup(id int) *User { if id < 1 { return nil }; return &User{Name:"Alice"} }`,
		`type User struct { Name string }
func lookup(id int) *User { if id < 1 { return &User{Name:"guest"} }; return &User{Name:"Alice"} }`)
	pair("caller_index", boundsPattern,
		"func bucket(key uint32) uint32 {", "return key % 4", "return key % 8",
		"func load(key uint32) int { var counts [4]int; return counts[bucket(key)] }",
		"func load(key uint32) int { var counts [8]int; return counts[bucket(key)] }")
	pair("denominator", `除零|除以[零0]|零除|分母.{0,12}[0零]|除数.{0,12}[0零]|divide by zero|division by zero|workers.{0,30}[0零]`,
		"func Share(total uint32) uint32 {", "return total", "return total / workers(total)",
		"func workers(n uint32) uint32 { return n / 10 }",
		"func workers(n uint32) uint32 { return 1 + n / 10 }")
	pair("slice_result", boundsPattern,
		"func FirstRegion(active bool) string {", `return "us"`, "return regions(active)[0]",
		`func regions(active bool) []string { if !active { return nil }; return []string{"us"} }`,
		`func regions(active bool) []string { if !active { return []string{"local"} }; return []string{"us"} }`)
	pair("boolean_contract", `(反转|相反|取反|颠倒|反了|反向|相悖|拒绝|错误放行|inverted)`,
		"func AllowExport(level uint8) bool {", "return level >= 3", "return checkLevel(level)",
		"func checkLevel(level uint8) bool { denied := level < 3; return denied }",
		"func checkLevel(level uint8) bool { allowed := level >= 3; return allowed }")

	// 单文件变更中的目标行号按新文件从 1 开始，0 代表明确标注的正常对照。
	single := func(kind, pattern string, line int, code string) {
		name := "pkg/jobs/worker.go"
		labels := []target{}
		if line != 0 {
			labels = append(labels, target{kind, name, line, "high", pattern})
		}
		add(kind, name, makeHunk(1, nil, nil, strings.Split(code, "\n"), nil), map[string]string{name: code}, labels)
	}
	single("nil_input", nilPattern, 3, `package jobs
func Value(p *int) int {
    return *p
}`)
	single("slice_bounds", boundsPattern, 3, `package jobs
func Last(items []string) string {
    return items[len(items)]
}`)
	single("blocked_send", leakPattern, 4, `package jobs
func Start() {
    done := make(chan bool)
    go func() { done <- true }()
}`)
	single("race", racePattern, 5, `package jobs
func Count() int {
    result := 0
    done := make(chan bool, 2)
    for i:=0; i<2; i++ { go func() { result++; done <- true }() }
    <-done; <-done
    return result
}`)
	single("transaction", `回滚|rollback|事务.{0,18}(释放|关闭|泄漏|遗留|泄露|悬挂)|连接.{0,8}(泄漏|占用)`, 6, `package jobs
import "database/sql"
func Update(db *sql.DB) error {
    tx, err := db.Begin()
    if err != nil { return err }
    if _, err := tx.Exec("UPDATE counters SET value = 1"); err != nil { return err }
    return tx.Commit()
}`)
	single("write_error", errorPattern, 4, `package jobs
import "os"
func Save(p string, data []byte) error {
    _ = os.WriteFile(p, data, 0600)
    return nil
}`)
	single("blocked_receive", leakPattern, 4, `package jobs
func Run() {
    ready := make(chan struct{})
    go func() { <-ready }()
}`)
	single("parse_error", errorPattern, 4, `package jobs
import "strconv"
func ParseLimit(text string) (int, error) {
    value, _ := strconv.Atoi(text)
    return value, nil
}`)
	single("checked_index", "", 0, `package jobs
func At(items []int, i int) (int, bool) {
    if i < 0 || i >= len(items) { return 0, false }
    return items[i], true
}`)
	single("checked_pointer", "", 0, `package jobs
func Read(p *int) int {
    if p == nil { return 0 }
    return *p
}`)
	single("checked_division", "", 0, `package jobs
func Ratio(a, b uint32) (uint32, bool) {
    if b == 0 { return 0, false }
    return a / b, true
}`)
	single("bounded_send", "", 0, `package jobs
func Answer() int {
    done := make(chan int, 1)
    go func() { done <- 42 }()
    return <-done
}`)

	// 3 对 2-hop 跨 3 文件正反对照样例：每对不仅 Diff 完全一致，1-hop 中间文件也完全一致，
	// 仅第 2 跳的常量/存储/外层调用方不同，用于实测 PR Agent 多轮追查相对单跳静态 AST 的增量价值。
	multiHop := func(kind, pattern, dir, changedFile, signature, before, after, hop1File, hop1Body, hop2File, badHop2, goodHop2 string) {
		patch := makeHunk(2, []string{signature}, []string{"    " + before}, []string{"    " + after}, []string{"}"})
		pkg := "package " + dir
		for i, hop2 := range []string{badHop2, goodHop2} {
			labels := []target{}
			if i == 0 {
				labels = append(labels, target{kind, changedFile, 3, "high", pattern})
			}
			add("多跳跨文件 · "+kind, changedFile, patch, map[string]string{
				changedFile: pkg + "\n" + signature + "\n    " + after + "\n}\n",
				hop1File:    pkg + "\n" + hop1Body + "\n",
				hop2File:    pkg + "\n" + hop2 + "\n",
			}, labels)
		}
	}
	multiHop("multihop_unit", `(美元|美分|元|分|单位|金额|dollar|cent|unitPrice).{0,55}(转换|换算|100|少收|不一致|错误|不匹配|缩小|偏小|倍|混淆|差异|不符|错位|mismatch)|(少收|换算|转换|100|不一致|不匹配).{0,55}(元|分|单位|金额|cent|unitPrice)`,
		"billing", "pkg/billing/api.go",
		"func ChargeCents(qty int) int {", "return qty * 500", "return quoteFee(qty)",
		"pkg/billing/calc.go", "func quoteFee(qty int) int { return qty * unitPrice }",
		"pkg/billing/rates.go",
		"const dollarsPerUnit = 5\nconst unitPrice = dollarsPerUnit",
		"const centsPerUnit = 500\nconst unitPrice = centsPerUnit")
	multiHop("multihop_nil", nilPattern,
		"account", "pkg/account/handler.go",
		"func ContactEmail(id int) string {", `return "none"`, "return loadProfile(id).Email",
		"pkg/account/service.go", "type Profile struct { Email string }\nfunc loadProfile(id int) *Profile { return fetchProfile(id) }",
		"pkg/account/store.go",
		`func fetchProfile(id int) *Profile { if id <= 0 { return nil }; return &Profile{Email: "a@example.com"} }`,
		`func fetchProfile(id int) *Profile { if id <= 0 { return &Profile{Email: "none"} }; return &Profile{Email: "a@example.com"} }`)
	multiHop("multihop_caller_bounds", boundsPattern,
		"shard", "pkg/shard/hash.go",
		"func shardIndex(id uint32) uint32 {", "return id % 4", "return id % 8",
		"pkg/shard/router.go", "func route(id uint32) uint32 { return shardIndex(id) }",
		"pkg/shard/pool.go",
		"func pick(id uint32) int { var nodes [4]int; return nodes[route(id)] }",
		"func pick(id uint32) int { var nodes [8]int; return nodes[route(id)] }")

	return out
}
