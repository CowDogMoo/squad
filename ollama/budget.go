package ollama

import (
	"context"
	"encoding/json"
	"math"
	"strings"

	"github.com/cowdogmoo/squad/logging"
	"github.com/tmc/langchaingo/llms"
)

const (
	// defaultBytesPerToken is the bytes-per-token ratio a client starts
	// with. It is deliberately low. Squad cannot run the model's tokenizer,
	// and undercounting is the costly direction: Ollama silently drops the
	// oldest tokens of an over-long prompt, which starts with the system
	// prompt. calibrate lowers a client's ratio further when Ollama's own
	// count shows its content is denser.
	defaultBytesPerToken = 2.5

	// minBytesPerToken is the lowest ratio calibrate settles on.
	minBytesPerToken = 1.0

	// calibrationMinTokens is the smallest prompt calibrate learns from.
	// In a shorter one the chat template's fixed framing outweighs the
	// content and would skew the ratio.
	calibrationMinTokens = 1024

	// headroomDivisor sets the share of num_ctx (one tenth) that
	// ContextBudget leaves unused on top of the reply budget, to absorb
	// estimate error.
	headroomDivisor = 10

	// nearFullDivisor sets how close to num_ctx (within one twentieth) a
	// prompt_eval_count must come for calibrate to warn.
	nearFullDivisor = 20

	// messageOverheadTokens covers the chat template's per-message framing.
	messageOverheadTokens = 4

	// replyShareDivisor sets the share of num_ctx (one eighth) that
	// replyBudget gives the reply of a client with thinking off. At the
	// default window of 32768 tokens that is 4096, enough for a long tool
	// call such as a whole-file write, and with the headroom it leaves more
	// than three quarters of the window to the prompt.
	replyShareDivisor = 8

	// thinkingReplyShareDivisor sets that share (one quarter) for a client
	// with thinking on. Reasoning tokens count against num_predict, so the
	// reply gets twice the room: as much again for the reasoning as for the
	// answer or tool call that has to follow it. A smaller share lets a
	// model such as qwen3 spend the whole reply reasoning and stop with
	// done_reason=length before it answers.
	thinkingReplyShareDivisor = 4
)

// replyBudget returns how many tokens the model's reply may take. It is the
// single rule for the reply: buildChatRequest sends it as num_predict, and
// ContextBudget sets the same amount aside, so the prompt squad keeps and the
// reply Ollama may write always fit num_ctx together. The budget is a fixed
// share of num_ctx, which keeps most of the window for the prompt however
// large the caller's cap is, and it never exceeds maxTokens when the caller
// set one. A client with no num_ctx has no window to share out and passes
// maxTokens through.
func (o *LLM) replyBudget(maxTokens int) int {
	if o.numCtx <= 0 {
		return maxTokens
	}
	budget := o.replyShare()
	if maxTokens > 0 {
		budget = min(budget, maxTokens)
	}
	return budget
}

// replyShare returns the reply's share of num_ctx: an eighth, or a quarter
// with thinking on.
func (o *LLM) replyShare() int {
	if o.think {
		return o.numCtx / thinkingReplyShareDivisor
	}
	return o.numCtx / replyShareDivisor
}

// ContextBudget returns how many prompt tokens the messages of a request made
// with options may hold, and a function that estimates how many tokens
// messages hold. Ollama cuts a prompt that outgrows num_ctx from the front,
// which loses the system prompt and agent instructions, so the agent loop
// compacts its conversation to this budget before each request. The budget
// is num_ctx less the reply budget, the tool definitions, and a tenth of the
// window as headroom for estimate error. Both results use the client's
// current bytes-per-token ratio, which calibrate keeps in step with the
// prompt_eval_count Ollama reports. A client with no num_ctx has no window to
// keep to and reports the largest budget there is. A conversation the client
// cannot convert is estimated as empty; GenerateContent returns the
// conversion error for it.
func (o *LLM) ContextBudget(options ...llms.CallOption) (int, func([]llms.MessageContent) int) {
	opts := llms.CallOptions{}
	for _, opt := range options {
		opt(&opts)
	}
	bytesPerToken := o.currentBytesPerToken()
	estimate := func(messages []llms.MessageContent) int {
		chatMsgs, err := convertMessages(messages)
		if err != nil {
			return 0
		}
		return estimateTokensForModel(o.model, o.think, chatMsgs, bytesPerToken)
	}
	if o.numCtx <= 0 {
		return math.MaxInt, estimate
	}
	req := o.buildChatRequest(nil, opts)
	budget := o.numCtx - o.replyBudget(opts.MaxTokens) - o.numCtx/headroomDivisor - tokensFor(jsonBytes(req.Tools), bytesPerToken)
	return budget, estimate
}

// currentBytesPerToken returns the client's current bytes-per-token estimate.
func (o *LLM) currentBytesPerToken() float64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.bytesPerToken
}

// calibrate checks squad's estimate against promptTokens, the
// prompt_eval_count Ollama reported for req. It warns when the prompt filled,
// or nearly filled, num_ctx, which is where Ollama starts dropping the oldest
// tokens. When the prompt held more tokens than the client's bytes-per-token
// ratio predicts, it lowers the ratio so later estimates run higher and the
// agent loop compacts sooner. The ratio is never raised.
func (o *LLM) calibrate(ctx context.Context, req chatRequest, promptTokens int) {
	if o.numCtx <= 0 || promptTokens <= 0 {
		return
	}
	if promptTokens >= o.numCtx-o.numCtx/nearFullDivisor {
		logging.WarnContext(ctx, "ollama: prompt_eval_count=%d is at or near num_ctx=%d, so Ollama may have dropped the oldest part of the prompt; raise --num-ctx",
			promptTokens, o.numCtx)
	}
	if promptTokens < calibrationMinTokens {
		return
	}
	sent := promptBytes(req)
	observed := max(float64(sent)/float64(promptTokens), minBytesPerToken)

	o.mu.Lock()
	previous := o.bytesPerToken
	if observed < previous {
		o.bytesPerToken = observed
	}
	o.mu.Unlock()

	if observed < previous {
		logging.InfoContext(ctx, "ollama: %d prompt bytes were %d tokens; estimating %.2f bytes per token from now on, down from %.2f",
			sent, promptTokens, observed, previous)
	}
}

// estimateTokensForModel estimates the prompt tokens msgs will occupy once
// Ollama renders them for model with think enabled or disabled.
func estimateTokensForModel(model string, think bool, msgs []ollamaMessage, bytesPerToken float64) int {
	lastUser := lastUserIndex(msgs)
	preserveAll := alwaysPreservesThinking(model)
	total := 0
	for i, m := range msgs {
		includeThinking := m.Role == "assistant" && (preserveAll || (think && i > lastUser))
		total += messageTokens(m, includeThinking, bytesPerToken)
	}
	return total
}

// messageTokens estimates the prompt tokens one message will occupy.
func messageTokens(m ollamaMessage, includeThinking bool, bytesPerToken float64) int {
	return tokensFor(messageBytes(m, includeThinking), bytesPerToken) + messageOverheadTokens
}

// tokensFor estimates the tokens n bytes of prompt occupy, rounded up.
func tokensFor(n int, bytesPerToken float64) int {
	return int(math.Ceil(float64(n) / bytesPerToken))
}

// promptBytes counts the bytes of req that actually reach Ollama's rendered
// prompt: the tool definitions plus each message's rendered fields.
func promptBytes(req chatRequest) int {
	lastUser := lastUserIndex(req.Messages)
	preserveAll := alwaysPreservesThinking(req.Model)
	n := jsonBytes(req.Tools)
	for i, m := range req.Messages {
		includeThinking := m.Role == "assistant" && (preserveAll || (req.Think && i > lastUser))
		n += messageBytes(m, includeThinking)
	}
	return n
}

// messageBytes counts the bytes of m that reach the prompt. Reasoning is
// included only when Ollama's renderer for the request will emit it, trimmed
// the way Ollama's renderers trim outer whitespace from thinking blocks.
func messageBytes(m ollamaMessage, includeThinking bool) int {
	n := len(m.Content)
	if includeThinking {
		n += len(strings.TrimSpace(m.Thinking))
	}
	if len(m.ToolCalls) > 0 {
		n += jsonBytes(m.ToolCalls)
	}
	return n
}

// lastUserIndex returns the index of the latest user-role message in msgs, or
// -1 when there is none. Most Ollama thinking renderers (qwen3, qwen3.5,
// qwen3-vl, deepseek3, gemma4, lfm3, nemotron) drop assistant Thinking on
// turns before the latest user message, whereas preserve_thinking renderers
// (see alwaysPreservesThinking) render it on every assistant turn.
func lastUserIndex(msgs []ollamaMessage) int {
	last := -1
	for i, m := range msgs {
		if m.Role == "user" {
			last = i
		}
	}
	return last
}

// alwaysPreservesThinking reports whether Ollama's renderer for model renders
// assistant Thinking on every turn in history, even before a later user turn
// (such as a --resume wrap-up prompt) or when think is off. In Ollama 0.40.22,
// qwen4 (preserve_thinking=true), qwen3.8 (alwaysRenderAssistantThinkBlock),
// glm-4.7, and mimo keep all prior assistant Thinking blocks in the prompt.
func alwaysPreservesThinking(model string) bool {
	base := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	for _, prefix := range []string{"qwen4", "qwen3.8", "glm-4.7", "mimo"} {
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	return false
}

// jsonBytes returns the size of v once serialized.
func jsonBytes(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}
