package github

import (
	"fmt"     // 用固定说明报告格式问题。
	"regexp"  // 提取 @@ hunk 头中的旧/新起点与数量。
	"strconv" // 数字文本转整数，同时检查溢出。
	"strings" // 按行读取 patch，保留每行开头的空格、加号、减号。

	"ai-code-reviewer/internal/model"
)

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@.*$`)

// ParsePatch 返回新文件新增行号、删除行总数。严格核对每个 hunk 的两侧行数。
// 这里接收单文件 patch，没有 diff --git/---/+++ 文件头，也不支持 combined diff。
func ParsePatch(patch string) ([]int, int, error) {
	added := []int{} // 无新增行也返回 []。
	oldLeft, newLeft, newLine, removed := 0, 0, 0, 0
	oldEnd, newEnd := 0, 0 // 上一个 hunk 的末尾，用于拒绝重叠或倒序片段。
	seen := false
	for _, line := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		if strings.HasPrefix(line, "@@") {
			if oldLeft != 0 || newLeft != 0 {
				return nil, 0, invalidPatch()
			} // 上段未读完不能开始下一段。
			match := hunkHeader.FindStringSubmatch(line)
			if match == nil {
				return nil, 0, invalidPatch()
			}
			values := [4]int{}
			for i, part := range match[1:5] {
				if part == "" {
					part = "1"
				} // @@ -5 +8 @@ 中省略的数量表示 1。
				n, err := strconv.Atoi(part)
				if err != nil || n > 1_000_000_000 {
					return nil, 0, invalidPatch()
				}
				values[i] = n // 分别为旧起点、旧数量、新起点、新数量。
			}
			if (values[1] > 0 && values[0] == 0) || (values[3] > 0 && values[2] == 0) || (seen && (values[0] < oldEnd || values[2] < newEnd)) {
				return nil, 0, invalidPatch()
			}
			oldLeft, newLine, newLeft = values[1], values[2], values[3]
			oldEnd, newEnd, seen = values[0]+values[1], values[2]+values[3], true
			continue
		}
		if !seen {
			return nil, 0, invalidPatch()
		}
		if line == `\ No newline at end of file` {
			continue
		} // 标记不占任一侧代码行。
		if line == "" {
			return nil, 0, invalidPatch()
		} // 真正空代码行仍必须带一个 diff 前缀。
		switch line[0] {
		case ' ':
			oldLeft--
			newLeft--
			newLine++ // 上下文在两版中都存在。
		case '-':
			oldLeft--
			removed++ // 删除行只消耗旧侧，不推进新行号。
		case '+':
			added = append(added, newLine)
			newLeft--
			newLine++ // 当前新行号就是合法落点。
		default:
			return nil, 0, invalidPatch()
		}
		if oldLeft < 0 || newLeft < 0 {
			return nil, 0, invalidPatch()
		} // 内容超过头部声明也不能接受。
	}
	if !seen || oldLeft != 0 || newLeft != 0 {
		return nil, 0, invalidPatch()
	} // 检测截断的最后一个 hunk。
	return added, removed, nil
}

func invalidPatch() error {
	return fmt.Errorf("%w: patch 不完整或不符合 unified diff", model.ErrDiffLimit)
}
