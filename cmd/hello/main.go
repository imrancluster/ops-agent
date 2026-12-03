// Command hello sends one prompt to the local Ollama model and prints the
// answer and its token usage. It is the smallest end-to-end check that the
// llm package works against a real model (M01 task 4).
//
//	go run ./cmd/hello
//	go run ./cmd/hello -system "You are an angry teacher."
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/imrancluster/ops-agent/internal/llm"
)

func main() {
	system := flag.String("system", "", "optional system prompt")
	prompt := flag.String("prompt", "Introduce yourself in one line.", "the user message")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	provider := llm.NewOllama("http://localhost:11434", "qwen3:14b", 16384)
	resp, err := provider.Send(ctx, llm.Request{
		MaxTokens: 2048, // qwen3 "thinks" first, and thinking tokens count too
		System:    *system,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: *prompt}}},
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "hello:", err)
		os.Exit(1)
	}

	fmt.Println(resp.Text())
	fmt.Printf("\n[stop=%s input=%d output=%d tokens]\n",
		resp.StopReason, resp.Usage.InputTokens, resp.Usage.OutputTokens)
}
