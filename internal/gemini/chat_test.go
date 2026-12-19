package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

func TestChatToolCallsAndSignatures(t *testing.T) {
	var (
		req  http.Request
		body []byte
	)
	resp := answer(
		map[string]any{"text": "thinking", "thought": true},
		map[string]any{"functionCall": map[string]any{"id": "c3", "name": "outages", "args": map[string]any{"from": "2026-11-01"}},
			"thoughtSignature": "SIG_C"},
		map[string]any{"functionCall": map[string]any{"name": "status"}},
	)
	resp["usageMetadata"] = map[string]any{"promptTokenCount": 900, "candidatesTokenCount": 20, "thoughtsTokenCount": 30}
	c := server(t, http.StatusOK, resp, &req, &body)

	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "be brief"},
		{Role: llm.RoleUser, Content: "how was the week?"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "days", Args: map[string]any{"group_by": "week"}, Signature: "SIG_A"},
			{ID: "c2", Name: "status"},
		}},
		{Role: llm.RoleTool, ToolName: "days", ToolCallID: "c1", Content: "| week | 28 |"},
		{Role: llm.RoleTool, ToolName: "status", ToolCallID: "c2", Content: "| grid | yes |"},
	}
	tools := []llm.Tool{{Name: "days", Description: "d", Parameters: map[string]any{"type": "object"}}}
	r, err := c.Chat(context.Background(), msgs, tools, llm.Options{Temperature: 0.2, MaxTokens: 512})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if req.Header.Get("x-goog-api-key") != testKey || req.URL.Path != "/v1beta/models/gemini-3.5-flash:generateContent" {
		t.Errorf("request %s, key %q", req.URL.Path, req.Header.Get("x-goog-api-key"))
	}
	if len(r.Message.ToolCalls) != 2 || r.Message.ToolCalls[0].Signature != "SIG_C" || r.Message.ToolCalls[0].ID != "c3" ||
		r.Message.ToolCalls[0].Args["from"] != "2026-11-01" || r.Message.ToolCalls[1].Name != "status" ||
		r.Message.Content != "" || r.Usage != (llm.Usage{PromptTokens: 900, OutputTokens: 50}) {
		t.Errorf("reply = %+v", r)
	}

	var sent struct {
		SystemInstruction chatContent   `json:"systemInstruction"`
		Contents          []chatContent `json:"contents"`
		Tools             []chatTools   `json:"tools"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if sent.SystemInstruction.Parts[0].Text != "be brief" || len(sent.Tools) != 1 || sent.Tools[0].FunctionDeclarations[0].Name != "days" {
		t.Errorf("system %+v, tools %+v", sent.SystemInstruction, sent.Tools)
	}
	// user, model (both calls, the signature on the first), user (both
	// results in one content, in order).
	if len(sent.Contents) != 3 {
		t.Fatalf("contents = %+v", sent.Contents)
	}
	model := sent.Contents[1]
	if model.Role != "model" || len(model.Parts) != 2 || model.Parts[0].ThoughtSignature != "SIG_A" ||
		model.Parts[0].FunctionCall.ID != "c1" || model.Parts[1].ThoughtSignature != "" {
		t.Errorf("model content = %+v", model)
	}
	results := sent.Contents[2]
	if results.Role != "user" || len(results.Parts) != 2 || results.Parts[0].FunctionResponse.Name != "days" ||
		results.Parts[0].FunctionResponse.ID != "c1" || results.Parts[0].FunctionResponse.Response["result"] != "| week | 28 |" ||
		results.Parts[1].FunctionResponse.Name != "status" {
		t.Errorf("results = %+v", results)
	}
}

func TestChatText(t *testing.T) {
	c := server(t, http.StatusOK, answer(map[string]any{"text": "Да, "}, map[string]any{"text": "свет есть."}), nil, nil)
	r, err := c.Chat(context.Background(), []llm.Message{{Role: llm.RoleUser, Content: "?"}}, nil, llm.Options{})
	if err != nil || r.Message.Content != "Да, свет есть." || r.Model != "gemini-3.5-flash-001" || r.FinishReason != "STOP" {
		t.Errorf("reply = %+v, %v", r, err)
	}
}

func TestChatErrors(t *testing.T) {
	c := server(t, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"message": "quota", "status": "RESOURCE_EXHAUSTED"}}, nil, nil)
	if _, err := c.Chat(context.Background(), nil, nil, llm.Options{}); !errors.Is(err, ocr.ErrQuota) {
		t.Errorf("429: %v", err)
	}
	if _, err := New("", "", 0).Chat(context.Background(), nil, nil, llm.Options{}); !errors.Is(err, ocr.ErrAuth) {
		t.Errorf("no key: %v", err)
	}
	c = server(t, http.StatusOK, map[string]any{"candidates": []any{}}, nil, nil)
	if _, err := c.Chat(context.Background(), nil, nil, llm.Options{}); !errors.Is(err, ocr.ErrInvalidResponse) {
		t.Errorf("no candidates: %v", err)
	}
}

func TestChatRetryDelayAndThinking(t *testing.T) {
	body := map[string]any{"error": map[string]any{"code": 429, "status": "RESOURCE_EXHAUSTED", "message": "quota",
		"details": []any{
			map[string]any{"@type": "type.googleapis.com/google.rpc.QuotaFailure"},
			map[string]any{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "16.1s"},
		}}}
	c := server(t, http.StatusTooManyRequests, body, nil, nil)
	_, err := c.Chat(context.Background(), nil, nil, llm.Options{})
	if d, ok := llm.RetryAfter(err); !ok || d != 16100*time.Millisecond || !errors.Is(err, ocr.ErrQuota) {
		t.Errorf("retry after = %v %v (%v)", d, ok, err)
	}
	var sent []byte
	c = server(t, http.StatusOK, answer(map[string]any{"text": "ok"}), nil, &sent)
	if _, err := c.Chat(context.Background(), nil, nil, llm.Options{Thinking: "low"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sent), `"thinkingConfig":{"thinkingLevel":"low"}`) {
		t.Errorf("request = %s", sent)
	}
}

func TestChatSearch(t *testing.T) {
	var body []byte
	c := server(t, http.StatusOK, answer(map[string]any{"text": "EVENTS: -"}), nil, &body)
	if _, err := c.Chat(context.Background(), []llm.Message{{Role: llm.RoleUser, Content: "?"}}, nil, llm.Options{Search: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"tools":[{"google_search":{}}]`) {
		t.Errorf("request = %s", body)
	}
}

// The URL context tool: the request names it, and the reply tells whether
// the page was fetched (every page a success) or not (no metadata, or a
// page that failed).
func TestChatURLContext(t *testing.T) {
	withMeta := func(statuses ...string) map[string]any {
		a := answer(map[string]any{"text": "The title\nThe text of the page."})
		if statuses != nil {
			var pages []any
			for _, s := range statuses {
				pages = append(pages, map[string]any{"retrievedUrl": "https://example.com/a", "urlRetrievalStatus": s})
			}
			a["candidates"].([]any)[0].(map[string]any)["urlContextMetadata"] = map[string]any{"urlMetadata": pages}
		}
		return a
	}
	ask := []llm.Message{{Role: llm.RoleUser, Content: "Fetch https://example.com/a"}}
	var body []byte
	c := server(t, http.StatusOK, withMeta("URL_RETRIEVAL_STATUS_SUCCESS"), nil, &body)
	r, err := c.Chat(context.Background(), ask, nil, llm.Options{URLContext: true})
	if err != nil || r.URLFailed || r.Message.Content != "The title\nThe text of the page." {
		t.Errorf("a fetched page = %+v, %v", r, err)
	}
	if !strings.Contains(string(body), `"tools":[{"url_context":{}}]`) {
		t.Errorf("request = %s", body)
	}
	for name, a := range map[string]map[string]any{
		"an error":    withMeta("URL_RETRIEVAL_STATUS_ERROR"),
		"unsafe":      withMeta("URL_RETRIEVAL_STATUS_UNSAFE"),
		"one of two":  withMeta("URL_RETRIEVAL_STATUS_SUCCESS", "URL_RETRIEVAL_STATUS_PAYWALL"),
		"no metadata": withMeta(),
	} {
		c := server(t, http.StatusOK, a, nil, nil)
		if r, err := c.Chat(context.Background(), ask, nil, llm.Options{URLContext: true}); err != nil || !r.URLFailed {
			t.Errorf("%s: %+v, %v", name, r, err)
		}
	}
	// Without the option nothing is asked for and nothing is told.
	c = server(t, http.StatusOK, withMeta(), nil, &body)
	if r, err := c.Chat(context.Background(), ask, nil, llm.Options{}); err != nil || r.URLFailed || strings.Contains(string(body), "url_context") {
		t.Errorf("without the option = %+v, %v, %s", r, err, body)
	}
}
