package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"encoding/json/jsontext"
	json "encoding/json/v2"
)

// goldenRequest is the neutral Request whose Ollama translation is stored in
// testdata/ollama_request.golden.json. It covers one full tool turn: system
// prompt, a question, an assistant reply with text plus two tool calls (one
// with no Input), and a user message that holds only the two tool results.
func goldenRequest() Request {
	return Request{
		// Model is empty on purpose: the adapter must fall back to Ollama.Model.
		MaxTokens: 512,
		System:    "You are Ops Agent.",
		Messages: []Message{
			{Role: RoleUser, Content: []ContentBlock{
				{Type: BlockText, Text: "What time is it in Dhaka? Any open alerts?"},
			}},
			{Role: RoleAssistant, Content: []ContentBlock{
				{Type: BlockText, Text: "Checking both."},
				{Type: BlockToolUse, ID: "call_a", Name: "get_current_time", Input: jsontext.Value(`{"timezone":"Asia/Dhaka"}`)},
				{Type: BlockToolUse, ID: "call_b", Name: "list_alerts"}, // nil Input must become {}
			}},
			{Role: RoleUser, Content: []ContentBlock{
				{Type: BlockToolResult, ToolUseID: "call_a", Content: "2026-11-29T10:00:00+06:00"},
				{Type: BlockToolResult, ToolUseID: "call_b", Content: "[]"},
			}},
		},
		Tools: []Tool{
			{
				Name:        "get_current_time",
				Description: "Returns the current date and time in a timezone.",
				InputSchema: jsontext.Value(`{"type":"object","properties":{"timezone":{"type":"string"}}}`),
			},
			{
				Name:        "list_alerts",
				Description: "Lists open monitoring alerts.",
				InputSchema: jsontext.Value(`{"type":"object","properties":{}}`),
			},
		},
	}
}

// --- toOllama (pure, no server) ----------------------------------------------

func TestToOllamaGolden(t *testing.T) {
	o := NewOllama("http://unused", "qwen3:14b", 16384)

	got, err := json.Marshal(o.toOllama(goldenRequest()))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := readFile(t, "ollama_request.golden.json")

	if !sameJSON(t, got, want) {
		t.Errorf("Ollama request JSON mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestToOllamaRequestModelOverridesDefault(t *testing.T) {
	o := NewOllama("http://unused", "qwen3:14b", 16384)
	req := Request{Model: "qwen3:4b", MaxTokens: 64, Messages: []Message{
		{Role: RoleUser, Content: []ContentBlock{{Type: BlockText, Text: "hi"}}},
	}}

	if got := o.toOllama(req).Model; got != "qwen3:4b" {
		t.Errorf("Model = %q, want %q (Request.Model wins over the default)", got, "qwen3:4b")
	}
}

// Without tools and without a system prompt, there must be no "tools" key and
// no empty system message.
func TestToOllamaMinimal(t *testing.T) {
	o := NewOllama("http://unused", "qwen3:14b", 16384)
	req := Request{MaxTokens: 64, Messages: []Message{
		{Role: RoleUser, Content: []ContentBlock{{Type: BlockText, Text: "আজ কী বার?"}}},
	}}

	got, err := json.Marshal(o.toOllama(req))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"model":"qwen3:14b","messages":[{"role":"user","content":"আজ কী বার?"}],"stream":false,` +
		`"options":{"num_ctx":16384,"num_predict":64,"temperature":0.2}}`
	if !sameJSON(t, got, []byte(want)) {
		t.Errorf("minimal request mismatch\n got: %s\nwant: %s", got, want)
	}
}

// --- fromOllama (pure, no server) --------------------------------------------

func TestFromOllama(t *testing.T) {
	tests := []struct {
		name       string
		in         ollamaResponse
		wantStop   StopReason
		wantText   string
		wantBlocks int
	}{
		{
			name:       "plain answer",
			in:         ollamaResponse{Message: ollamaMessage{Role: "assistant", Content: "Hello!"}, DoneReason: "stop"},
			wantStop:   StopEndTurn,
			wantText:   "Hello!",
			wantBlocks: 1,
		},
		{
			// Ollama 0.40 says "stop" even when it wants tools (notes/m00.md §6).
			name: "tool call with done_reason stop",
			in: ollamaResponse{Message: ollamaMessage{Role: "assistant", ToolCalls: []ollamaToolCall{
				{ID: "call_x", Function: ollamaFunctionCall{Name: "get_current_time", Arguments: jsontext.Value(`{}`)}},
			}}, DoneReason: "stop"},
			wantStop:   StopToolUse,
			wantBlocks: 1, // empty content must not become an empty text block
		},
		{
			name: "text and tool call",
			in: ollamaResponse{Message: ollamaMessage{Role: "assistant", Content: "Let me check.", ToolCalls: []ollamaToolCall{
				{ID: "call_x", Function: ollamaFunctionCall{Name: "get_current_time", Arguments: jsontext.Value(`{}`)}},
			}}, DoneReason: "stop"},
			wantStop:   StopToolUse,
			wantText:   "Let me check.",
			wantBlocks: 2,
		},
		{
			name:       "cut off",
			in:         ollamaResponse{Message: ollamaMessage{Role: "assistant", Content: "The answer is"}, DoneReason: "length"},
			wantStop:   StopMaxTokens,
			wantText:   "The answer is",
			wantBlocks: 1,
		},
		{
			name:       "unknown done_reason is end_turn",
			in:         ollamaResponse{Message: ollamaMessage{Role: "assistant", Content: "ok"}, DoneReason: "unload"},
			wantStop:   StopEndTurn,
			wantText:   "ok",
			wantBlocks: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := NewOllama("http://unused", "qwen3:14b", 16384)
			got := o.fromOllama(tt.in)

			if got.StopReason != tt.wantStop {
				t.Errorf("StopReason = %q, want %q", got.StopReason, tt.wantStop)
			}
			if got.Text() != tt.wantText {
				t.Errorf("Text() = %q, want %q", got.Text(), tt.wantText)
			}
			if len(got.Content) != tt.wantBlocks {
				t.Errorf("len(Content) = %d, want %d: %+v", len(got.Content), tt.wantBlocks, got.Content)
			}
		})
	}
}

func TestFromOllamaUsage(t *testing.T) {
	o := NewOllama("http://unused", "qwen3:14b", 16384)
	got := o.fromOllama(ollamaResponse{
		Message:         ollamaMessage{Role: "assistant", Content: "hi"},
		DoneReason:      "stop",
		PromptEvalCount: 25,
		EvalCount:       7,
	})

	if got.Usage != (Usage{InputTokens: 25, OutputTokens: 7}) {
		t.Errorf("Usage = %+v, want {InputTokens:25 OutputTokens:7}", got.Usage)
	}
}

// A tool_use Input must always be a JSON object: the agent decodes it into the
// tool's argument struct, and the next request sends it back to the model.
func TestFromOllamaMissingArgumentsBecomeEmptyObject(t *testing.T) {
	for _, args := range []jsontext.Value{nil, jsontext.Value(`null`)} {
		o := NewOllama("http://unused", "qwen3:14b", 16384)
		got := o.fromOllama(ollamaResponse{Message: ollamaMessage{Role: "assistant", ToolCalls: []ollamaToolCall{
			{ID: "call_x", Function: ollamaFunctionCall{Name: "list_alerts", Arguments: args}},
		}}})

		if len(got.Content) != 1 {
			t.Fatalf("arguments %q: len(Content) = %d, want 1", args, len(got.Content))
		}
		if !sameJSON(t, got.Content[0].Input, []byte(`{}`)) {
			t.Errorf("arguments %q: Input = %q, want {}", args, got.Content[0].Input)
		}
	}
}

// IDs Ollama didn't send must be generated, and must never repeat: the agent
// matches every tool_result to its tool_use by this ID. Two calls of the SAME
// tool in one reply is the case where a name-based scheme would break.
func TestFromOllamaGeneratesUniqueIDs(t *testing.T) {
	o := NewOllama("http://unused", "qwen3:14b", 16384)
	call := ollamaToolCall{Function: ollamaFunctionCall{Name: "get_current_time", Arguments: jsontext.Value(`{}`)}}

	seen := map[string]bool{}
	for range 2 { // two replies, each with two ID-less calls of the same tool
		got := o.fromOllama(ollamaResponse{Message: ollamaMessage{Role: "assistant", ToolCalls: []ollamaToolCall{call, call}}})
		for _, b := range got.Content {
			if b.ID == "" {
				t.Fatalf("tool_use block without ID: %+v", b)
			}
			if seen[b.ID] {
				t.Errorf("ID %q generated twice", b.ID)
			}
			seen[b.ID] = true
		}
	}
	if len(seen) != 4 {
		t.Errorf("got %d unique IDs, want 4", len(seen))
	}
}

// --- Send: contract tests against a fake Ollama (httptest) -------------------

// TestOllamaSendTwoToolCalls is the main contract test: the request on the wire
// must match the golden file, and a reply with two tool calls (one without an
// ID) must come back as two tool_use blocks with distinct IDs.
func TestOllamaSendTwoToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// This handler runs in another goroutine: use t.Errorf, never t.Fatal.
		if r.Method != http.MethodPost || r.URL.Path != "/api/chat" {
			t.Errorf("got %s %s, want POST /api/chat", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		if want := readFile(t, "ollama_request.golden.json"); !sameJSON(t, body, want) {
			t.Errorf("request body mismatch\n got: %s\nwant: %s", body, want)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(readFile(t, "ollama_response_two_tools.json"))
	}))
	defer srv.Close()

	// Trailing slash on purpose: the URL must still be /api/chat, not //api/chat.
	o := NewOllama(srv.URL+"/", "qwen3:14b", 16384)
	resp, err := o.Send(t.Context(), goldenRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	if resp.StopReason != StopToolUse {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, StopToolUse)
	}
	if resp.Usage != (Usage{InputTokens: 180, OutputTokens: 40}) {
		t.Errorf("Usage = %+v, want {InputTokens:180 OutputTokens:40}", resp.Usage)
	}
	if len(resp.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2 tool_use blocks (no text block for empty content): %+v", len(resp.Content), resp.Content)
	}

	first, second := resp.Content[0], resp.Content[1]
	if first.Type != BlockToolUse || first.Name != "get_current_time" || first.ID != "call_k1" {
		t.Errorf("first block = %+v, want tool_use get_current_time with Ollama's ID call_k1", first)
	}
	if !sameJSON(t, first.Input, []byte(`{"timezone":"Asia/Dhaka"}`)) {
		t.Errorf("first Input = %s", first.Input)
	}
	if second.Type != BlockToolUse || second.Name != "list_alerts" {
		t.Errorf("second block = %+v, want tool_use list_alerts", second)
	}
	if second.ID == "" || second.ID == first.ID {
		t.Errorf("second ID = %q, want a generated ID different from %q", second.ID, first.ID)
	}
	// The hidden "thinking" field must never leak into the answer text.
	if txt := resp.Text(); txt != "" {
		t.Errorf("Text() = %q, want empty", txt)
	}
}

func TestOllamaSendNon200ReturnsAPIError(t *testing.T) {
	tests := []struct {
		status    int
		body      string
		retryable bool
	}{
		{http.StatusBadRequest, `{"error":"invalid tool schema"}`, false},
		{http.StatusNotFound, `{"error":"model 'qwen9:999b' not found"}`, false},
		{http.StatusInternalServerError, `{"error":"llama runner process has terminated"}`, true},
		{http.StatusServiceUnavailable, `{"error":"server busy"}`, true},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, tt.body, tt.status)
			}))
			defer srv.Close()

			_, err := NewOllama(srv.URL, "qwen3:14b", 16384).Send(t.Context(), goldenRequest())

			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v (%T), want *APIError", err, err)
			}
			if apiErr.Provider != "ollama" || apiErr.Status != tt.status {
				t.Errorf("APIError = {Provider:%q Status:%d}, want {Provider:\"ollama\" Status:%d}", apiErr.Provider, apiErr.Status, tt.status)
			}
			if !strings.Contains(apiErr.Body, tt.body) {
				t.Errorf("Body = %q, want it to contain %q", apiErr.Body, tt.body)
			}
			if apiErr.Retryable() != tt.retryable {
				t.Errorf("Retryable() = %v, want %v", apiErr.Retryable(), tt.retryable)
			}
		})
	}
}

// A broken proxy can answer with megabytes of HTML. The adapter must not read
// it all into memory (or into a log line): Body is capped at maxErrorBody.
func TestOllamaSendCapsErrorBody(t *testing.T) {
	huge := strings.Repeat("x", 1<<20) // 1 MiB
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, huge, http.StatusBadGateway)
	}))
	defer srv.Close()

	_, err := NewOllama(srv.URL, "qwen3:14b", 16384).Send(t.Context(), goldenRequest())

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v (%T), want *APIError", err, err)
	}
	if len(apiErr.Body) > maxErrorBody {
		t.Errorf("len(Body) = %d, want at most %d", len(apiErr.Body), maxErrorBody)
	}
}

// 200 with a body that isn't JSON is a broken server, not an API error: it
// must fail, but not as *APIError (there is no status to branch on).
func TestOllamaSendMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"message": {"role": "assistant", "content": "hi"`)) // truncated
	}))
	defer srv.Close()

	resp, err := NewOllama(srv.URL, "qwen3:14b", 16384).Send(t.Context(), goldenRequest())
	if err == nil {
		t.Fatalf("err = nil, resp = %+v; want a decode error", resp)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		t.Errorf("err = %v is *APIError, want a plain decode error", err)
	}
}

// Send must honour ctx: a cancelled context stops the call, and the error says
// so through the wrap chain (errors.Is), so the agent can tell "user pressed
// Ctrl+C" apart from "Ollama is broken".
func TestOllamaSendRespectsContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // hang until the client gives up
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := NewOllama(srv.URL, "qwen3:14b", 16384).Send(ctx, goldenRequest())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want it to wrap context.Canceled", err)
	}
}
