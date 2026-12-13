package tools

import (
	"context"
	"strings"

	"github.com/cowdogmoo/squad/logging"
	"github.com/tmc/langchaingo/llms"
)

// callsKey identifies a batch of tool calls by name and arguments after
// intra-turn deduplication and per-turn capping, so a batch resent unchanged
// (or with duplicate copies of the same call) has the same key. It is empty
// when calls is empty or any call has no function call.
func callsKey(calls []llms.ToolCall) string {
	if len(calls) == 0 || hasNilFunctionCall(calls) {
		return ""
	}
	var sb strings.Builder
	for _, call := range effectiveCalls(calls) {
		sb.WriteString(call.FunctionCall.Name)
		sb.WriteString(":")
		sb.WriteString(call.FunctionCall.Arguments)
		sb.WriteString("\n")
	}
	return sb.String()
}

// blockCalls records calls as blocked so resending them later — even after
// running a different call in between — answers without executing them. The
// block lasts until a successful edit, which can change what the call returns.
func (st *loopState) blockCalls(calls []llms.ToolCall) {
	key := callsKey(calls)
	if key == "" {
		return
	}
	if st.blocked == nil {
		st.blocked = make(map[string]int)
	}
	if _, exists := st.blocked[key]; !exists {
		st.blocked[key] = 0
	}
}

// answerBlocked answers calls that resend any call batch blocked earlier in
// this pass without running them, and reports whether it did. Blocked calls
// stay blocked when another call runs; only a successful edit lifts them.
// Resending a blocked call loopMaxRepeats times stops the loop with
// ErrLoopDetected.
func (st *loopState) answerBlocked(ctx context.Context, messages []llms.MessageContent, content string, calls []llms.ToolCall, thinking ...llms.ThinkingContent) ([]llms.MessageContent, stepResult, bool) {
	if len(st.blocked) == 0 {
		return messages, stepResult{}, false
	}
	key := callsKey(calls)
	hits, blocked := st.blocked[key]
	if key == "" || !blocked {
		return messages, stepResult{}, false
	}
	hits++
	st.blocked[key] = hits
	if hits >= loopMaxRepeats {
		logging.InfoContext(ctx, "loop detected: model resent a call it was told will not run %d times, stopping", hits)
		return messages, stepResult{kind: stepStop, err: ErrLoopDetected}, true
	}
	logging.InfoContext(ctx, "model resent the looping call; answering without running it (%d of %d)", hits, loopMaxRepeats-1)
	messages = appendToolCallMessage(messages, content, calls, ctx, thinking...)
	messages = appendToolResults(messages, calls, repeatNudgeMessage, st.cfg.SplitToolResults)
	return messages, stepResult{kind: stepNext}, true
}
