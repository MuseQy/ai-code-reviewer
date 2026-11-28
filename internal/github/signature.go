package github

import (
	"crypto/hmac"   // 带共享密钥的消息认证码，用于验证内容完整性。
	"crypto/sha256" // GitHub 的 X-Hub-Signature-256 使用 SHA-256。
	"encoding/hex"  // 请求头里的十六进制摘要转换为原始字节。
	"strings"       // 检查算法前缀。
)

// Verify 对原始请求字节验签；先解码再重新编码 JSON 会改变空白、字段顺序而导致验签失败。
func Verify(secret string, raw []byte, header string) bool {
	if secret == "" || !strings.HasPrefix(header, "sha256=") {
		return false
	}
	provided, err := hex.DecodeString(strings.TrimPrefix(header, "sha256="))
	if err != nil || len(provided) != sha256.Size {
		return false
	} // 格式错误即拒绝。
	mac := hmac.New(sha256.New, []byte(secret)) // secret 是认证密钥，与 GitHub API Token 不同。
	_, _ = mac.Write(raw)                       // hash.Hash.Write 的接口保证不返回错误。
	return hmac.Equal(mac.Sum(nil), provided)   // 恒定时间比较，避免逐字符比较泄露匹配进度。
}
