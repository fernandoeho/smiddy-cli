package agent

import (
	"fmt"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Usage adds up the tokens of several model calls.
type Usage struct {
	Input      int64 `json:"input"`
	CacheWrite int64 `json:"cache_write"`
	CacheRead  int64 `json:"cache_read"`
	Output     int64 `json:"output"`
}

func (u *Usage) add(usage anthropic.Usage) {
	u.Add(Usage{usage.InputTokens, usage.CacheCreationInputTokens, usage.CacheReadInputTokens, usage.OutputTokens})
}

func (u *Usage) Add(other Usage) {
	u.Input += other.Input
	u.CacheWrite += other.CacheWrite
	u.CacheRead += other.CacheRead
	u.Output += other.Output
}

// USD per million tokens at Anthropic's list prices of December 2026, with
// 5-minute cache writes. Models not listed here are reported in tokens only.
var prices = map[string]struct{ input, cacheWrite, cacheRead, output float64 }{
	"claude-fable-5-2":  {8, 10, 0.20, 40},
	"claude-opus-5-6":   {4, 5, 0.20, 20},
	"claude-sonnet-5-6": {2, 2.5, 0.10, 10},
}

// Cost estimates the price in USD. It reports false for a model with no known price.
func (u Usage) Cost(model string) (float64, bool) {
	price, ok := prices[model]
	return (float64(u.Input)*price.input + float64(u.CacheWrite)*price.cacheWrite +
		float64(u.CacheRead)*price.cacheRead + float64(u.Output)*price.output) / 1e6, ok
}

func (u Usage) String() string {
	return fmt.Sprintf("%d input, %d cache write, %d cache read, %d output tokens", u.Input, u.CacheWrite, u.CacheRead, u.Output)
}
