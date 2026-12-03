package llm

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// ollamaTemperature is low on purpose: tool calling needs exact names and valid
// JSON arguments, and randomness makes both less reliable.
const ollamaTemperature = 0.2

// Ollama is the Provider for a local Ollama server, using its native
// /api/chat endpoint (not its OpenAI-compatible one). It is the default
// provider: free, and the data never leaves the house.
//
// It is safe for concurrent use: the only mutable state is nextID, which is atomic.
type Ollama struct {
	BaseURL string       // e.g. "http://localhost:11434", without a trailing slash
	Model   string       // used when Request.Model is empty, e.g. "qwen3:14b"
	NumCtx  int          // context window in tokens; too small and Ollama silently drops the start of long conversations
	HTTP    *http.Client // its Timeout is the deadline for one whole call

	nextID atomic.Int64 // counter for tool-call IDs that Ollama didn't send
}

// NewOllama returns an Ollama provider with a 5-minute HTTP timeout: a local
// model can be slow, especially on the first (cold) call, but no call may hang forever.
func NewOllama(baseURL, model string, numCtx int) *Ollama {
	return &Ollama{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Model:   model,
		NumCtx:  numCtx,
		HTTP:    &http.Client{Timeout: 5 * time.Minute},
	}
}

// --- Ollama wire types ------------------------------------------------------
// Only this file knows these shapes. Nothing outside the adapter may use them:
// the rest of the agent speaks the neutral types from types.go.

// ollamaRequest is the body of POST /api/chat.
type ollamaRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Tools    []ollamaTool    `json:"tools,omitzero"`
	Stream   bool            `json:"stream"` // always false: no omitzero, because Ollama streams when the field is missing
	Options  ollamaOptions   `json:"options"`
}

type ollamaOptions struct {
	NumCtx      int     `json:"num_ctx,omitzero"`
	NumPredict  int     `json:"num_predict,omitzero"` // Ollama's name for max output tokens
	Temperature float64 `json:"temperature"`
}

// ollamaMessage is one chat message. Roles: "system", "user", "assistant", "tool".
// Unlike the neutral format, Content is a plain string, tool calls ride on the
// assistant message, and every tool result is its own "tool" message.
type ollamaMessage struct {
	Role      string           `json:"role"`
	Content   string           `json:"content"`
	ToolCalls []ollamaToolCall `json:"tool_calls,omitzero"`
	ToolName  string           `json:"tool_name,omitzero"` // role "tool" only: which tool produced this result
}

type ollamaToolCall struct {
	ID       string             `json:"id,omitzero"` // newer Ollama versions send one; older ones don't
	Function ollamaFunctionCall `json:"function"`
}

type ollamaFunctionCall struct {
	Name      string         `json:"name"`
	Arguments jsontext.Value `json:"arguments"` // a JSON object (OpenAI sends a string here; Ollama doesn't)
}

type ollamaTool struct {
	Type     string             `json:"type"` // always "function"
	Function ollamaToolFunction `json:"function"`
}

type ollamaToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  jsontext.Value `json:"parameters"` // JSON Schema, passed through from Tool.InputSchema
}

// ollamaResponse is the body Ollama returns for a non-streaming /api/chat call.
// Fields we don't use (created_at, durations, ...) are ignored when decoding.
type ollamaResponse struct {
	Model           string        `json:"model"`
	Message         ollamaMessage `json:"message"`
	Done            bool          `json:"done"`
	DoneReason      string        `json:"done_reason"`       // "stop" or "length"; "stop" even for tool calls!
	PromptEvalCount int           `json:"prompt_eval_count"` // input tokens
	EvalCount       int           `json:"eval_count"`        // output tokens (thinking included)
}

// --- Provider ---------------------------------------------------------------

// maxResponseBody caps a successful reply. A real chat reply is a few KB; the
// cap only exists so a broken server can't make us buffer gigabytes.
const maxResponseBody = 32 << 20 // 32 MiB

// Send translates req to Ollama's format, calls POST {BaseURL}/api/chat, and
// translates the reply back. A non-200 status comes back as *APIError; every
// other failure is wrapped with "ollama: ..." and keeps its cause for errors.Is
// (for example context.Canceled).
func (o *Ollama) Send(ctx context.Context, req Request) (*Response, error) {
	body, err := json.Marshal(o.toOllama(req))
	if err != nil {
		return nil, fmt.Errorf("ollama: encode request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.BaseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("ollama: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := o.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("ollama: send request: %w", err)
	}
	defer func() { _ = httpResp.Body.Close() }()

	if httpResp.StatusCode != http.StatusOK {
		// Read only the start of the body: enough to see what went wrong,
		// never enough to flood memory or a log line. A read error here is
		// ignored on purpose: the status code is the real error.
		errBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxErrorBody))
		return nil, &APIError{
			Provider: "ollama",
			Status:   httpResp.StatusCode,
			Body:     strings.TrimSpace(string(errBody)),
		}
	}

	var out ollamaResponse
	if err := json.UnmarshalRead(io.LimitReader(httpResp.Body, maxResponseBody), &out); err != nil {
		return nil, fmt.Errorf("ollama: decode response: %w", err)
	}
	return o.fromOllama(out), nil
}

// toOllama translates a neutral Request into an Ollama request body. It is pure
// (no I/O), so it can be tested without a server.
func (o *Ollama) toOllama(req Request) ollamaRequest {
	model := req.Model
	if model == "" {
		model = o.Model
	}

	var messages []ollamaMessage
	if req.System != "" {
		messages = append(messages, ollamaMessage{Role: "system", Content: req.System})
	}

	// tool_result blocks only carry the ID, but Ollama wants the tool's name.
	// The matching tool_use always comes earlier in the history, so we record
	// ID → name as we walk forward.
	toolNames := map[string]string{}

	for _, message := range req.Messages {
		// One neutral Message becomes at most one Ollama message (plus any
		// "tool" messages). Collect its parts first, append once at the end.
		var text strings.Builder
		var calls []ollamaToolCall

		for _, block := range message.Content {
			switch block.Type {
			case BlockText:
				text.WriteString(block.Text)

			case BlockToolUse:
				toolNames[block.ID] = block.Name
				args := block.Input
				if len(args) == 0 {
					args = jsontext.Value(`{}`) // a tool with no arguments still needs an object
				}
				calls = append(calls, ollamaToolCall{
					ID:       block.ID,
					Function: ollamaFunctionCall{Name: block.Name, Arguments: args},
				})

			case BlockToolResult:
				messages = append(messages, ollamaMessage{
					Role:     "tool",
					Content:  block.Content,
					ToolName: toolNames[block.ToolUseID],
				})
			}
		}

		// A user message that held only tool results has nothing left to send.
		if text.Len() > 0 || len(calls) > 0 {
			messages = append(messages, ollamaMessage{
				Role:      string(message.Role),
				Content:   text.String(),
				ToolCalls: calls,
			})
		}
	}

	var tools []ollamaTool
	for _, t := range req.Tools {
		tools = append(tools, ollamaTool{
			Type: "function",
			Function: ollamaToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.InputSchema,
			},
		})
	}

	return ollamaRequest{
		Model:    model,
		Messages: messages,
		Tools:    tools,
		Stream:   false,
		Options: ollamaOptions{
			NumCtx:      o.NumCtx,
			NumPredict:  req.MaxTokens,
			Temperature: ollamaTemperature,
		},
	}
}

// fromOllama translates an Ollama reply into a neutral Response. It is pure
// except for o.nextID, which hands out IDs for tool calls that arrived without one.
func (o *Ollama) fromOllama(r ollamaResponse) *Response {
	var content []ContentBlock
	if r.Message.Content != "" {
		content = append(content, ContentBlock{Type: BlockText, Text: r.Message.Content})
	}

	for _, call := range r.Message.ToolCalls {
		id := call.ID
		if id == "" {
			// The agent matches each tool_result to its tool_use by ID, so an
			// ID must be unique even when one reply calls the same tool twice.
			id = fmt.Sprintf("ollama_call_%d", o.nextID.Add(1))
		}
		args := call.Function.Arguments
		if len(args) == 0 || string(args) == "null" {
			args = jsontext.Value(`{}`) // tools always decode an object
		}
		content = append(content, ContentBlock{
			Type:  BlockToolUse,
			ID:    id,
			Name:  call.Function.Name,
			Input: args,
		})
	}

	// Decide by the tool calls, not by done_reason: Ollama says "stop" even
	// when it is waiting for tool results.
	stop := StopEndTurn
	switch {
	case len(r.Message.ToolCalls) > 0:
		stop = StopToolUse
	case r.DoneReason == "length":
		stop = StopMaxTokens
	}

	return &Response{
		Content:    content,
		StopReason: stop,
		Usage: Usage{
			InputTokens:  r.PromptEvalCount,
			OutputTokens: r.EvalCount,
		},
	}
}
