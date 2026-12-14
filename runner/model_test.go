package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cowdogmoo/squad/agent"
	"github.com/cowdogmoo/squad/config"
	"github.com/cowdogmoo/squad/executor"
	"github.com/cowdogmoo/squad/mcp"
	"github.com/cowdogmoo/squad/metrics"
	"github.com/cowdogmoo/squad/responses"
	"github.com/cowdogmoo/squad/session"
	"github.com/cowdogmoo/squad/skill"
	"github.com/cowdogmoo/squad/tools"
	"github.com/tmc/langchaingo/llms"
)

func TestApplyReadOnlyMode(t *testing.T) {
	t.Parallel()
	if tools.IsReadOnlyMode(applyReadOnlyMode(context.Background(), "edit")) {
		t.Fatal("edit mode must not enable the readonly gate")
	}
	if tools.IsReadOnlyMode(applyReadOnlyMode(context.Background(), "")) {
		t.Fatal("empty mode must not enable the readonly gate")
	}
	if !tools.IsReadOnlyMode(applyReadOnlyMode(context.Background(), "readonly")) {
		t.Fatal("readonly mode must enable the readonly gate")
	}
	if !tools.IsReadOnlyMode(applyReadOnlyMode(context.Background(), "plan")) {
		t.Fatal("plan mode must enable the readonly gate (a plan run changes nothing)")
	}
}

func TestApplyEditRestrictions(t *testing.T) {
	t.Parallel()
	ctx := applyEditRestrictions(context.Background(), &agent.Bundle{})
	if tools.IsCommentsOnlyMode(ctx) || tools.IsASCIIOnlyMode(ctx) {
		t.Fatal("plain bundle must not arm edit restrictions")
	}

	// Composed stages reach InvokeModel without initRunContext, so the
	// chokepoint must arm the gates from the bundle alone.
	ctx = applyEditRestrictions(context.Background(), &agent.Bundle{CommentsOnly: true, ASCIIOnly: true})
	if !tools.IsCommentsOnlyMode(ctx) {
		t.Error("comments-only bundle must arm the comments gate")
	}
	if !tools.IsASCIIOnlyMode(ctx) {
		t.Error("ascii-only bundle must arm the ascii gate")
	}

	// Leaf runs arrive already armed via initRunContext; re-applying must
	// be a no-op, not an error or duplicate arming.
	armed := tools.InitCommentsOnlyMode(context.Background())
	if got := applyEditRestrictions(armed, &agent.Bundle{CommentsOnly: true}); !tools.IsCommentsOnlyMode(got) {
		t.Error("already-armed ctx must stay armed")
	}
}

// TestApplyEditsOptional checks that only an explicit choice turns off the
// edit-pressure guards: the caller's EditsOptional, or a remote-only agent.
// Options that leave RequireActionable unset, as the routine daemon's do,
// must keep them.
func TestApplyEditsOptional(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		opts         *RunOptions
		bundle       *agent.Bundle
		wantOptional bool
	}{
		{"nothing set keeps the guards", &RunOptions{}, &agent.Bundle{}, false},
		{"require-actionable keeps the guards", &RunOptions{RequireActionable: true}, &agent.Bundle{}, false},
		{"explicit edits-optional turns them off", &RunOptions{EditsOptional: true}, &agent.Bundle{}, true},
		{"remote-only agent turns them off", &RunOptions{}, &agent.Bundle{RemoteOnly: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := applyEditsOptional(context.Background(), tt.opts, tt.bundle)
			if got := tools.EditsOptional(ctx); got != tt.wantOptional {
				t.Errorf("EditsOptional = %v, want %v", got, tt.wantOptional)
			}
			if got := tools.EditsExpected(ctx); got == tt.wantOptional {
				t.Errorf("EditsExpected = %v, want %v", got, !tt.wantOptional)
			}
		})
	}
}

// TestInvokeModelEditsOptional is the regression test for the edit-pressure
// guards staying on for composed stages and Task children, which reach
// InvokeModel without ExecuteRun. An agent that only probes spends seven
// iterations without an edit, enough for two "start editing" nudges. Called
// the way a stage or a Task child is, InvokeModel must spare it those when
// the run was started with --require-actionable=false or the agent is
// remote-only, and must still send them otherwise.
func TestInvokeModelEditsOptional(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		opts       RunOptions
		bundle     agent.Bundle
		wantNudged bool
		wantUsers  int
	}{
		{"no explicit choice keeps the guards", RunOptions{}, agent.Bundle{}, true, 3},
		{"thinking on keeps tool feedback", RunOptions{OllamaThink: true}, agent.Bundle{}, true, 1},
		{"--require-actionable=false", RunOptions{EditsOptional: true}, agent.Bundle{}, false, 1},
		{"remote-only agent", RunOptions{}, agent.Bundle{RemoteOnly: true}, false, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const probes = 7
			calls := 0
			model := &fakeOllamaAgent{bytesPerToken: 4}
			model.script = func([]probeMessage) (string, string) {
				if calls == probes {
					return "", "done"
				}
				calls++
				return fmt.Sprintf("missing-%d.txt", calls), ""
			}
			srv := httptest.NewServer(model)
			defer srv.Close()

			opts := tt.opts
			opts.Provider = "ollama"
			opts.Model = "qwen3"
			opts.BaseURL = srv.URL
			opts.MaxIterations = probes + 5
			bundle := tt.bundle
			bundle.System = "You map web applications."
			bundle.User = "Map the target."
			bundle.WorkDir = t.TempDir()
			bundle.DisableTask = true

			response, _, err := InvokeModel(context.Background(), &opts, &bundle)
			if err != nil {
				t.Fatalf("InvokeModel() error = %v", err)
			}
			if response != "done" {
				t.Fatalf("response = %q, want done", response)
			}
			requests := model.received()
			last := requests[len(requests)-1]
			prompts := 0
			nudged := false
			for _, m := range last.Messages {
				if m.Role == "user" {
					prompts++
				}
				if strings.Contains(m.Content, "[PROGRESS CHECK]") {
					nudged = true
				}
			}
			if prompts != tt.wantUsers {
				t.Fatalf("the last request carries %d user messages, want %d", prompts, tt.wantUsers)
			}
			if nudged != tt.wantNudged {
				t.Fatalf("the last request nudged = %v, want %v", nudged, tt.wantNudged)
			}
		})
	}
}

func TestLoadResumeTranscript(t *testing.T) {
	t.Run("no resume id returns nil", func(t *testing.T) {
		t.Parallel()
		if got := loadResumeTranscript(context.Background(), &RunOptions{}); got != nil {
			t.Fatalf("fresh run must return nil, got %v", got)
		}
	})

	t.Run("resume without session logger returns nil", func(t *testing.T) {
		t.Parallel()
		if got := loadResumeTranscript(context.Background(), &RunOptions{ResumeID: "s1"}); got != nil {
			t.Fatalf("no logger on ctx must return nil, got %v", got)
		}
	})

	newLoggerCtx := func(t *testing.T) (context.Context, *session.Logger) {
		t.Helper()
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		logger, err := session.New(t.TempDir(), "", "agent", "anthropic", "claude", "prompt")
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		t.Cleanup(func() { _ = logger.Close() })
		return session.WithLogger(context.Background(), logger), logger
	}

	t.Run("resume replays persisted transcript", func(t *testing.T) {
		ctx, logger := newLoggerCtx(t)
		prior := []llms.MessageContent{
			{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: "earlier"}}},
		}
		if err := tools.SaveTranscript(logger.Dir(), prior); err != nil {
			t.Fatalf("SaveTranscript: %v", err)
		}
		if got := loadResumeTranscript(ctx, &RunOptions{ResumeID: logger.SessionID()}); len(got) != 1 {
			t.Fatalf("expected 1 replayed message, got %d", len(got))
		}
	})

	t.Run("resume with no transcript returns nil", func(t *testing.T) {
		ctx, logger := newLoggerCtx(t)
		if got := loadResumeTranscript(ctx, &RunOptions{ResumeID: logger.SessionID()}); got != nil {
			t.Fatalf("missing transcript must return nil, got %v", got)
		}
	})

	t.Run("resume with corrupt transcript returns nil", func(t *testing.T) {
		ctx, logger := newLoggerCtx(t)
		if err := os.WriteFile(filepath.Join(logger.Dir(), tools.TranscriptFile), []byte("{not json"), 0o600); err != nil {
			t.Fatalf("seed corrupt transcript: %v", err)
		}
		if got := loadResumeTranscript(ctx, &RunOptions{ResumeID: logger.SessionID()}); got != nil {
			t.Fatalf("corrupt transcript must return nil, got %v", got)
		}
	})
}

func TestNormalizeProvider(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"OpenAI", " OpenAI ", "openai"},
		{"ollama with spaces", " ollama ", "ollama"},
		{"empty", "", ""},
		{"GEMINI with spaces", "  GEMINI  ", "gemini"},
		{"already lowercase", "openai", "openai"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := normalizeProvider(tt.input); got != tt.want {
				t.Fatalf("normalizeProvider(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestIsOpenAICompatProvider(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		provider string
		want     bool
	}{
		{"empty", "", true},
		{"openai", "openai", true},
		{"ollama", "ollama", false},
		{"anthropic", "anthropic", false},
		{"openai-compat", "openai-compat", true},
		{"nvidia", "nvidia", false},
		{"databricks", "databricks", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isOpenAICompatProvider(tt.provider); got != tt.want {
				t.Fatalf("isOpenAICompatProvider(%q) = %v, want %v", tt.provider, got, tt.want)
			}
		})
	}
}

func TestBuildCallOpts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		opts        *RunOptions
		provider    string
		temperature float64
		maxTokens   int
		wantLen     int
	}{
		{"openai with temp only", &RunOptions{}, "openai", 0.3, 0, 1},
		{"ollama with temp and max", &RunOptions{}, "ollama", 0.3, 100, 2},
		{"openai legacy max tokens", &RunOptions{OpenAICompatMax: true}, "openai", -1, 200, 2},
		{"openai max completion tokens", &RunOptions{}, "openai", 0.0, 300, 2},
		{"negative temp skips temp opt", &RunOptions{}, "openai", -1, 0, 0},
		{"anthropic with temp and max", &RunOptions{}, "anthropic", 0.5, 2048, 3},
		{"anthropic no max tokens", &RunOptions{}, "anthropic", 0.5, 0, 2},
		{"streaming adds func", &RunOptions{Stream: true}, "openai", 0.3, 0, 2},
		{"streaming with anthropic", &RunOptions{Stream: true}, "anthropic", 0.5, 2048, 4},
		// openai-compat uses the legacy max_tokens field (useLegacy=true because provider!="openai")
		{"openai-compat with max tokens", &RunOptions{}, "openai-compat", 0.3, 200, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := buildCallOpts(tt.opts, tt.provider, tt.temperature, tt.maxTokens)
			if len(got) != tt.wantLen {
				t.Fatalf("buildCallOpts() len = %d, want %d", len(got), tt.wantLen)
			}
		})
	}
}

func TestModelRequiresTemperatureOne(t *testing.T) {
	t.Parallel()
	tests := []struct {
		model string
		want  bool
	}{
		{"claude-opus-4-7", true},
		{"claude-opus-4.7", true},
		{"claude-opus-4-8", true},
		{"claude-opus-4.8", true},
		{"  CLAUDE-OPUS-4-7  ", true},
		{"claude-sonnet-4-6", false},
		{"claude-opus-4-6", false},
		{"gpt-5", false},
		{"gpt-4.1-mini", false},
		{"qwen3-coder:30b", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			t.Parallel()
			if got := modelRequiresTemperatureOne(tt.model); got != tt.want {
				t.Fatalf("modelRequiresTemperatureOne(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

func TestBuildLLMVariants(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		provider string
		model    string
		opts     *RunOptions
		wantType string
		wantErr  bool
	}{
		{"ollama", "ollama", "mistral", &RunOptions{}, "*ollama.LLM", false},
		{"openai", "openai", "gpt-4o", &RunOptions{APIKey: "token"}, "*openai.LLM", false},
		{"anthropic", "anthropic", "claude-3", &RunOptions{APIKey: "token"}, "*anthropic.LLM", false},
		{"gemini", "gemini", "gemini-2.0-flash", &RunOptions{APIKey: "token"}, "*runner.geminiLLM", false},
		{"unknown provider", "unknown", "model", &RunOptions{}, "", true},
		{
			"openai-compat/deepinfra",
			"openai-compat",
			"meta-llama/Meta-Llama-3-70B-Instruct",
			&RunOptions{
				APIKey:  "di_abc123",
				BaseURL: "https://api.deepinfra.com/v1/openai",
			},
			"*openai.LLM",
			false,
		},
		{
			"openai-compat/nvidia-nim",
			"openai-compat",
			"nvidia/llama-3.1-nemotron-70b-instruct",
			&RunOptions{
				APIKey:  "nvapi-test-key",
				BaseURL: "https://integrate.api.nvidia.com/v1",
			},
			"*openai.LLM",
			false,
		},
		// "openai-compat/no-api-key fails at construction" lives in its own
		// non-parallel TestBuildLLM_OpenAICompatNoAPIKey because it needs t.Setenv
		// to clear ambient OPENAI_API_KEY / OPENAI_COMPAT_API_KEY — which
		// conflicts with this table's parallel subtests.
		{
			"openai-compat/missing base-url",
			"openai-compat",
			"meta-llama/Meta-Llama-3-70B-Instruct",
			&RunOptions{APIKey: "somekey"},
			"",
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			model, err := buildLLM(context.Background(), tt.opts, tt.provider, tt.model)
			if (err != nil) != tt.wantErr {
				t.Fatalf("buildLLM() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if got := fmt.Sprintf("%T", model); got != tt.wantType {
					t.Fatalf("expected %s, got %s", tt.wantType, got)
				}
			}
		})
	}
}

func TestBuildOpenAICompatLLM(t *testing.T) {
	t.Parallel()
	opts := &RunOptions{
		APIKey:     "token",
		BaseURL:    "https://example.com",
		Org:        "org",
		APIVersion: "2024-01-01",
		APIType:    "azure",
	}
	model, err := buildOpenAICompatLLM(opts, "openai", "gpt-4o")
	if err != nil || model == nil {
		t.Fatalf("buildOpenAICompatLLM() error = %v", err)
	}
}

// TestBuildLLM_OpenAICompatNoAPIKey covers the case where neither an explicit
// APIKey nor a fallback OPENAI_API_KEY / OPENAI_COMPAT_API_KEY env var is
// present. langchaingo validates key presence at construction, so the call
// must error. Lives outside TestBuildLLMVariants because t.Setenv is
// incompatible with that table's parallel subtests.
func TestBuildLLM_OpenAICompatNoAPIKey(t *testing.T) {
	// Setenv requires no t.Parallel.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_COMPAT_API_KEY", "")
	opts := &RunOptions{BaseURL: "http://localhost:8000/v1"}
	if _, err := buildLLM(context.Background(), opts, "openai-compat", "some-model"); err == nil {
		t.Fatal("expected error when no API key is set")
	}
}

func TestBuildOpenAICompatLLMEnvFallback(t *testing.T) {
	// t.Setenv must run before any subtests — the outer test is intentionally
	// sequential, and subtests must NOT call t.Parallel() here, as that would
	// race with the env var set by the parent.
	t.Setenv("OPENAI_COMPAT_API_KEY", "compat-key-from-env")

	t.Run("openai-compat picks up env var when no explicit key", func(t *testing.T) {
		opts := &RunOptions{BaseURL: "https://integrate.api.nvidia.com/v1"}
		model, err := buildOpenAICompatLLM(opts, "openai-compat", "nvidia/llama-3.1-nemotron-70b-instruct")
		if err != nil || model == nil {
			t.Fatalf("buildOpenAICompatLLM() error = %v", err)
		}
	})

	t.Run("openai provider does not consume OPENAI_COMPAT_API_KEY", func(t *testing.T) {
		// With OPENAI_COMPAT_API_KEY set but OPENAI_API_KEY absent, the openai
		// provider must error — proving it does not fall back to the compat key.
		t.Setenv("OPENAI_API_KEY", "")
		opts := &RunOptions{BaseURL: "https://example.com"}
		_, err := buildOpenAICompatLLM(opts, "openai", "gpt-4o")
		if err == nil {
			t.Fatal("expected error: openai provider should not consume OPENAI_COMPAT_API_KEY")
		}
	})
}

func TestBuildAnthropicLLM(t *testing.T) {
	t.Parallel()
	opts := &RunOptions{APIKey: "token", BaseURL: "https://example.com"}
	model, err := buildAnthropicLLM(opts, "claude-3")
	if err != nil || model == nil {
		t.Fatalf("buildAnthropicLLM() error = %v", err)
	}
}

func TestBuildGeminiLLM(t *testing.T) {
	t.Parallel()
	opts := &RunOptions{APIKey: "test-key"}
	model, err := buildGeminiLLM(context.Background(), opts, "gemini-2.0-flash")
	if err != nil {
		t.Fatalf("buildGeminiLLM() error = %v", err)
	}
	if model == nil {
		t.Fatal("expected non-nil model")
	}
}

func TestBuildNativeOllamaLLM(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		opts *RunOptions
	}{
		{"defaults", &RunOptions{}},
		{"custom", &RunOptions{BaseURL: "http://custom:11434", NumCtx: 65536}},
		{"thinking on", &RunOptions{OllamaThink: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			llm := buildNativeOllamaLLM(tt.opts, "llama3")
			if llm == nil {
				t.Fatal("buildNativeOllamaLLM returned nil")
			}
			if got := fmt.Sprintf("%T", llm); got != "*ollama.LLM" {
				t.Fatalf("type = %s, want *ollama.LLM", got)
			}
		})
	}
}

// TestBuildNativeOllamaLLMAppliesTimeout checks that RunOptions.OllamaTimeout
// reaches the Ollama client: a reply slower than the timeout fails the call.
func TestBuildNativeOllamaLLMAppliesTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	llm := buildNativeOllamaLLM(&RunOptions{BaseURL: srv.URL, OllamaTimeout: 50 * time.Millisecond}, "llama3")
	msgs := []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "hi")}
	_, err := llm.GenerateContent(context.Background(), msgs)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want a timeout", err)
	}
}

func TestCallLangChainLLMWithOllama(t *testing.T) {
	t.Parallel()
	reqErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			reqErr <- fmt.Errorf("unexpected path: %s", r.URL.Path)
			return
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			reqErr <- fmt.Errorf("decode request: %w", err)
			return
		}
		reqErr <- nil
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"mistral",
			"message":{"role":"assistant","content":"hello"},
			"done":true,
			"prompt_eval_count":1,
			"eval_count":1
		}`))
	}))
	defer server.Close()

	opts := &RunOptions{Provider: "ollama", BaseURL: server.URL, MaxIterations: 1}
	bundle := &agent.Bundle{System: "system", User: "user", WorkDir: t.TempDir()}
	ex := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}
	m := metrics.New("ollama", "mistral")
	response, err := callLangChainLLM(
		context.Background(),
		opts,
		"ollama",
		"mistral",
		bundle.System,
		bundle,
		0.4,
		0,
		opts.MaxIterations,
		nil,
		ex,
		m,
	)
	if err != nil {
		t.Fatalf("callLangChainLLM() error = %v", err)
	}
	if err := <-reqErr; err != nil {
		t.Fatalf("request error: %v", err)
	}
	if response != "hello" {
		t.Fatalf("response = %q, want hello", response)
	}
}

// TestCallLangChainLLMOpenAICompat verifies that callLangChainLLM with the
// openai-compat provider sends non-empty system and user prompts to the API.
// This is a regression guard for the CachedContent bug: before the fix,
// langchaingo's OpenAI provider silently dropped CachedContent parts, causing
// both prompts to arrive as empty strings at the backend.
func TestCallLangChainLLMOpenAICompat(t *testing.T) {
	t.Parallel()

	type msgEntry struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	type reqPayload struct {
		Messages []msgEntry `json:"messages"`
	}

	var captured reqPayload
	reqErr := make(chan error, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "chat/completions") {
			reqErr <- fmt.Errorf("unexpected path: %s", r.URL.Path)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			reqErr <- fmt.Errorf("decode request: %w", err)
			return
		}
		reqErr <- nil
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"created": 1234567890,
			"model":   "Qwen/Qwen3-Coder-480B-A35B-Instruct-Turbo",
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "code looks fine"},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15,
			},
		})
	}))
	defer server.Close()

	opts := &RunOptions{
		Provider:      "openai-compat",
		APIKey:        "di_test_key",
		BaseURL:       server.URL,
		MaxIterations: 1,
	}
	bundle := &agent.Bundle{
		System:  "You are a code reviewer.",
		User:    "Review this Go project.",
		WorkDir: t.TempDir(),
	}
	ex := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}
	m := metrics.New("openai-compat", "Qwen/Qwen3-Coder-480B-A35B-Instruct-Turbo")

	response, err := callLangChainLLM(
		context.Background(),
		opts,
		"openai-compat",
		"Qwen/Qwen3-Coder-480B-A35B-Instruct-Turbo",
		bundle.System,
		bundle,
		0.4,
		0,
		opts.MaxIterations,
		nil,
		ex,
		m,
	)
	if err != nil {
		t.Fatalf("callLangChainLLM() error = %v", err)
	}
	if err := <-reqErr; err != nil {
		t.Fatalf("request handler error: %v", err)
	}
	if response != "code looks fine" {
		t.Fatalf("response = %q, want %q", response, "code looks fine")
	}

	// Verify the system and user prompts arrived as non-empty strings.
	// With CachedContent wrapping (the bug), both would be empty ("").
	var sysMsg, userMsg *msgEntry
	for i := range captured.Messages {
		switch captured.Messages[i].Role {
		case "system":
			sysMsg = &captured.Messages[i]
		case "user":
			userMsg = &captured.Messages[i]
		}
	}
	emptyContent := func(raw json.RawMessage) bool {
		s := strings.TrimSpace(string(raw))
		return s == "" || s == `""` || s == "null"
	}
	if sysMsg == nil || emptyContent(sysMsg.Content) {
		t.Fatalf("system message missing or empty in HTTP request body — CachedContent regression? got: %v", sysMsg)
	}
	if userMsg == nil || emptyContent(userMsg.Content) {
		t.Fatalf("user message missing or empty in HTTP request body — CachedContent regression? got: %v", userMsg)
	}
}

func TestCallResponsesAPIRoundTrip(t *testing.T) {
	maxTokensCh := make(chan int, 1)
	reqErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			reqErr <- fmt.Errorf("unexpected path: %s", r.URL.Path)
			return
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			reqErr <- fmt.Errorf("decode request: %w", err)
			return
		}
		if raw, ok := payload["max_output_tokens"]; ok {
			if val, ok := raw.(float64); ok {
				maxTokensCh <- int(val)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		reqErr <- json.NewEncoder(w).Encode(map[string]any{
			"id":                  "resp-1",
			"object":              "response",
			"created_at":          0,
			"model":               "gpt-5",
			"parallel_tool_calls": false,
			"temperature":         0,
			"tool_choice":         "auto",
			"tools":               []any{},
			"top_p":               1,
			"error": map[string]any{
				"code":    "server_error",
				"message": "",
			},
			"incomplete_details": map[string]any{"reason": ""},
			"instructions":       "system",
			"metadata":           map[string]any{},
			"output": []map[string]any{
				{
					"id":     "msg-1",
					"type":   "message",
					"role":   "assistant",
					"status": "completed",
					"content": []map[string]any{
						{"type": "output_text", "text": "hello"},
					},
				},
			},
		})
	}))
	defer server.Close()

	opts := &RunOptions{APIKey: "key", BaseURL: server.URL, MaxIterations: 1}
	bundle := &agent.Bundle{System: "system", User: "user", WorkDir: t.TempDir()}
	ex2 := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}
	m := metrics.New("openai", "gpt-5")
	response, err := callResponsesAPI(
		context.Background(),
		opts,
		"gpt-5",
		"system",
		bundle,
		0.4,
		100,
		opts.MaxIterations,
		nil,
		ex2,
		m,
	)
	if err != nil {
		t.Fatalf("callResponsesAPI() error = %v", err)
	}
	if response != "hello" {
		t.Fatalf("response = %q, want hello", response)
	}
	if err := <-reqErr; err != nil {
		t.Fatalf("handler error: %v", err)
	}
	select {
	case got := <-maxTokensCh:
		if got != responses.DefaultMaxOutputTokens {
			t.Fatalf(
				"max_output_tokens = %d, want %d",
				got,
				responses.DefaultMaxOutputTokens,
			)
		}
	default:
		t.Fatalf("expected max_output_tokens in request")
	}
}

func TestBuildTaskConfigCallModel(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	agentsDir := t.TempDir()
	agentName := "child"
	agentDir := filepath.Join(agentsDir, agentName)
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := strings.Join([]string{
		"name: child",
		"version: '1.0'",
		"entrypoint: system.md",
		"wrapper: agent.md",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("WriteFile manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("system"), 0o644); err != nil {
		t.Fatalf("WriteFile system: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.md"), []byte("wrapper"), 0o644); err != nil {
		t.Fatalf("WriteFile wrapper: %v", err)
	}

	opts := &RunOptions{
		AgentsDir:     agentsDir,
		WorkingDir:    t.TempDir(),
		Provider:      "openai-responses",
		Model:         "gpt-5",
		MaxIterations: 1,
	}
	cfg := buildTaskConfig(opts)
	if cfg == nil {
		t.Fatalf("expected task config")
	}
	_, _, err := cfg.CallModel(
		context.Background(),
		agentsDir,
		agentName,
		"prompt",
		opts.WorkingDir,
		"",
	)
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "API key required") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCallModelRoutes(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		model    string
		setup    func(t *testing.T) *httptest.Server
		want     string
	}{
		{
			name:     "ollama",
			provider: "ollama",
			model:    "mistral",
			setup: func(t *testing.T) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/api/chat" {
						t.Fatalf("unexpected path: %s", r.URL.Path)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"model":"mistral","message":{"role":"assistant","content":"ok"},"done":true}`))
				}))
			},
			want: "ok",
		},
		{
			name:     "responses api",
			provider: "openai-responses",
			model:    "gpt-4o",
			setup: func(t *testing.T) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/responses" {
						t.Fatalf("unexpected path: %s", r.URL.Path)
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":                  "resp-1",
						"object":              "response",
						"created_at":          0,
						"model":               "gpt-4o",
						"parallel_tool_calls": false,
						"temperature":         0,
						"tool_choice":         "auto",
						"tools":               []any{},
						"top_p":               1,
						"error":               map[string]any{"code": "server_error", "message": ""},
						"incomplete_details":  map[string]any{"reason": ""},
						"instructions":        "system",
						"metadata":            map[string]any{},
						"output": []map[string]any{
							{
								"id":     "msg-1",
								"type":   "message",
								"role":   "assistant",
								"status": "completed",
								"content": []map[string]any{
									{"type": "output_text", "text": "ok"},
								},
							},
						},
					})
				}))
			},
			want: "ok",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := tt.setup(t)
			defer server.Close()

			opts := &RunOptions{APIKey: "key", BaseURL: server.URL, MaxIterations: 1}
			if tt.provider == "ollama" {
				opts.Provider = "ollama"
				opts.APIKey = ""
			}

			bundle := &agent.Bundle{System: "system", User: "user", WorkDir: t.TempDir()}
			ex := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}
			m := metrics.New(tt.provider, tt.model)
			got, _, err := callModel(
				context.Background(),
				opts,
				tt.provider,
				tt.model,
				bundle.System,
				bundle,
				0.4,
				0,
				nil,
				ex,
				m,
			)
			if err != nil {
				t.Fatalf("callModel() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("response = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInvokeModel_ExecutorError(t *testing.T) {
	t.Parallel()
	bundle := &agent.Bundle{
		System:  "system",
		User:    "user",
		WorkDir: t.TempDir(),
		Environment: &executor.Config{
			Type:    "quantum", // unknown executor type
			Options: map[string]string{},
		},
	}
	opts := &RunOptions{Provider: "openai", Model: "gpt-4o", APIKey: "key"}

	_, _, err := InvokeModel(context.Background(), opts, bundle)
	if err == nil {
		t.Fatal("expected error from unknown executor type")
	}
	if !strings.Contains(err.Error(), "failed to create executor") {
		t.Fatalf("error = %q, want 'failed to create executor'", err)
	}
}

func TestInvokeModel_SystemOverride(t *testing.T) {
	// This tests the system override path in InvokeModel.
	// It will fail on API call but exercises the system override code path.
	// Setenv requires no t.Parallel.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_COMPAT_API_KEY", "")
	bundle := &agent.Bundle{
		System:  "base system",
		User:    "user",
		WorkDir: t.TempDir(),
	}
	opts := &RunOptions{
		Provider: "openai-responses",
		Model:    "gpt-4o",
		System:   "extra instructions",
		// No API key → will fail at API call
	}

	_, _, err := InvokeModel(context.Background(), opts, bundle)
	if err == nil {
		t.Fatal("expected error (no API key)")
	}
	// The error should be about API key, not about system override
	if !strings.Contains(err.Error(), "API key required") {
		t.Fatalf("error = %q, want API key error", err)
	}
}

func TestCallLangChainLLMUnknownProvider(t *testing.T) {
	bundle := &agent.Bundle{System: "system", User: "user", WorkDir: t.TempDir()}
	opts := &RunOptions{Provider: "unknown"}
	ex := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}
	m := metrics.New("unknown", "model")
	_, err := callLangChainLLM(
		context.Background(),
		opts,
		"unknown",
		"model",
		bundle.System,
		bundle,
		0.2,
		0,
		opts.MaxIterations,
		nil,
		ex,
		m,
	)
	if err == nil {
		t.Fatalf("expected error")
	}
}

func TestReasoningPrefixes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		opts *RunOptions
		want []string
	}{
		{
			"nil config uses defaults",
			&RunOptions{Config: nil},
			config.Defaults().Model.ReasoningPrefixes,
		},
		{
			"empty prefixes uses defaults",
			&RunOptions{Config: &config.Config{}},
			config.Defaults().Model.ReasoningPrefixes,
		},
		{
			"custom prefixes",
			&RunOptions{Config: &config.Config{
				Model: config.ModelConfig{
					ReasoningPrefixes: []string{"o1", "o3"},
				},
			}},
			[]string{"o1", "o3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := reasoningPrefixes(tt.opts)
			if len(got) != len(tt.want) {
				t.Fatalf("reasoningPrefixes() len = %d, want %d", len(got), len(tt.want))
			}
			for i, v := range got {
				if v != tt.want[i] {
					t.Fatalf("reasoningPrefixes()[%d] = %q, want %q", i, v, tt.want[i])
				}
			}
		})
	}
}

func TestInferMaxTokens(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		maxTokens   int
		hasTaskTool bool
		explicit    bool
		want        int
	}{
		{"config value above floor with task tool", 32768, true, false, 32768},
		{"config value below floor with task tool", 1024, true, false, DefaultMaxTokensWithTask},
		{"config default with task tool", 1024, true, false, DefaultMaxTokensWithTask},
		{"config value without task tool", 2048, false, false, 2048},
		{"no override with task tool", 0, true, false, DefaultMaxTokensWithTask},
		{"no override without task tool", 0, false, false, DefaultMaxTokensLeaf},
		{"negative with task tool", -1, true, false, DefaultMaxTokensWithTask},
		{"negative without task tool", -1, false, false, DefaultMaxTokensLeaf},
		{"explicit flag below floor with task tool", 8192, true, true, 8192},
		{"explicit flag above floor with task tool", 32768, true, true, 32768},
		{"explicit flag without task tool", 2048, false, true, 2048},
		{"explicit flag left unset falls back to the floor", -1, true, true, DefaultMaxTokensWithTask},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := inferMaxTokens(tt.maxTokens, tt.hasTaskTool, tt.explicit)
			if got != tt.want {
				t.Fatalf("inferMaxTokens(%d, %v, %v) = %d, want %d", tt.maxTokens, tt.hasTaskTool, tt.explicit, got, tt.want)
			}
		})
	}
}

func TestBuildTaskConfigBudgetExhausted(t *testing.T) {
	t.Parallel()
	agentsDir := t.TempDir()
	agentName := "child"
	agentDir := filepath.Join(agentsDir, agentName)
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := "name: child\nversion: '1.0'\nentrypoint: system.md\nwrapper: agent.md\n"
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("WriteFile manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("system"), 0o644); err != nil {
		t.Fatalf("WriteFile system: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.md"), []byte("wrapper"), 0o644); err != nil {
		t.Fatalf("WriteFile wrapper: %v", err)
	}

	// Set up parent metrics with exhausted budget.
	parentMetrics := metrics.New("openai", "gpt-4o")
	parentMetrics.SetMaxCost(0.0001)
	parentMetrics.AddTokens(10_000_000, 10_000_000) // huge cost

	opts := &RunOptions{
		AgentsDir:     agentsDir,
		WorkingDir:    t.TempDir(),
		Provider:      "openai-responses",
		Model:         "gpt-4o",
		MaxIterations: 1,
		MaxCost:       1.00,
	}
	cfg := buildTaskConfig(opts)
	cfg.ParentMetrics = parentMetrics

	_, _, err := cfg.CallModel(
		context.Background(),
		agentsDir,
		agentName,
		"prompt",
		opts.WorkingDir,
		"",
	)
	if err == nil {
		t.Fatal("expected error when budget is exhausted")
	}
	if !strings.Contains(err.Error(), "budget exceeded") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCallResponsesAPIMissingKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	opts := &RunOptions{APIKey: "", MaxIterations: 1}
	bundle := &agent.Bundle{System: "system", User: "user", WorkDir: t.TempDir()}
	ex := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}

	m := metrics.New("openai", "gpt-4o")
	_, err := callResponsesAPI(
		context.Background(),
		opts,
		"gpt-4o",
		"system",
		bundle,
		0.4,
		100,
		opts.MaxIterations,
		nil,
		ex,
		m,
	)
	if err == nil || !strings.Contains(err.Error(), "API key required") {
		t.Fatalf("expected API key error, got: %v", err)
	}
}

func TestCallResponsesAPIOpenAIResponsesProvider(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                  "resp-1",
			"object":              "response",
			"created_at":          0,
			"model":               "gpt-4o",
			"parallel_tool_calls": false,
			"temperature":         0,
			"tool_choice":         "auto",
			"tools":               []any{},
			"top_p":               1,
			"error":               map[string]any{"code": "server_error", "message": ""},
			"incomplete_details":  map[string]any{"reason": ""},
			"instructions":        "system",
			"metadata":            map[string]any{},
			"output": []map[string]any{
				{
					"id":     "msg-1",
					"type":   "message",
					"role":   "assistant",
					"status": "completed",
					"content": []map[string]any{
						{"type": "output_text", "text": "ok"},
					},
				},
			},
		})
	}))
	defer server.Close()

	// Use openai-responses provider explicitly.
	opts := &RunOptions{
		APIKey:        "key",
		BaseURL:       server.URL,
		Provider:      "openai-responses",
		MaxIterations: 1,
	}
	bundle := &agent.Bundle{System: "system", User: "user", WorkDir: t.TempDir()}
	ex := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}

	m := metrics.New("openai-responses", "gpt-4o")
	response, err := callResponsesAPI(
		context.Background(),
		opts,
		"gpt-4o",
		"system",
		bundle,
		0.4,
		4096,
		opts.MaxIterations,
		nil,
		ex,
		m,
	)
	if err != nil {
		t.Fatalf("callResponsesAPI() error = %v", err)
	}
	if response != "ok" {
		t.Fatalf("response = %q, want ok", response)
	}
	if m == nil {
		t.Fatal("expected non-nil metrics")
	}
}

func TestCallLangChainLLMWithTaskConfig(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"mistral","message":{"role":"assistant","content":"partial"},"done":true}`))
	}))
	defer server.Close()

	opts := &RunOptions{Provider: "ollama", BaseURL: server.URL, MaxIterations: 1, MaxCost: 1.00}
	bundle := &agent.Bundle{System: "system", User: "user", WorkDir: t.TempDir()}
	ex := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}

	// Pass a non-nil TaskConfig to exercise the ParentMetrics assignment path.
	taskCfg := &tools.TaskConfig{}
	m := metrics.New("ollama", "mistral")
	response, err := callLangChainLLM(
		context.Background(),
		opts,
		"ollama",
		"mistral",
		bundle.System,
		bundle,
		0.4,
		0,
		opts.MaxIterations,
		taskCfg,
		ex,
		m,
	)
	if err != nil {
		t.Fatalf("callLangChainLLM() error = %v", err)
	}
	if response != "partial" {
		t.Fatalf("response = %q, want partial", response)
	}
	// The function should have set ParentMetrics on the taskCfg.
	if taskCfg.ParentMetrics == nil {
		t.Fatal("taskCfg.ParentMetrics should be set by callLangChainLLM")
	}
}

func TestConvertMCPHandlers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		handlers []mcp.ToolHandler
		wantLen  int
	}{
		{
			name:     "nil input",
			handlers: nil,
			wantLen:  0,
		},
		{
			name: "single handler",
			handlers: []mcp.ToolHandler{
				{
					Def: llms.Tool{
						Type: "function",
						Function: &llms.FunctionDefinition{
							Name:        "mcp__test__tool1",
							Description: "Test tool",
						},
					},
					Call: func(_ context.Context, _ []byte) (string, error) {
						return "ok", nil
					},
				},
			},
			wantLen: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := convertMCPHandlers(tt.handlers)
			if len(result) != tt.wantLen {
				t.Fatalf("expected %d handlers, got %d", tt.wantLen, len(result))
			}
			if tt.wantLen > 0 {
				if result[0].Def.Function.Name != "mcp__test__tool1" {
					t.Errorf("name = %q, want mcp__test__tool1", result[0].Def.Function.Name)
				}
				out, err := result[0].Call(context.Background(), nil)
				if err != nil || out != "ok" {
					t.Fatalf("Call() = (%q, %v), want (ok, nil)", out, err)
				}
			}
		})
	}
}

func TestCloseMCPClients(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		clients []*mcp.Client
	}{
		{"nil slice", nil},
		{"empty slice", []*mcp.Client{}},
		{
			"with clients",
			[]*mcp.Client{
				mcp.NewTestClient("a", nil),
				mcp.NewTestClient("b", nil),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Should not panic.
			closeMCPClients(tt.clients)
		})
	}
}

func TestDisableTaskNilsTaskConfig(t *testing.T) {
	t.Parallel()

	// Set up a fake Ollama server that returns a simple response.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"mistral","message":{"role":"assistant","content":"done"},"done":true}`))
	}))
	defer server.Close()

	opts := &RunOptions{Provider: "ollama", BaseURL: server.URL, MaxIterations: 1}
	bundle := &agent.Bundle{
		System:      "system",
		User:        "user",
		WorkDir:     t.TempDir(),
		DisableTask: true,
	}
	ex := &executor.LocalExecutor{WorkingDir: bundle.WorkDir}
	m := metrics.New("ollama", "mistral")

	// When DisableTask is true, model.go nils CallModel and Registry but keeps
	// taskCfg alive so MCP ExtraTools can still be attached. tools.go then
	// checks CallModel != nil before registering Task/TaskResult.

	taskCfg := buildTaskConfig(opts)
	if bundle.DisableTask {
		taskCfg.CallModel = nil
		taskCfg.Registry = nil
	}

	response, err := callLangChainLLM(
		context.Background(),
		opts,
		"ollama",
		"mistral",
		bundle.System,
		bundle,
		0.4,
		0,
		opts.MaxIterations,
		taskCfg,
		ex,
		m,
	)
	if err != nil {
		t.Fatalf("callLangChainLLM() error = %v", err)
	}
	if response != "done" {
		t.Fatalf("response = %q, want done", response)
	}
	// taskCfg is non-nil but CallModel should still be nil (Task tool not registered).
	if taskCfg.CallModel != nil {
		t.Fatal("expected taskCfg.CallModel to be nil when DisableTask is true")
	}
}

func TestApplyBundleBudget(t *testing.T) {
	t.Parallel()

	t.Run("sets ChildMaxCost from budget", func(t *testing.T) {
		t.Parallel()
		cfg := &tools.TaskConfig{}
		bundle := &agent.Bundle{
			Budget: &agent.BudgetConfig{
				Children: []agent.ChildBudget{
					{Name: "agent-a", MaxCost: 5.0},
					{Name: "agent-b"},
				},
			},
		}
		applyBundleBudget(cfg, bundle)
		if cfg.ChildMaxCost == nil {
			t.Fatal("expected ChildMaxCost to be set")
		}
		if got := cfg.ChildMaxCost("agent-a"); got != 5.0 {
			t.Fatalf("ChildMaxCost(agent-a) = %f, want 5.0", got)
		}
		if got := cfg.ChildMaxCost("agent-b"); got != 0 {
			t.Fatalf("ChildMaxCost(agent-b) = %f, want 0", got)
		}
	})

	t.Run("nil budget leaves ChildMaxCost nil", func(t *testing.T) {
		t.Parallel()
		cfg := &tools.TaskConfig{}
		bundle := &agent.Bundle{}
		applyBundleBudget(cfg, bundle)
		if cfg.ChildMaxCost != nil {
			t.Fatal("expected ChildMaxCost to remain nil")
		}
	})

	t.Run("empty children leaves ChildMaxCost nil", func(t *testing.T) {
		t.Parallel()
		cfg := &tools.TaskConfig{}
		bundle := &agent.Bundle{
			Budget: &agent.BudgetConfig{},
		}
		applyBundleBudget(cfg, bundle)
		if cfg.ChildMaxCost != nil {
			t.Fatal("expected ChildMaxCost to remain nil for empty children")
		}
	})
}

func TestBuildTaskConfigChildModelOverride(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")

	agentsDir := t.TempDir()
	agentName := "child"
	agentDir := filepath.Join(agentsDir, agentName)
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := strings.Join([]string{
		"name: child",
		"version: '1.0'",
		"entrypoint: system.md",
		"wrapper: agent.md",
		"model: claude-haiku-4-5",
		"provider: anthropic",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("WriteFile manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("system"), 0o644); err != nil {
		t.Fatalf("WriteFile system: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.md"), []byte("wrapper"), 0o644); err != nil {
		t.Fatalf("WriteFile wrapper: %v", err)
	}

	opts := &RunOptions{
		AgentsDir:     agentsDir,
		WorkingDir:    t.TempDir(),
		Provider:      "openai-responses",
		Model:         "gpt-4o",
		MaxIterations: 1,
	}
	cfg := buildTaskConfig(opts)

	_, _, err := cfg.CallModel(
		context.Background(),
		agentsDir,
		agentName,
		"prompt",
		opts.WorkingDir,
		"",
	)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "API key") && !strings.Contains(err.Error(), "failed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestApplyChildModelOverridesBaseURL(t *testing.T) {
	t.Parallel()
	bundle := &agent.Bundle{
		Provider: "openai-compat",
		Model:    "meta-llama/Meta-Llama-3-70B-Instruct",
		BaseURL:  "https://api.deepinfra.com/v1/openai",
	}

	t.Run("propagates BaseURL when child opts is empty", func(t *testing.T) {
		t.Parallel()
		childOpts := &RunOptions{}
		applyChildModelOverrides(context.Background(), childOpts, bundle, "child")
		if childOpts.BaseURL != bundle.BaseURL {
			t.Fatalf("BaseURL = %q, want %q", childOpts.BaseURL, bundle.BaseURL)
		}
	})

	t.Run("does not overwrite explicit parent BaseURL", func(t *testing.T) {
		t.Parallel()
		parentURL := "https://parent-endpoint.example.com/v1"
		childOpts := &RunOptions{BaseURL: parentURL}
		applyChildModelOverrides(context.Background(), childOpts, bundle, "child")
		if childOpts.BaseURL != parentURL {
			t.Fatalf("BaseURL = %q, want parent URL %q", childOpts.BaseURL, parentURL)
		}
	})
}

func TestBuildTaskConfigChildBudgetDedicated(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")

	agentsDir := t.TempDir()
	agentName := "child"
	agentDir := filepath.Join(agentsDir, agentName)
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := "name: child\nversion: '1.0'\nentrypoint: system.md\nwrapper: agent.md\n"
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("WriteFile manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("system"), 0o644); err != nil {
		t.Fatalf("WriteFile system: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.md"), []byte("wrapper"), 0o644); err != nil {
		t.Fatalf("WriteFile wrapper: %v", err)
	}

	parentMetrics := metrics.New("openai", "gpt-4o")
	parentMetrics.SetMaxCost(10.0)

	opts := &RunOptions{
		AgentsDir:     agentsDir,
		WorkingDir:    t.TempDir(),
		Provider:      "openai-responses",
		Model:         "gpt-4o",
		MaxIterations: 1,
		MaxCost:       10.0,
	}
	cfg := buildTaskConfig(opts)
	cfg.ParentMetrics = parentMetrics
	cfg.ChildMaxCost = func(name string) float64 {
		if name == "child" {
			return 2.50
		}
		return 0
	}

	_, _, err := cfg.CallModel(
		context.Background(),
		agentsDir,
		agentName,
		"prompt",
		opts.WorkingDir,
		"",
	)
	if err == nil {
		t.Fatal("expected error (no API key)")
	}
}

func TestBuildTaskConfigChildBudgetCappedByRemaining(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")

	agentsDir := t.TempDir()
	agentName := "child"
	agentDir := filepath.Join(agentsDir, agentName)
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := "name: child\nversion: '1.0'\nentrypoint: system.md\nwrapper: agent.md\n"
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("WriteFile manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("system"), 0o644); err != nil {
		t.Fatalf("WriteFile system: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.md"), []byte("wrapper"), 0o644); err != nil {
		t.Fatalf("WriteFile wrapper: %v", err)
	}

	parentMetrics := metrics.New("openai", "gpt-4o")
	parentMetrics.SetMaxCost(1.0)

	opts := &RunOptions{
		AgentsDir:     agentsDir,
		WorkingDir:    t.TempDir(),
		Provider:      "openai-responses",
		Model:         "gpt-4o",
		MaxIterations: 1,
		MaxCost:       1.0,
	}
	cfg := buildTaskConfig(opts)
	cfg.ParentMetrics = parentMetrics
	cfg.ChildMaxCost = func(name string) float64 {
		return 5.0
	}

	_, _, err := cfg.CallModel(
		context.Background(),
		agentsDir,
		agentName,
		"prompt",
		opts.WorkingDir,
		"",
	)
	if err == nil {
		t.Fatal("expected error (no API key)")
	}
}

func TestBuildTaskConfigChildAlternateModels(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")

	agentsDir := t.TempDir()
	agentName := "child"
	agentDir := filepath.Join(agentsDir, agentName)
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := strings.Join([]string{
		"name: child",
		"version: '1.0'",
		"entrypoint: system.md",
		"wrapper: agent.md",
		"models:",
		"  - model: gemini-2.5-flash",
		"    provider: gemini",
		"  - model: gpt-4.1-mini",
		"    provider: openai",
		"  - model: claude-haiku-4-5",
		"    provider: anthropic",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("WriteFile manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("system"), 0o644); err != nil {
		t.Fatalf("WriteFile system: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.md"), []byte("wrapper"), 0o644); err != nil {
		t.Fatalf("WriteFile wrapper: %v", err)
	}

	opts := &RunOptions{
		AgentsDir:     agentsDir,
		WorkingDir:    t.TempDir(),
		Provider:      "openai-responses",
		Model:         "gpt-4o",
		MaxIterations: 1,
	}
	cfg := buildTaskConfig(opts)

	_, _, err := cfg.CallModel(
		context.Background(),
		agentsDir,
		agentName,
		"prompt",
		opts.WorkingDir,
		"",
	)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestConnectMCPServers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		servers []mcp.ServerConfig
		wantErr bool
	}{
		{
			name:    "empty",
			servers: nil,
			wantErr: false,
		},
		{
			name:    "invalid command",
			servers: []mcp.ServerConfig{{Name: "bad", Command: "/nonexistent/binary/xyz"}},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			clients, err := connectMCPServers(context.Background(), tt.servers)
			if (err != nil) != tt.wantErr {
				t.Fatalf("connectMCPServers() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && len(clients) != 0 {
				t.Fatalf("expected 0 clients, got %d", len(clients))
			}
			closeMCPClients(clients)
		})
	}
}

func TestBuildConfirmRuntimeDefault(t *testing.T) {
	rt := buildConfirmRuntime(&RunOptions{})
	if rt == nil {
		t.Fatal("expected non-nil runtime")
	}
	if rt.AutoConfirm != tools.AutoConfirmUnset {
		t.Errorf("expected Unset, got %q", rt.AutoConfirm)
	}
	if rt.IsTTY == nil {
		t.Error("expected IsTTY callback")
	}
}

func TestBuildConfirmRuntimeYes(t *testing.T) {
	rt := buildConfirmRuntime(&RunOptions{AutoConfirm: tools.AutoConfirmYes})
	if rt.AutoConfirm != tools.AutoConfirmYes {
		t.Errorf("AutoConfirm = %q, want yes", rt.AutoConfirm)
	}
}

func TestBuildConfirmRuntimeInvalidFallsThrough(t *testing.T) {
	rt := buildConfirmRuntime(&RunOptions{AutoConfirm: tools.AutoConfirmMode("nonsense")})
	if rt.AutoConfirm != tools.AutoConfirmUnset {
		t.Errorf("invalid value should fall through to Unset, got %q", rt.AutoConfirm)
	}
}

func TestBuildSkillRuntimeNoEntries(t *testing.T) {
	if got := buildSkillRuntime(context.Background(), &agent.Bundle{}, &RunOptions{}); got != nil {
		t.Fatalf("expected nil when bundle has no skill entries")
	}
	if got := buildSkillRuntime(context.Background(), nil, &RunOptions{}); got != nil {
		t.Fatalf("expected nil when bundle is nil")
	}
}

func TestRehydrateSkillStackNoOpWhenNilLogger(t *testing.T) {
	rt := &tools.SkillRuntime{}
	rehydrateSkillStack(rt, "/anywhere", nil)
	rehydrateSkillStack(nil, "/anywhere", nil)
}

func TestBuildSkillRuntimeWithEntriesAndOnLoad(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	wd := t.TempDir()
	logger, err := session.New(wd, "", "a", "openai", "gpt-5", "x")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })

	ctx := session.WithLogger(context.Background(), logger)
	skillDir := filepath.Join(t.TempDir(), "alpha")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := skill.Entry{
		Manifest: &skill.Manifest{Name: "alpha", Description: "ok"},
		Scope:    skill.ScopeRepo,
		Dir:      skillDir,
	}
	bundle := &agent.Bundle{SkillEntries: []skill.Entry{entry}}

	rt := buildSkillRuntime(ctx, bundle, &RunOptions{})
	if rt == nil {
		t.Fatal("expected runtime")
	}
	rt.OnLoad(entry)

	events, err := os.ReadFile(filepath.Join(logger.Dir(), "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(events), session.EventSkillLoaded) {
		t.Errorf("expected %s in events, got %s", session.EventSkillLoaded, events)
	}
}

func TestRehydrateSkillStackReplaysEvents(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	wd := t.TempDir()
	logger, err := session.New(wd, "", "a", "openai", "gpt-5", "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := logger.Append(session.EventSkillLoaded, map[string]any{"name": "alpha"}); err != nil {
		t.Fatal(err)
	}
	if err := logger.Append(session.EventSkillLoaded, map[string]any{"name": "missing"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })

	skillDir := filepath.Join(t.TempDir(), "alpha")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := skill.Entry{
		Manifest: &skill.Manifest{Name: "alpha", Description: "ok"},
		Scope:    skill.ScopeRepo,
		Dir:      skillDir,
	}
	rt := &tools.SkillRuntime{
		Entries: []skill.Entry{entry},
		Stack:   skill.NewStack(),
	}
	rehydrateSkillStack(rt, wd, logger)
	if !rt.Stack.Contains(entry.Dir) {
		t.Errorf("expected alpha pushed onto stack after rehydrate")
	}
}

// TestRehydrateSkillStackToleratesMalformedEvents feeds a malformed JSON line
// and a duplicate skill_loaded event into the log. Rehydration must skip the
// junk line without crashing and push each known skill exactly once.
func TestRehydrateSkillStackToleratesMalformedEvents(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	wd := t.TempDir()
	logger, err := session.New(wd, "", "a", "openai", "gpt-5", "x")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })

	if err := logger.Append(session.EventSkillLoaded, map[string]any{"name": "alpha"}); err != nil {
		t.Fatal(err)
	}
	// Duplicate load of the same skill — Push is idempotent, so the stack
	// must still contain alpha exactly once.
	if err := logger.Append(session.EventSkillLoaded, map[string]any{"name": "alpha"}); err != nil {
		t.Fatal(err)
	}
	// Inject a malformed line directly into the event log.
	f, err := os.OpenFile(filepath.Join(logger.Dir(), "events.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("this is not json\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	skillDir := filepath.Join(t.TempDir(), "alpha")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := skill.Entry{
		Manifest: &skill.Manifest{Name: "alpha", Description: "ok"},
		Scope:    skill.ScopeRepo,
		Dir:      skillDir,
	}
	rt := &tools.SkillRuntime{
		Entries: []skill.Entry{entry},
		Stack:   skill.NewStack(),
	}
	rehydrateSkillStack(rt, wd, logger)

	if !rt.Stack.Contains(entry.Dir) {
		t.Error("expected alpha pushed onto stack despite malformed line")
	}
	if rt.Stack.Len() != 1 {
		t.Errorf("duplicate load should be idempotent, stack len = %d, want 1", rt.Stack.Len())
	}
}

func TestResolveSkillCatalogPaths_Nil(t *testing.T) {
	if got := ResolveSkillCatalogPaths(nil); got != nil {
		t.Errorf("expected nil for nil config, got %v", got)
	}
}

func TestResolveSkillCatalogPaths_Empty(t *testing.T) {
	cfg := &config.Config{}
	if got := ResolveSkillCatalogPaths(cfg); got != nil {
		t.Errorf("expected nil for empty config, got %v", got)
	}
}

func TestResolveSkillCatalogPaths_Local(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), ".cache"))
	local := t.TempDir()
	cfg := &config.Config{
		Skills: config.SkillsConfig{LocalPaths: []string{local}},
	}
	paths := ResolveSkillCatalogPaths(cfg)
	if len(paths) != 1 || paths[0] != local {
		t.Fatalf("paths = %v, want [%q]", paths, local)
	}
}

func factorConfig(m map[string]float64) *config.Config {
	return &config.Config{Model: config.ModelConfig{IterationFactor: m}}
}

func TestResolveIterationBudget(t *testing.T) {
	tests := []struct {
		name     string
		opts     *RunOptions
		bundle   *agent.Bundle
		model    string
		expected int
	}{
		{
			name:     "explicit flag wins verbatim, ignoring factor and manifest",
			opts:     &RunOptions{MaxIterations: 50, MaxIterationsExplicit: true, Config: factorConfig(map[string]float64{"m": 3})},
			bundle:   &agent.Bundle{MaxIterations: 12},
			model:    "m",
			expected: 50,
		},
		{
			name:     "no config: manifest base passes through (factor 1.0)",
			opts:     &RunOptions{MaxIterations: 100},
			bundle:   &agent.Bundle{MaxIterations: 12},
			model:    "m",
			expected: 12,
		},
		{
			name:     "manifest base scaled by per-model factor",
			opts:     &RunOptions{MaxIterations: 100, Config: factorConfig(map[string]float64{"gpt-oss-120b": 3})},
			bundle:   &agent.Bundle{MaxIterations: 12},
			model:    "gpt-oss-120b",
			expected: 36,
		},
		{
			name:     "falls back to opts base when manifest unset",
			opts:     &RunOptions{MaxIterations: 20, Config: factorConfig(map[string]float64{"m": 2})},
			bundle:   &agent.Bundle{},
			model:    "m",
			expected: 40,
		},
		{
			name:     "default key applies when model has no entry",
			opts:     &RunOptions{MaxIterations: 30, Config: factorConfig(map[string]float64{"default": 2})},
			bundle:   nil,
			model:    "unlisted",
			expected: 60,
		},
		{
			name:     "exact model entry beats default key",
			opts:     &RunOptions{MaxIterations: 30, Config: factorConfig(map[string]float64{"default": 2, "m": 4})},
			bundle:   nil,
			model:    "m",
			expected: 120,
		},
		{
			name:     "result clamps up to the floor",
			opts:     &RunOptions{MaxIterations: 12, Config: factorConfig(map[string]float64{"m": 0.1})},
			bundle:   nil,
			model:    "m",
			expected: 10,
		},
		{
			name:     "result clamps down to the ceiling",
			opts:     &RunOptions{MaxIterations: 500, Config: factorConfig(map[string]float64{"m": 10})},
			bundle:   nil,
			model:    "m",
			expected: 1000,
		},
		{
			name:     "non-positive factor is ignored (treated as 1.0)",
			opts:     &RunOptions{MaxIterations: 40, Config: factorConfig(map[string]float64{"m": 0})},
			bundle:   nil,
			model:    "m",
			expected: 40,
		},
		{
			name:     "rounds to nearest",
			opts:     &RunOptions{MaxIterations: 15, Config: factorConfig(map[string]float64{"m": 1.5})},
			bundle:   nil,
			model:    "m",
			expected: 23, // 22.5 -> 23
		},
		{
			name:     "manifest factor overrides config factor for the model",
			opts:     &RunOptions{MaxIterations: 100, Config: factorConfig(map[string]float64{"m": 3})},
			bundle:   &agent.Bundle{IterationFactor: map[string]float64{"m": 0.5}},
			model:    "m",
			expected: 50, // manifest 0.5 wins over config 3.0
		},
		{
			name:     "manifest default overrides config exact entry",
			opts:     &RunOptions{MaxIterations: 100, Config: factorConfig(map[string]float64{"m": 3})},
			bundle:   &agent.Bundle{IterationFactor: map[string]float64{"default": 2}},
			model:    "m",
			expected: 200, // manifest default 2.0 wins over config exact 3.0
		},
		{
			name:     "manifest factor applies with no config",
			opts:     &RunOptions{MaxIterations: 20},
			bundle:   &agent.Bundle{IterationFactor: map[string]float64{"m": 2}},
			model:    "m",
			expected: 40,
		},
		{
			name:     "manifest non-positive factor falls through to config",
			opts:     &RunOptions{MaxIterations: 100, Config: factorConfig(map[string]float64{"m": 3})},
			bundle:   &agent.Bundle{IterationFactor: map[string]float64{"m": 0}},
			model:    "m",
			expected: 300, // manifest 0 ignored, config 3.0 applies
		},
		{
			name:     "manifest factor with manifest base, both from bundle",
			opts:     &RunOptions{MaxIterations: 100},
			bundle:   &agent.Bundle{MaxIterations: 12, IterationFactor: map[string]float64{"m": 4}},
			model:    "m",
			expected: 48, // base 12 (manifest) × 4 (manifest)
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveIterationBudget(tt.opts, tt.bundle, tt.model); got != tt.expected {
				t.Fatalf("resolveIterationBudget() = %d, want %d", got, tt.expected)
			}
		})
	}
}
