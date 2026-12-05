package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// Client transcribes voice messages too.
var _ llm.Transcriber = (*Client)(nil)

// transcribePrompt asks for the words only.
const transcribePrompt = "Transcribe this voice message exactly as spoken, in its own language. " +
	"Output only the words, with punctuation; no comments, no translation. If nobody speaks, output nothing."

// Transcribe implements llm.Transcriber: the audio inline (a voice message
// of Telegram is OGG/Opus, a few hundred kilobytes) with the prompt.
func (c *Client) Transcribe(ctx context.Context, audio []byte, mime, languages string) (string, llm.Usage, error) {
	if c.key == "" {
		return "", llm.Usage{}, fmt.Errorf("gemini: no API key: %w", ocr.ErrAuth)
	}
	if len(audio) == 0 {
		return "", llm.Usage{}, fmt.Errorf("%w: empty audio", domain.ErrValidation)
	}
	if mime == "" {
		mime = "audio/ogg"
	}
	prompt := transcribePrompt
	if languages != "" {
		// Without a hint a short, unclear message can come back in another
		// language altogether (Russian heard as Polish).
		prompt += " The speaker most likely speaks " + languages + "."
	}
	body := map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": base64.StdEncoding.EncodeToString(audio)}},
			map[string]any{"text": prompt},
		}}},
		"generationConfig": map[string]any{"temperature": 0, "thinkingConfig": map[string]any{"thinkingLevel": "low"}},
	}
	status, data, err := c.do(ctx, "transcribe", http.MethodPost, c.modelPath()+":generateContent", body)
	if err != nil {
		return "", llm.Usage{}, err
	}
	if status != http.StatusOK {
		return "", llm.Usage{}, apiError(status, data)
	}
	var cr chatResponse
	if err := json.Unmarshal(data, &cr); err != nil {
		return "", llm.Usage{}, fmt.Errorf("gemini: decode transcription: %w: %w", ocr.ErrInvalidResponse, err)
	}
	usage := llm.Usage{PromptTokens: cr.UsageMetadata.PromptTokenCount,
		OutputTokens: cr.UsageMetadata.CandidatesTokenCount + cr.UsageMetadata.ThoughtsTokenCount}
	if cr.PromptFeedback != nil && cr.PromptFeedback.BlockReason != "" {
		return "", usage, fmt.Errorf("gemini: audio blocked (%s): %w", cr.PromptFeedback.BlockReason, ocr.ErrInvalidResponse)
	}
	if len(cr.Candidates) == 0 {
		return "", usage, fmt.Errorf("gemini: no candidates: %w", ocr.ErrInvalidResponse)
	}
	var text strings.Builder
	for _, p := range cr.Candidates[0].Content.Parts {
		if !p.Thought && p.FunctionCall == nil {
			text.WriteString(p.Text)
		}
	}
	return strings.TrimSpace(text.String()), usage, nil
}
