package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
)

// chatServer answers POST /api/chat with reply (status 200 unless status is
// set) and records the decoded request.
func chatServer(t *testing.T, status int, reply map[string]any, got *map[string]any) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" || r.Method != http.MethodPost {
			http.Error(w, `{"error":"unexpected route"}`, http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if got != nil {
			if err := json.Unmarshal(body, got); err != nil {
				t.Errorf("decode request: %v", err)
			}
		}
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "gemma4:12b", 0)
}

var chatTools = []llm.Tool{{Name: "status", Description: "the home now",
	Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}}

func TestChatToolCall(t *testing.T) {
	var got map[string]any
	c := chatServer(t, 0, map[string]any{
		"model": "gemma4:12b",
		"message": map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{"function": map[string]any{"name": "status", "arguments": map[string]any{"x": 1}}},
		}},
		"done_reason": "stop", "prompt_eval_count": 1200, "eval_count": 15,
	}, &got)
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "be brief"},
		{Role: llm.RoleUser, Content: "is the power on?"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{Name: "status"}}},
		{Role: llm.RoleTool, ToolName: "status", Content: "| grid | yes |"},
	}
	r, err := c.Chat(context.Background(), msgs, chatTools, llm.Options{Temperature: 0.2, ContextTokens: 16384})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(r.Message.ToolCalls) != 1 || r.Message.ToolCalls[0].Name != "status" || r.Message.ToolCalls[0].Args["x"] != 1.0 ||
		r.Usage != (llm.Usage{PromptTokens: 1200, OutputTokens: 15}) || r.Model != "gemma4:12b" || r.FinishReason != "stop" {
		t.Errorf("reply = %+v", r)
	}
	if got["stream"] != false || got["think"] != false || got["model"] != "gemma4:12b" {
		t.Errorf("request flags = %v %v %v", got["stream"], got["think"], got["model"])
	}
	opts := got["options"].(map[string]any)
	if opts["num_ctx"] != 16384.0 || opts["temperature"] != 0.2 {
		t.Errorf("options = %v", opts)
	}
	m := got["messages"].([]any)
	if len(m) != 4 {
		t.Fatalf("messages = %v", m)
	}
	call := m[2].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if call["name"] != "status" || call["arguments"] == nil {
		t.Errorf("the call sent back = %v", call)
	}
	if res := m[3].(map[string]any); res["role"] != "tool" || res["tool_name"] != "status" || res["content"] != "| grid | yes |" {
		t.Errorf("the tool result = %v", res)
	}
	tool := got["tools"].([]any)[0].(map[string]any)
	if tool["type"] != "function" || tool["function"].(map[string]any)["name"] != "status" {
		t.Errorf("tools = %v", tool)
	}
}

func TestChatText(t *testing.T) {
	c := chatServer(t, 0, map[string]any{"message": map[string]any{"role": "assistant", "content": "Да, свет есть."}}, nil)
	r, err := c.Chat(context.Background(), []llm.Message{{Role: llm.RoleUser, Content: "?"}}, nil, llm.Options{})
	if err != nil || r.Message.Content != "Да, свет есть." || len(r.Message.ToolCalls) != 0 || r.Model != "gemma4:12b" {
		t.Errorf("reply = %+v, %v", r, err)
	}
}

func TestChatErrors(t *testing.T) {
	c := chatServer(t, http.StatusNotFound, map[string]any{"error": "model 'gemma4:12b' not found"}, nil)
	if _, err := c.Chat(context.Background(), nil, nil, llm.Options{}); !errors.Is(err, ErrModelNotFound) {
		t.Errorf("missing model: %v", err)
	}
	c = chatServer(t, http.StatusInternalServerError, map[string]any{"error": "runner crashed"}, nil)
	if _, err := c.Chat(context.Background(), nil, nil, llm.Options{}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("5xx: %v", err)
	}
	if _, err := New("", "", 0).Chat(context.Background(), nil, nil, llm.Options{}); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Errorf("no URL: %v", err)
	}
}
