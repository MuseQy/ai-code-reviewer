package tokenreview

import (
	"ai-code-reviewer/internal/model"
	"fmt"
	"math/big"
	"regexp"
)

var pricePattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})(\.[0-9]{1,8})?$`)

// ValidatePricing 不查询网络价格。用户填写当前合同价格，并给一个可追溯版本。
func ValidatePricing(p model.Pricing) error {
	if p.InputPerMillion == "" && p.OutputPerMillion == "" {
		return nil
	}
	if p.Model == "" || p.Version == "" || len(p.Version) > 100 || !pricePattern.MatchString(p.InputPerMillion) || !pricePattern.MatchString(p.OutputPerMillion) {
		return fmt.Errorf("pricing requires model, version and two non-negative decimal USD rates per million")
	}
	return nil
}

// Cost 只用供应商实测 usage 计算线性费用估算；不覆盖缓存折扣、阶梯价、批处理等计费规则。
// big.Rat 避免 float64 的十进制误差，最终按 8 位小数展示，不是供应商账单。
func Cost(p model.Pricing, m model.ReviewMetadata) *string {
	if p.InputPerMillion == "" || m.Usage == nil || m.Provider != "openai-compatible" || m.Model != p.Model {
		return nil
	}
	if ValidatePricing(p) != nil || m.Usage.PromptTokens < 0 || m.Usage.CompletionTokens < 0 {
		return nil
	}
	in, _ := new(big.Rat).SetString(p.InputPerMillion)
	out, _ := new(big.Rat).SetString(p.OutputPerMillion)
	in.Mul(in, new(big.Rat).SetInt64(int64(m.Usage.PromptTokens)))
	out.Mul(out, new(big.Rat).SetInt64(int64(m.Usage.CompletionTokens)))
	in.Add(in, out).Quo(in, big.NewRat(1_000_000, 1))
	value := in.FloatString(8)
	return &value
}

// SumCosts 用精确有理数汇总多次调用（可跨 cheap / flagship 不同价格表）的估算费用。
// 只要任一次调用费用未知（nil），整体返回 nil，绝不把未知当作 0。
func SumCosts(costs []*string) *string {
	if len(costs) == 0 {
		return nil
	}
	total := new(big.Rat)
	for _, c := range costs {
		if c == nil {
			return nil
		}
		r, ok := new(big.Rat).SetString(*c)
		if !ok {
			return nil
		}
		total.Add(total, r)
	}
	value := total.FloatString(8)
	return &value
}
