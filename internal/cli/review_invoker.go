package cli

import (
	"context"

	"github.com/mshykov/local-review/internal/agents"
)

// NewReviewInvoker is NewInvoker for the review fan-out and for the bench
// that replays it. A CLI agent builds its review prompt itself
// (buildReviewPrompt: the pack plus multiLLMOutputOverride's markdown /
// severity-heading format), but an HTTP provider agent sent the pack bare,
// so it was never asked for the ## Critical Issues / ## Major Issues
// sections the merger and the exit gate read. The returned invoker gives a
// provider the same system prompt a CLI agent builds — including
// buildReviewPrompt's generic fallback when the pack is empty — and CLI
// agents are returned unwrapped (wrapping them would repeat the
// instruction).
//
// Audit keeps NewInvoker on purpose: its packs prescribe their own
// "[severity] path:line" output format, which this instruction would
// contradict, and a provider audit parses fine without it. RunPrompt
// (merge, readiness probes) passes through untouched.
func NewReviewInvoker(llm LLM) Invoker {
	inv := NewInvoker(llm)
	if inv == nil || llm.BaseURL == "" {
		return inv
	}
	return reviewFormatted{inv}
}

// reviewFormatted wraps a provider invoker so Review sends the system
// prompt a CLI agent builds for itself.
type reviewFormatted struct{ Invoker }

func (r reviewFormatted) Review(ctx context.Context, systemPrompt, diff string) (string, agents.TokenUsage, error) {
	return r.Invoker.Review(ctx, buildReviewPrompt(systemPrompt), diff)
}

var _ Invoker = reviewFormatted{}
