package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cowdogmoo/squad/executor"
	"github.com/tmc/langchaingo/llms"
)

// repeatLoop drives toolLoop with n copies of one Bash call followed by the
// given replies, and returns the outcome plus how many times the call ran.
func repeatLoop(t *testing.T, repeatNudges int, command string, n int, after ...*llms.ContentResponse) (*scriptedLLM, bool, int, error) {
	t.Helper()
	dir := t.TempDir()
	handlers, _ := BuildHandlers(dir, nil, &executor.LocalExecutor{WorkingDir: dir})
	var responses []*llms.ContentResponse
	for i := 0; i < n; i++ {
		responses = append(responses, toolCallResp("c", "Bash", `{"command":"`+command+`"}`))
	}
	llm := &scriptedLLM{responses: append(responses, after...)}
	ctx := InitEditsOptional(context.Background())
	_, _, err, done := toolLoop(ctx, llm, buildInitialMessages("sys", "user", false), handlers, 50, RunWithToolsConfig{RepeatNudges: repeatNudges}, nil)
	ran := 0
	if data, readErr := os.ReadFile(filepath.Join(dir, "runs.txt")); readErr == nil {
		ran = strings.Count(string(data), "\n")
	}
	return llm, done, ran, err
}

// lastRequestText joins the text and tool output of the last request.
func lastRequestText(llm *scriptedLLM) string {
	var sb strings.Builder
	for _, msg := range llm.msgs[len(llm.msgs)-1] {
		sb.WriteString(messageText(msg))
		sb.WriteString("\n")
	}
	return sb.String()
}

// countingCommand appends a line per run and prints the count, so each run's
// output differs and only the same-call limit can stop it.
const countingCommand = `echo x >> runs.txt; wc -l < runs.txt`

func TestToolLoopRepeatNudgeOnTheSameCall(t *testing.T) {
	t.Parallel()

	t.Run("off by default: the limit ends the loop", func(t *testing.T) {
		t.Parallel()
		llm, done, ran, err := repeatLoop(t, 0, countingCommand, maxSameToolRepeat, textResp("moved on"))
		if done || err == nil {
			t.Fatalf("the loop must end at the limit, err=%v done=%v", err, done)
		}
		if ran != maxSameToolRepeat-1 || llm.calls != maxSameToolRepeat {
			t.Fatalf("ran %d times over %d model calls, want %d and %d", ran, llm.calls, maxSameToolRepeat-1, maxSameToolRepeat)
		}
	})

	t.Run("a nudged model is told the call did not run and goes on", func(t *testing.T) {
		t.Parallel()
		llm, done, ran, err := repeatLoop(t, 1, countingCommand, maxSameToolRepeat, textResp("moved on"))
		if err != nil || !done {
			t.Fatalf("the loop must go on and finish, err=%v done=%v", err, done)
		}
		if ran != maxSameToolRepeat-1 {
			t.Fatalf("the call ran %d times, want %d: the nudged call must not run", ran, maxSameToolRepeat-1)
		}
		if !strings.Contains(lastRequestText(llm), repeatNudgeMessage) {
			t.Fatal("the model must see the nudge as the call's result")
		}
	})

	t.Run("a repeat nudge blocks the repeated call so resending it never runs again", func(t *testing.T) {
		t.Parallel()
		_, done, ran, err := repeatLoop(t, 2, countingCommand, maxSameToolRepeat+loopMaxRepeats, textResp("moved on"))
		if done || !errors.Is(err, ErrLoopDetected) {
			t.Fatalf("resending a repeat-nudged call must stop with ErrLoopDetected, err=%v done=%v", err, done)
		}
		if ran != maxSameToolRepeat-1 {
			t.Fatalf("the call ran %d times, want %d: a repeat-tracker nudge must block the call", ran, maxSameToolRepeat-1)
		}
	})

	t.Run("the nudges run out on a second distinct repeated call", testRepeatNudgesRunOutOnSecondCall)
}

func testRepeatNudgesRunOutOnSecondCall(t *testing.T) {
	t.Parallel()
	const secondCommand = `echo y >> runs.txt; wc -l < runs.txt`
	var secondBatch []*llms.ContentResponse
	for i := 0; i < maxSameToolRepeat; i++ {
		secondBatch = append(secondBatch, toolCallResp("s", "Bash", `{"command":"`+secondCommand+`"}`))
	}
	secondBatch = append(secondBatch, textResp("moved on"))
	_, done, ran, err := repeatLoop(t, 1, countingCommand, maxSameToolRepeat, secondBatch...)
	if done || err == nil {
		t.Fatalf("a second run of repeats after nudges are spent must end the loop, err=%v done=%v", err, done)
	}
	if ran != 2*(maxSameToolRepeat-1) {
		t.Fatalf("the two calls ran %d times total, want %d", ran, 2*(maxSameToolRepeat-1))
	}
}

func TestToolLoopRepeatNudgeOnALoop(t *testing.T) {
	t.Parallel()
	// The same call with the same output: the loop detector trips at its
	// third repeat, well before the same-call limit.
	const command = `echo x >> runs.txt; echo same`
	tests := []struct {
		name     string
		nudges   int
		repeats  int
		after    []*llms.ContentResponse
		wantLoop bool   // the run ends with ErrLoopDetected
		wantRan  int    // times the command ran
		wantSeen string // text the last request must hold, if any
	}{
		{name: "off by default: a detected loop ends the run", repeats: loopMaxRepeats,
			wantLoop: true, wantRan: loopMaxRepeats},
		{name: "a nudged model is told to move on and goes on", nudges: 1, repeats: loopMaxRepeats,
			wantRan: loopMaxRepeats, wantSeen: loopNudgeMessage},
		{name: "the looping call is not run again after the nudge", nudges: 1, repeats: loopMaxRepeats + 1,
			wantRan: loopMaxRepeats, wantSeen: repeatNudgeMessage},
		{name: "resending the blocked call ends the loop", nudges: 2, repeats: 2 * loopMaxRepeats,
			wantLoop: true, wantRan: loopMaxRepeats},
		{name: "a different call does not lift the block", nudges: 1, repeats: loopMaxRepeats,
			after: []*llms.ContentResponse{
				toolCallResp("d", "Bash", `{"command":"echo other"}`),
				toolCallResp("e", "Bash", `{"command":"`+command+`"}`),
			},
			wantRan: loopMaxRepeats, wantSeen: repeatNudgeMessage},
		{name: "A A A B A A A stays blocked and ends the loop", nudges: 2, repeats: loopMaxRepeats,
			after: []*llms.ContentResponse{
				toolCallResp("d", "Bash", `{"command":"echo other"}`),
				toolCallResp("e1", "Bash", `{"command":"`+command+`"}`),
				toolCallResp("e2", "Bash", `{"command":"`+command+`"}`),
				toolCallResp("e3", "Bash", `{"command":"`+command+`"}`),
			},
			wantLoop: true, wantRan: loopMaxRepeats},
		{name: "a successful edit lifts the block so the call runs again", nudges: 1, repeats: loopMaxRepeats,
			after: []*llms.ContentResponse{
				toolCallResp("w", "Write", `{"path":"fix.txt","content":"fixed\n"}`),
				toolCallResp("e", "Bash", `{"command":"`+command+`"}`),
			},
			wantRan: loopMaxRepeats + 1},
		{name: "a failed edit does not lift the block", nudges: 1, repeats: loopMaxRepeats,
			after: []*llms.ContentResponse{
				toolCallResp("w", "Edit", `{"path":"missing.txt","old":"a","new":"b"}`),
				toolCallResp("e", "Bash", `{"command":"`+command+`"}`),
			},
			wantRan: loopMaxRepeats, wantSeen: repeatNudgeMessage},
		{name: "a failed edit with its skipped duplicate does not lift the block", nudges: 1, repeats: loopMaxRepeats,
			after: []*llms.ContentResponse{
				{Choices: []*llms.ContentChoice{{ToolCalls: []llms.ToolCall{
					{ID: "w-0", Type: "function", FunctionCall: &llms.FunctionCall{Name: "Edit", Arguments: `{"path":"missing.txt","old":"a","new":"b"}`}},
					{ID: "w-1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "Edit", Arguments: `{"path":"missing.txt","old":"a","new":"b"}`}},
				}}}},
				toolCallResp("e", "Bash", `{"command":"`+command+`"}`),
			},
			wantRan: loopMaxRepeats, wantSeen: repeatNudgeMessage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			llm, done, ran, err := repeatLoop(t, tt.nudges, command, tt.repeats, append(tt.after, textResp("moved on"))...)
			checkLoopOutcome(t, llm, done, err, tt.wantLoop, tt.wantSeen)
			if ran != tt.wantRan {
				t.Fatalf("the call ran %d times, want %d", ran, tt.wantRan)
			}
		})
	}
}

// checkLoopOutcome checks how a repeat-nudge run ended and what the model saw.
func checkLoopOutcome(t *testing.T, llm *scriptedLLM, done bool, err error, wantLoop bool, wantSeen string) {
	t.Helper()
	if wantLoop {
		if !errors.Is(err, ErrLoopDetected) || done {
			t.Fatalf("err=%v done=%v, want ErrLoopDetected", err, done)
		}
		return
	}
	if err != nil || !done {
		t.Fatalf("the loop must go on and finish, err=%v done=%v", err, done)
	}
	if wantSeen != "" && !strings.Contains(lastRequestText(llm), wantSeen) {
		t.Fatalf("the last request must hold %q", wantSeen)
	}
}

func TestCallsKey(t *testing.T) {
	t.Parallel()
	call := func(name, args string) llms.ToolCall {
		return llms.ToolCall{FunctionCall: &llms.FunctionCall{Name: name, Arguments: args}}
	}
	tests := []struct {
		name  string
		a, b  []llms.ToolCall
		equal bool
	}{
		{"same name and arguments", []llms.ToolCall{call("Bash", `{"command":"ls"}`)}, []llms.ToolCall{call("Bash", `{"command":"ls"}`)}, true},
		{"other arguments", []llms.ToolCall{call("Bash", `{"command":"ls"}`)}, []llms.ToolCall{call("Bash", `{"command":"pwd"}`)}, false},
		{"other tool", []llms.ToolCall{call("Bash", `{}`)}, []llms.ToolCall{call("Read", `{}`)}, false},
		{"one call of a batch differs", []llms.ToolCall{call("Bash", `a`), call("Bash", `b`)}, []llms.ToolCall{call("Bash", `a`), call("Bash", `c`)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := callsKey(tt.a) == callsKey(tt.b); got != tt.equal {
				t.Fatalf("callsKey equal = %v, want %v", got, tt.equal)
			}
		})
	}
	if callsKey([]llms.ToolCall{{}}) != "" {
		t.Fatal("a call without a function call must give an empty key")
	}
}

// TestToolLoopMultiCallRepeatStopsFlood checks Gap 1a: RepeatTracker counts
// repeated multi-call turns instead of resetting when len(calls) > 1.
func TestToolLoopMultiCallRepeatStopsFlood(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	handlers, _ := BuildHandlers(dir, nil, &executor.LocalExecutor{WorkingDir: dir})

	multiTurn := func(step int) *llms.ContentResponse {
		return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
			ToolCalls: []llms.ToolCall{
				{
					ID:           fmt.Sprintf("a-%d", step),
					Type:         "function",
					FunctionCall: &llms.FunctionCall{Name: "Bash", Arguments: `{"command":"echo a >> runs.txt; wc -l < runs.txt"}`},
				},
				{
					ID:           fmt.Sprintf("b-%d", step),
					Type:         "function",
					FunctionCall: &llms.FunctionCall{Name: "Bash", Arguments: `{"command":"echo b >> runs.txt; wc -l < runs.txt"}`},
				},
			},
		}}}
	}

	var responses []*llms.ContentResponse
	for i := 0; i < maxSameToolRepeat+3; i++ {
		responses = append(responses, multiTurn(i))
	}
	responses = append(responses, textResp("done"))

	llm := &scriptedLLM{responses: responses}
	ctx := InitEditsOptional(context.Background())
	_, _, err, done := toolLoop(ctx, llm, buildInitialMessages("sys", "user", false), handlers, 30, RunWithToolsConfig{RepeatNudges: 1}, nil)
	if done || !errors.Is(err, ErrLoopDetected) {
		t.Fatalf("repeated multi-call batch must nudge then stop with ErrLoopDetected, err=%v done=%v", err, done)
	}
	data, readErr := os.ReadFile(filepath.Join(dir, "runs.txt"))
	if readErr != nil {
		t.Fatalf("read runs.txt: %v", readErr)
	}
	// 9 turns executed * 2 distinct calls per turn = 18 lines; turn 10 nudged &
	// blocked, turns 11-13 intercepted without executing.
	if got, want := strings.Count(string(data), "\n"), 2*(maxSameToolRepeat-1); got != want {
		t.Fatalf("executed %d commands across multi-call turns, want %d", got, want)
	}
}

// TestToolLoopIntraTurnDedupAndCap checks Gap 1b: duplicate identical calls
// within a single turn are dropped without running, distinct calls per turn
// are capped at maxToolCallsPerTurn, and the model is told in tool results
// which calls were skipped.
func TestToolLoopIntraTurnDedupAndCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	handlers, _ := BuildHandlers(dir, nil, &executor.LocalExecutor{WorkingDir: dir})

	var calls []llms.ToolCall
	// 4 identical copies of cmd-0 (1 should run, 3 skipped as duplicates).
	for d := 0; d < 4; d++ {
		calls = append(calls, llms.ToolCall{
			ID:           fmt.Sprintf("dup-%d", d),
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: "Bash", Arguments: `{"command":"echo cmd-0 >> executed.txt"}`},
		})
	}
	// 12 more distinct commands cmd-1 .. cmd-12: cmd-1..cmd-9 fill the 10-call
	// per-turn cap alongside cmd-0, and cmd-10..cmd-12 must be skipped over cap.
	for k := 1; k <= 12; k++ {
		calls = append(calls, llms.ToolCall{
			ID:           fmt.Sprintf("uniq-%d", k),
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: "Bash", Arguments: fmt.Sprintf(`{"command":"echo cmd-%d >> executed.txt"}`, k)},
		})
	}

	llm := &scriptedLLM{responses: []*llms.ContentResponse{
		{Choices: []*llms.ContentChoice{{ToolCalls: calls}}},
		textResp("finished"),
	}}
	ctx := InitEditsOptional(context.Background())
	_, _, err, done := toolLoop(ctx, llm, buildInitialMessages("sys", "user", false), handlers, 10, RunWithToolsConfig{}, nil)
	if err != nil || !done {
		t.Fatalf("toolLoop err=%v done=%v, want clean completion", err, done)
	}

	data, readErr := os.ReadFile(filepath.Join(dir, "executed.txt"))
	if readErr != nil {
		t.Fatalf("read executed.txt: %v", readErr)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != maxToolCallsPerTurn {
		t.Fatalf("executed %d calls (%v), want %d", len(lines), lines, maxToolCallsPerTurn)
	}
	for i := 0; i < maxToolCallsPerTurn; i++ {
		want := fmt.Sprintf("cmd-%d", i)
		if lines[i] != want {
			t.Fatalf("executed[%d] = %q, want %q", i, lines[i], want)
		}
	}

	// Inspect the tool-result message delivered on Turn 2: every call ID must
	// have a response, duplicates must say SKIPPED DUPLICATE, and excess calls
	// must say SKIPPED — TURN LIMIT naming the skipped command.
	assertIntraTurnSkippedResults(t, llm.msgs[1], len(calls))
}

func assertIntraTurnSkippedResults(t *testing.T, req []llms.MessageContent, totalCalls int) {
	t.Helper()
	results := extractToolResults(req)
	if len(results) != totalCalls {
		t.Fatalf("tool responses = %d, want 1-to-1 match with %d calls", len(results), totalCalls)
	}
	for d := 1; d < 4; d++ {
		got := results[fmt.Sprintf("dup-%d", d)]
		if !strings.Contains(got, "[SKIPPED DUPLICATE]") || !strings.Contains(got, "cmd-0") {
			t.Fatalf("dup-%d result = %q, want duplicate skip naming cmd-0", d, got)
		}
	}
	for k := 10; k <= 12; k++ {
		got := results[fmt.Sprintf("uniq-%d", k)]
		wantCmd := fmt.Sprintf("cmd-%d", k)
		if !strings.Contains(got, "[SKIPPED — TURN LIMIT]") || !strings.Contains(got, wantCmd) {
			t.Fatalf("uniq-%d result = %q, want turn-limit skip naming %s", k, got, wantCmd)
		}
	}
}

// TestToolLoopStuckCachedReadAlternationStops checks Gap 4: alternating
// cached Read calls across two unchanged files trigger checkReadCache's rising
// streak counter, which previously mutated stepSignature every turn so
// LoopDetector never caught the loop.
func TestToolLoopStuckCachedReadAlternationStops(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.txt"), []byte("alpha widget\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "beta.txt"), []byte("beta widget\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	handlers, _ := BuildHandlers(dir, nil, &executor.LocalExecutor{WorkingDir: dir})

	var responses []*llms.ContentResponse
	for i := 0; i < 20; i++ {
		target := "alpha.txt"
		if i%2 == 1 {
			target = "beta.txt"
		}
		responses = append(responses, toolCallResp(fmt.Sprintf("r-%d", i), "Read", fmt.Sprintf(`{"path":%q}`, target)))
	}
	llm := &scriptedLLM{responses: responses}
	ctx := InitReadCache(InitIterationCounter(InitEditsOptional(context.Background())))
	_, _, err, done := toolLoop(ctx, llm, buildInitialMessages("sys", "user", false), handlers, 20, RunWithToolsConfig{}, nil)
	if done || !errors.Is(err, ErrLoopDetected) {
		t.Fatalf("alternating cached reads must stop with ErrLoopDetected, got err=%v done=%v after %d calls", err, done, llm.calls)
	}
	if llm.calls >= 12 {
		t.Fatalf("LoopDetector took %d model calls, want detection by iteration 9", llm.calls)
	}
}

// TestToolLoopLoopNudgeUsesToolFeedback checks that loopNudgeMessage is
// delivered via tool-result feedback without injecting a Human/user message.
func TestToolLoopLoopNudgeUsesToolFeedback(t *testing.T) {
	t.Parallel()
	const command = `echo same`
	llm, done, _, err := repeatLoop(t, 1, command, loopMaxRepeats, textResp("moved on"))
	if err != nil || !done {
		t.Fatalf("err=%v done=%v, want clean finish after nudge", err, done)
	}
	lastReq := llm.msgs[len(llm.msgs)-1]
	for i, msg := range lastReq {
		if i > 1 && msg.Role == llms.ChatMessageTypeHuman {
			t.Fatalf("unexpected mid-loop Human message at index %d: %+v", i, msg)
		}
	}
	if !strings.Contains(lastRequestText(llm), loopNudgeMessage) {
		t.Fatalf("last request missing loopNudgeMessage")
	}
}

// toolRoleLLM is a scripted model that, like the Ollama client, accepts
// unpaired tool-role feedback.
type toolRoleLLM struct{ *scriptedLLM }

func (toolRoleLLM) ToolRoleNudges() bool { return true }

// TestToolLoopTextNudgeRoleFollowsModel checks that a nudge after a reply with
// no tool call goes out as tool-role feedback to a model that accepts it, as
// Ollama does, and as a user message to one that does not, whatever provider
// name the run carries.
func TestToolLoopTextNudgeRoleFollowsModel(t *testing.T) {
	t.Parallel()
	for _, toolRole := range []bool{true, false} {
		t.Run(fmt.Sprintf("tool role %v", toolRole), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			handlers, _ := BuildHandlers(dir, nil, &executor.LocalExecutor{WorkingDir: dir})
			scripted := &scriptedLLM{responses: []*llms.ContentResponse{textResp("thinking aloud"), textResp("final")}}
			var llm llms.Model = scripted
			want := llms.ChatMessageTypeHuman
			if toolRole {
				llm, want = toolRoleLLM{scripted}, llms.ChatMessageTypeTool
			}
			_, _, err, done := toolLoop(InitReadOnlyMode(context.Background()), llm, buildInitialMessages("sys", "user", false), handlers, 5, RunWithToolsConfig{Provider: "ollama", TextNudges: 1}, nil)
			if err != nil || !done {
				t.Fatalf("err=%v done=%v, want a clean finish", err, done)
			}
			last := scripted.msgs[len(scripted.msgs)-1]
			nudge := last[len(last)-1]
			if !strings.Contains(messageText(nudge), textNudgeMessage) {
				t.Fatalf("last message %+v is not the nudge", nudge)
			}
			if nudge.Role != want {
				t.Fatalf("nudge role = %s, want %s", nudge.Role, want)
			}
		})
	}
}
