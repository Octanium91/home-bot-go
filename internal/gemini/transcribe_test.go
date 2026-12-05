package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/ocr"
)

func TestTranscribe(t *testing.T) {
	var body []byte
	resp := answer(map[string]any{"text": " Сколько вчера было света? "})
	resp["usageMetadata"] = map[string]any{"promptTokenCount": 120, "candidatesTokenCount": 8}
	c := server(t, http.StatusOK, resp, nil, &body)
	text, usage, err := c.Transcribe(context.Background(), []byte("OggS-voice"), "audio/ogg", "Ukrainian or Russian")
	if err != nil || text != "Сколько вчера было света?" || usage.PromptTokens != 120 {
		t.Fatalf("transcribe = %q, %+v, %v", text, usage, err)
	}
	var sent struct {
		Contents []struct {
			Parts []struct {
				InlineData *struct {
					MimeType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatal(err)
	}
	p := sent.Contents[0].Parts
	if len(p) != 2 || p[0].InlineData == nil || p[0].InlineData.MimeType != "audio/ogg" || p[0].InlineData.Data != "T2dnUy12b2ljZQ==" ||
		!strings.HasSuffix(p[1].Text, "most likely speaks Ukrainian or Russian.") {
		t.Errorf("request parts = %+v", p)
	}
	if _, _, err := New("", "", 0).Transcribe(context.Background(), []byte("x"), "", ""); !errors.Is(err, ocr.ErrAuth) {
		t.Errorf("no key: %v", err)
	}
}
