package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cowdogmoo/squad/ollama"
	"github.com/tmc/langchaingo/llms"
)

// Exercise the tool loop through Ollama's HTTP boundary, without a model or
// an executable tool. These are the post-warning and final-request shapes.
func TestOllamaLoopFeedbackRequestRoles(t *testing.T) {
	t.Parallel()
	for _, think := range []bool{false, true} {
		t.Run(fmt.Sprintf("think=%v", think), func(t *testing.T) {
			t.Parallel()
			for _, final := range []bool{false, true} {
				t.Run(fmt.Sprintf("final=%v", final), func(t *testing.T) {
					type message struct {
						Role     string `json:"role"`
						Content  string `json:"content"`
						ToolName string `json:"tool_name"`
					}
					type request struct {
						Think    bool      `json:"think"`
						Messages []message `json:"messages"`
					}
					requests := make(chan request, loopMaxRepeats+2)
					calls := 0
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var req request
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Error(err)
							http.Error(w, "invalid request", 400)
							return
						}
						select {
						case requests <- req:
						default:
							t.Error("unexpected extra request")
							http.Error(w, "unexpected request", 500)
							return
						}
						calls++
						w.Header().Set("Content-Type", "application/json")
						if final || calls > loopMaxRepeats {
							_, _ = fmt.Fprint(w, `{"message":{"role":"assistant","content":"finished"},"done":true}`)
						} else {
							_, _ = fmt.Fprint(w, `{"message":{"role":"assistant","tool_calls":[{"function":{"name":"lookup","arguments":{}}}]},"done":true}`)
						}
					}))
					defer server.Close()
					llm := ollama.New(server.URL, "qwen3.8:27b", 65536, ollama.WithThink(think))
					ctx := InitEditsOptional(context.Background())
					feedback := loopNudgeMessage
					wantResult := "same result"
					if final {
						feedback = "You have reached the maximum number of tool-calling iterations. Produce your final structured output now based on all the data you have collected. Do NOT request any tool calls."
						wantResult = repeatNudgeMessage
						history := appendToolResults(buildInitialMessages("sys", "user", false), []llms.ToolCall{{ID: "call", FunctionCall: &llms.FunctionCall{Name: "lookup", Arguments: `{}`}}}, wantResult, false)
						if _, err := finishToolLoop(ctx, llm, history, "", 1, nil, nil, 0); err != nil {
							t.Fatal(err)
						}
					} else {
						handlers := map[string]Handler{"lookup": {Call: func(context.Context, []byte) (string, error) { return wantResult, nil }}}
						_, _, err, done := toolLoop(ctx, llm, buildInitialMessages("sys", "user", false), handlers, loopMaxRepeats+1, RunWithToolsConfig{RepeatNudges: 1}, nil)
						if err != nil || !done {
							t.Fatalf("loop err=%v done=%v", err, done)
						}
					}
					count := 1
					if !final {
						count = loopMaxRepeats + 1
					}
					if len(requests) != count {
						t.Fatalf("requests = %d, want %d", len(requests), count)
					}
					var req request
					for i := 0; i < count; i++ {
						req = <-requests
					}
					if req.Think != think {
						t.Fatalf("think=%v, want %v", req.Think, think)
					}
					last := req.Messages[len(req.Messages)-1]
					if think {
						if last.Role != "tool" || last.ToolName != "lookup" || last.Content != wantResult+"\n\n"+feedback {
							t.Fatalf("thinking feedback = %+v", last)
						}
					} else {
						if last.Role != "user" || last.Content != feedback {
							t.Fatalf("feedback = %+v, want separate user instruction", last)
						}
						previous := req.Messages[len(req.Messages)-2]
						if previous.Role != "tool" || previous.ToolName != "lookup" || previous.Content != wantResult {
							t.Fatalf("tool result changed: %+v", previous)
						}
					}
				})
			}
		})
	}
}
