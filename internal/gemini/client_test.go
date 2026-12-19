package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// testImage starts like a JPEG so the MIME type is detected.
var testImage = []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00fake-jpeg-bytes")

const testKey = "test-key-0123456789abcdef"

// answer builds a generateContent answer whose first candidate holds parts.
func answer(parts ...map[string]any) map[string]any {
	return map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": parts},
			"finishReason": "STOP",
		}},
		"modelVersion":  "gemini-3.5-flash-001",
		"usageMetadata": map[string]any{"promptTokenCount": 1300, "candidatesTokenCount": 60, "thoughtsTokenCount": 40},
	}
}

// server answers every request with status and body (JSON-encoded unless
// it is a string) and records the last request.
func server(t *testing.T, status int, body any, got *http.Request, gotBody *[]byte) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if got != nil {
			*got = *r.Clone(context.Background())
		}
		if gotBody != nil {
			*gotBody = data
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if s, ok := body.(string); ok {
			_, _ = io.WriteString(w, s)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return New(testKey, "", time.Second).WithBaseURL(srv.URL)
}

func TestNewDefaults(t *testing.T) {
	c := New(" "+testKey+" ", "models/gemini-x", 0)
	if c.Model() != "gemini-x" || c.timeout != DefaultTimeout || c.key != testKey || c.baseURL != DefaultBaseURL || c.Name() != ocr.ReaderGemini {
		t.Errorf("client = %+v", c)
	}
	if New(testKey, " ", time.Second).Model() != DefaultModel {
		t.Error("empty model must fall back to the default")
	}
}

func TestReadMeter(t *testing.T) {
	var req http.Request
	var body []byte
	c := server(t, http.StatusOK, answer(
		map[string]any{"text": "thinking about the digits", "thought": true},
		map[string]any{"text": "```json\n{\"kind\":\"meter\",\"reading\":\"12345,6\",\"meter_type\":\"electricity\",\"confidence\":0.9,\"text\":\"kWh\"}\n```"},
	), &req, &body)

	ext, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}, Meter: true, Meters: []domain.MeterType{domain.MeterElectricity, domain.MeterGas}})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if v, ok := ext.ReadingValue(); !ok || v != 12345.6 || ext.MeterType != "electricity" || ext.Model != "gemini-3.5-flash-001" || ext.Elapsed <= 0 ||
		ext.PromptTokens != 1300 || ext.OutputTokens != 100 {
		t.Errorf("extraction = %s (%+v), tokens %d/%d", ext, ext, ext.PromptTokens, ext.OutputTokens)
	}

	if req.Method != http.MethodPost || req.URL.Path != "/v1beta/models/"+DefaultModel+":generateContent" {
		t.Errorf("request = %s %s", req.Method, req.URL.Path)
	}
	if req.Header.Get("x-goog-api-key") != testKey || strings.Contains(req.URL.String(), testKey) {
		t.Errorf("the key must travel in the header only: %v %v", req.Header, req.URL)
	}
	var sent generateRequest
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if sent.GenerationConfig.ResponseMimeType != "application/json" || len(sent.Contents) != 1 || len(sent.Contents[0].Parts) != 2 {
		t.Fatalf("request body = %s", body)
	}
	img, prompt := sent.Contents[0].Parts[0], sent.Contents[0].Parts[1]
	if img.InlineData == nil || img.InlineData.MimeType != "image/jpeg" || img.InlineData.Data != base64.StdEncoding.EncodeToString(testImage) {
		t.Errorf("image part = %+v", img)
	}
	for _, want := range []string{`"kind"`, "shows a utility meter", `"electricity", "gas"`} {
		if !strings.Contains(prompt.Text, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(string(body), "temperature") {
		t.Error("sampling parameters are deprecated for Gemini 3 models and must not be sent")
	}
}

func TestReadErrors(t *testing.T) {
	keyInvalid := map[string]any{"error": map[string]any{"code": 400, "message": "API key not valid. Please pass a valid API key.", "status": "INVALID_ARGUMENT"}}
	tests := []struct {
		name   string
		status int
		body   any
		want   error
	}{
		{"invalid key", http.StatusBadRequest, keyInvalid, ocr.ErrAuth},
		{"forbidden", http.StatusForbidden, map[string]any{"error": map[string]any{"code": 403, "message": "denied", "status": "PERMISSION_DENIED"}}, ocr.ErrAuth},
		{"model", http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "models/x is not found", "status": "NOT_FOUND"}}, ocr.ErrModelNotFound},
		{"quota", http.StatusTooManyRequests, map[string]any{"error": map[string]any{"code": 429, "message": "quota", "status": "RESOURCE_EXHAUSTED"}}, ocr.ErrQuota},
		{"overloaded", http.StatusServiceUnavailable, "upstream overloaded", ocr.ErrUnavailable},
		{"blocked", http.StatusOK, map[string]any{"promptFeedback": map[string]any{"blockReason": "SAFETY"}}, ocr.ErrInvalidResponse},
		{"no candidates", http.StatusOK, map[string]any{}, ocr.ErrInvalidResponse},
		{"not json", http.StatusOK, answer(map[string]any{"text": "I cannot read this"}), ocr.ErrInvalidResponse},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := server(t, tc.status, tc.body, nil, nil)
			_, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Errorf("error leaks the key: %v", err)
			}
		})
	}

	// A plain 400 is no key problem.
	c := server(t, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": 400, "message": "bad image", "status": "INVALID_ARGUMENT"}}, nil, nil)
	_, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || errors.Is(err, ocr.ErrAuth) || apiErr.Status != "INVALID_ARGUMENT" || !strings.Contains(err.Error(), "bad image") {
		t.Errorf("plain 400 = %v", err)
	}
}

func TestReadWithoutKeyOrImage(t *testing.T) {
	if _, err := New("", "", time.Second).Read(context.Background(), ocr.Request{Images: [][]byte{testImage}}); !errors.Is(err, ocr.ErrAuth) {
		t.Errorf("no key = %v", err)
	}
	if err := New("", "", time.Second).Check(context.Background()); !errors.Is(err, ocr.ErrAuth) {
		t.Errorf("Check without key = %v", err)
	}
	if _, err := New(testKey, "", time.Second).Read(context.Background(), ocr.Request{Images: [][]byte{testImage, {}}}); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("an empty image = %v", err)
	}
	if _, err := New(testKey, "", time.Second).Read(context.Background(), ocr.Request{}); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("no image = %v", err)
	}
}

func TestReadTimeoutAndUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
		}
	}))
	t.Cleanup(srv.Close)
	c := New(testKey, "", 50*time.Millisecond).WithBaseURL(srv.URL)
	if _, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("slow server = %v", err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	c = New(testKey, "", time.Second).WithBaseURL("http://" + addr)
	_, err = c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if !errors.Is(err, ocr.ErrUnavailable) || strings.Contains(err.Error(), testKey) {
		t.Errorf("closed port = %v", err)
	}
}

func TestCheck(t *testing.T) {
	var req http.Request
	c := server(t, http.StatusOK, map[string]any{"name": "models/" + DefaultModel}, &req, nil)
	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if req.Method != http.MethodGet || req.URL.Path != "/v1beta/models/"+DefaultModel || req.Header.Get("x-goog-api-key") != testKey {
		t.Errorf("request = %s %s", req.Method, req.URL.Path)
	}
	c = server(t, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "not found", "status": "NOT_FOUND"}}, nil, nil)
	if err := c.Check(context.Background()); !errors.Is(err, ocr.ErrModelNotFound) {
		t.Errorf("Check of a missing model = %v", err)
	}
}

func TestImageType(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	if got := imageType(png); got != "image/png" {
		t.Errorf("png = %q", got)
	}
	if got := imageType([]byte("not an image")); got != "image/jpeg" {
		t.Errorf("unknown = %q", got)
	}
}

func TestRedirectsAreRefused(t *testing.T) {
	hit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	t.Cleanup(target.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	c := New(testKey, "", time.Second).WithBaseURL(srv.URL)
	if _, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}}); err == nil {
		t.Error("a redirect must fail the request")
	}
	if hit {
		t.Error("the key was sent to the redirect target")
	}
}

// TestReadAlbum sends the photos of an album as parts before the prompt, in
// order, each with its own type.
func TestReadAlbum(t *testing.T) {
	var req http.Request
	var body []byte
	c := server(t, http.StatusOK, answer(map[string]any{"text": `{"kind":"receipt","amount":10,"confidence":0.9,"text":""}`}), &req, &body)
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	if _, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage, png}}); err != nil {
		t.Fatalf("Read: %v", err)
	}
	var sent generateRequest
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	parts := sent.Contents[0].Parts
	if len(parts) != 3 || parts[0].InlineData == nil || parts[0].InlineData.MimeType != "image/jpeg" ||
		parts[1].InlineData == nil || parts[1].InlineData.MimeType != "image/png" ||
		!strings.Contains(parts[2].Text, "The 2 images were sent together") {
		t.Errorf("parts = %+v", parts)
	}
}
