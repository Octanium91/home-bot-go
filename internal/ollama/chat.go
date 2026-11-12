package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
)

// Client is a chat model too.
var _ llm.Chatter = (*Client)(nil)

// chatRequest is the body of POST /api/chat.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Tools    []chatTool    `json:"tools,omitempty"`
	// Stream and Think are sent explicitly (no omitempty): one JSON reply,
	// and no thinking (a thinking model would spend the time budget on its
	// thoughts; the tools carry the reasoning that matters).
	Stream  bool        `json:"stream"`
	Think   bool        `json:"think"`
	Options chatOptions `json:"options"`
}

type chatOptions struct {
	Temperature float64 `json:"temperature"`
	NumCtx      int     `json:"num_ctx,omitempty"`
	NumPredict  int     `json:"num_predict,omitempty"`
}

type chatMessage struct {
	Role      string         `json:"role"`
	Content   string         `json:"content"`
	ToolCalls []chatToolCall `json:"tool_calls,omitempty"`
	ToolName  string         `json:"tool_name,omitempty"`
}

type chatToolCall struct {
	Function struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"function"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// chatResponse is the body of a non-streaming POST /api/chat.
type chatResponse struct {
	Model           string      `json:"model"`
	Message         chatMessage `json:"message"`
	DoneReason      string      `json:"done_reason"`
	PromptEvalCount int         `json:"prompt_eval_count"`
	EvalCount       int         `json:"eval_count"`
	Error           string      `json:"error"`
}

// Chat implements llm.Chatter with POST /api/chat. Ollama gives tool calls
// no ids: a tool result names its tool (tool_name).
func (c *Client) Chat(ctx context.Context, messages []llm.Message, tools []llm.Tool, opts llm.Options) (*llm.Reply, error) {
	if !c.Enabled() {
		return nil, domain.ErrFeatureDisabled
	}
	req := chatRequest{
		Model:   c.model,
		Options: chatOptions{Temperature: opts.Temperature, NumCtx: opts.ContextTokens, NumPredict: opts.MaxTokens},
	}
	for _, m := range messages {
		cm := chatMessage{Role: string(m.Role), Content: m.Content, ToolName: m.ToolName}
		for _, tc := range m.ToolCalls {
			var call chatToolCall
			call.Function.Name, call.Function.Arguments = tc.Name, tc.Args
			if call.Function.Arguments == nil {
				call.Function.Arguments = map[string]any{}
			}
			cm.ToolCalls = append(cm.ToolCalls, call)
		}
		req.Messages = append(req.Messages, cm)
	}
	for _, t := range tools {
		req.Tools = append(req.Tools, chatTool{Type: "function", Function: chatFunction{
			Name: t.Name, Description: t.Description, Parameters: t.Parameters}})
	}

	status, body, err := c.do(ctx, "chat", http.MethodPost, "/api/chat", req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, c.apiError(status, errorMessage(status, body))
	}
	var cr chatResponse
	if err := json.Unmarshal(body, &cr); err != nil {
		return nil, fmt.Errorf("ollama: decode chat response: %w: %w", ErrInvalidResponse, err)
	}
	if cr.Error != "" {
		return nil, c.apiError(status, cr.Error)
	}
	reply := &llm.Reply{
		Message:      llm.Message{Role: llm.RoleAssistant, Content: cr.Message.Content},
		Usage:        llm.Usage{PromptTokens: cr.PromptEvalCount, OutputTokens: cr.EvalCount},
		Model:        cr.Model,
		FinishReason: cr.DoneReason,
	}
	if reply.Model == "" {
		reply.Model = c.model
	}
	for _, tc := range cr.Message.ToolCalls {
		if tc.Function.Name == "" {
			continue
		}
		reply.Message.ToolCalls = append(reply.Message.ToolCalls, llm.ToolCall{Name: tc.Function.Name, Args: tc.Function.Arguments})
	}
	return reply, nil
}
