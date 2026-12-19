package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// Client is a chat model too.
var _ llm.Chatter = (*Client)(nil)

// chatPart is one part of a content of a chat: text, a function call (with
// the thought signature the model attached to it) or a function's result.
type chatPart struct {
	Text             string            `json:"text,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	FunctionCall     *functionCall     `json:"functionCall,omitempty"`
	FunctionResponse *functionResponse `json:"functionResponse,omitempty"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
}

type functionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type functionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type chatContent struct {
	Role  string     `json:"role,omitempty"`
	Parts []chatPart `json:"parts"`
}

type functionDeclaration struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type chatTools struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type chatGenerationConfig struct {
	Temperature     float64         `json:"temperature"`
	MaxOutputTokens int             `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *thinkingConfig `json:"thinkingConfig,omitempty"`
}

type thinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel"`
}

// chatRequest is the body of POST models/{model}:generateContent with tools.
type chatRequest struct {
	SystemInstruction *chatContent         `json:"systemInstruction,omitempty"`
	Contents          []chatContent        `json:"contents"`
	Tools             []any                `json:"tools,omitempty"`
	GenerationConfig  chatGenerationConfig `json:"generationConfig"`
}

type chatResponse struct {
	Candidates []struct {
		Content      chatContent `json:"content"`
		FinishReason string      `json:"finishReason"`
		// URLContextMetadata lists the pages the URL context tool was to
		// fetch and how each went.
		URLContextMetadata *struct {
			URLMetadata []struct {
				RetrievedURL       string `json:"retrievedUrl"`
				URLRetrievalStatus string `json:"urlRetrievalStatus"`
			} `json:"urlMetadata"`
		} `json:"urlContextMetadata"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
		ThoughtsTokenCount   int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
	ModelVersion string `json:"modelVersion"`
}

// urlRetrieved is the status of a page the URL context tool fetched.
const urlRetrieved = "URL_RETRIEVAL_STATUS_SUCCESS"

// Chat implements llm.Chatter. The system message becomes the system
// instruction; the results of the calls of one model turn go back together
// as one user content, in order; each call carries its thought signature
// back (Gemini 3 validates them).
func (c *Client) Chat(ctx context.Context, messages []llm.Message, tools []llm.Tool, opts llm.Options) (*llm.Reply, error) {
	if c.key == "" {
		return nil, fmt.Errorf("gemini: no API key: %w", ocr.ErrAuth)
	}
	req := chatRequest{GenerationConfig: chatGenerationConfig{Temperature: opts.Temperature, MaxOutputTokens: opts.MaxTokens}}
	if opts.Thinking != "" {
		req.GenerationConfig.ThinkingConfig = &thinkingConfig{ThinkingLevel: opts.Thinking}
	}
	var system []string
	for _, m := range messages {
		switch m.Role {
		case llm.RoleSystem:
			system = append(system, m.Content)
		case llm.RoleUser:
			req.Contents = append(req.Contents, chatContent{Role: "user", Parts: []chatPart{{Text: m.Content}}})
		case llm.RoleAssistant:
			cc := chatContent{Role: "model"}
			if m.Content != "" {
				cc.Parts = append(cc.Parts, chatPart{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				cc.Parts = append(cc.Parts, chatPart{
					FunctionCall:     &functionCall{ID: tc.ID, Name: tc.Name, Args: tc.Args},
					ThoughtSignature: tc.Signature,
				})
			}
			if len(cc.Parts) > 0 {
				req.Contents = append(req.Contents, cc)
			}
		case llm.RoleTool:
			part := chatPart{FunctionResponse: &functionResponse{
				ID: m.ToolCallID, Name: m.ToolName, Response: map[string]any{"result": m.Content}}}
			if n := len(req.Contents); n > 0 && req.Contents[n-1].Role == "user" && req.Contents[n-1].Parts[0].FunctionResponse != nil {
				req.Contents[n-1].Parts = append(req.Contents[n-1].Parts, part)
			} else {
				req.Contents = append(req.Contents, chatContent{Role: "user", Parts: []chatPart{part}})
			}
		}
	}
	if len(system) > 0 {
		req.SystemInstruction = &chatContent{Parts: []chatPart{{Text: strings.Join(system, "\n\n")}}}
	}
	if len(tools) > 0 {
		decls := make([]functionDeclaration, 0, len(tools))
		for _, t := range tools {
			decls = append(decls, functionDeclaration{Name: t.Name, Description: t.Description, Parameters: t.Parameters})
		}
		req.Tools = append(req.Tools, chatTools{FunctionDeclarations: decls})
	}
	if opts.Search {
		req.Tools = append(req.Tools, map[string]any{"google_search": map[string]any{}})
	}
	if opts.URLContext {
		req.Tools = append(req.Tools, map[string]any{"url_context": map[string]any{}})
	}

	status, data, err := c.do(ctx, "chat", http.MethodPost, c.modelPath()+":generateContent", req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, apiError(status, data)
	}
	var cr chatResponse
	if err := json.Unmarshal(data, &cr); err != nil {
		return nil, fmt.Errorf("gemini: decode chat response: %w: %w", ocr.ErrInvalidResponse, err)
	}
	if cr.PromptFeedback != nil && cr.PromptFeedback.BlockReason != "" {
		return nil, fmt.Errorf("gemini: prompt blocked (%s): %w", cr.PromptFeedback.BlockReason, ocr.ErrInvalidResponse)
	}
	if len(cr.Candidates) == 0 {
		return nil, fmt.Errorf("gemini: no candidates: %w", ocr.ErrInvalidResponse)
	}
	cand := cr.Candidates[0]
	reply := &llm.Reply{
		Message: llm.Message{Role: llm.RoleAssistant},
		Usage: llm.Usage{PromptTokens: cr.UsageMetadata.PromptTokenCount,
			OutputTokens: cr.UsageMetadata.CandidatesTokenCount + cr.UsageMetadata.ThoughtsTokenCount},
		Model:        cr.ModelVersion,
		FinishReason: cand.FinishReason,
	}
	if reply.Model == "" {
		reply.Model = c.model
	}
	var text strings.Builder
	for _, p := range cand.Content.Parts {
		switch {
		case p.FunctionCall != nil:
			reply.Message.ToolCalls = append(reply.Message.ToolCalls, llm.ToolCall{
				ID: p.FunctionCall.ID, Name: p.FunctionCall.Name, Args: p.FunctionCall.Args, Signature: p.ThoughtSignature})
		case !p.Thought:
			text.WriteString(p.Text)
		}
	}
	reply.Message.Content = text.String()
	if opts.URLContext {
		// Fetched: the tool reports at least one page, every one a success.
		meta := cand.URLContextMetadata
		reply.URLFailed = meta == nil || len(meta.URLMetadata) == 0
		for i := 0; meta != nil && i < len(meta.URLMetadata); i++ {
			if meta.URLMetadata[i].URLRetrievalStatus != urlRetrieved {
				reply.URLFailed = true
			}
		}
	}
	return reply, nil
}
