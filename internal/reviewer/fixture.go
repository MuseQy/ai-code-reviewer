package reviewer

// DemoPatch 只为已知离线样例提供固定返回，绝不是通用的漏洞识别算法。
// 新版本第 4 行是除法，patch 文本第 6 行才是该行；两种行号刻意不同以演示映射。
const DemoPatch = "@@ -1,5 +1,5 @@\n package demo\n \n func divide(a, b int) int {\n-    return 0\n+    return a / b\n }"
