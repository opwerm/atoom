package model

import (
	"math"
	"math/bits"

	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
)

// SetCost puts the cost of the usage into it, from the price, rounded up: when the price and both token counts are known. It is an
// estimate, not the bill.
func SetCost(u *modelv1alpha1.Usage, p *modelv1alpha1.Price) {
	if u == nil || p == nil || u.InputTokens == nil || u.OutputTokens == nil {
		return
	}
	hi1, lo1 := bits.Mul64(u.GetInputTokens(), p.GetInputPerMillionMicros())
	hi2, lo2 := bits.Mul64(u.GetOutputTokens(), p.GetOutputPerMillionMicros())
	lo, carry := bits.Add64(lo1, lo2, 0)
	hi, over := bits.Add64(hi1, hi2, carry)
	const million = 1_000_000
	cost := uint64(math.MaxUint64)
	if over == 0 && hi < million {
		q, r := bits.Div64(hi, lo, million)
		if r != 0 && q < math.MaxUint64 {
			q++
		}
		cost = q
	}
	u.CostMicros, u.Currency = &cost, p.GetCurrency()
}
