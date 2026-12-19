package ollama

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

// testImage is a fake photo; the client never inspects the bytes.
var testImage = []byte("\xff\xd8\xff\xe0fake-jpeg-bytes")

// capturedRequest records what the fake server received.
type capturedRequest struct {
	raw    []byte
	method string
	path   string
	req    generateRequest
	format map[string]any
}

// generateServer returns an httptest server answering POST /api/generate
// with the given model reply and recording the request into cap (may be nil).
func generateServer(t *testing.T, reply string, cap *capturedRequest) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" || r.Method != http.MethodPost {
			http.Error(w, `{"error":"unexpected route"}`, http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		if cap != nil {
			cap.raw = body
			cap.method = r.Method
			cap.path = r.URL.Path
			if err := json.Unmarshal(body, &cap.req); err != nil {
				t.Errorf("decode request: %v", err)
			}
			var withFormat struct {
				Format map[string]any `json:"format"`
			}
			_ = json.Unmarshal(body, &withFormat)
			cap.format = withFormat.Format
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":             "test-vision:latest",
			"response":          reply,
			"done":              true,
			"done_reason":       "stop",
			"prompt_eval_count": 1500, "eval_count": 40,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestNew_Defaults(t *testing.T) {
	t.Parallel()

	off := New("", "", 0)
	if off.Enabled() {
		t.Fatal("client with empty base URL must be disabled")
	}
	var nilClient *Client
	if nilClient.Enabled() {
		t.Fatal("nil client must report disabled")
	}

	on := New("http://ollama:11434/", "", 0)
	if !on.Enabled() {
		t.Fatal("client with base URL must be enabled")
	}
	if got := on.BaseURL(); got != "http://ollama:11434" {
		t.Fatalf("BaseURL: trailing slash not trimmed: %q", got)
	}
	if on.Model() != DefaultModel {
		t.Fatalf("Model: got %q want %q", on.Model(), DefaultModel)
	}
	if on.Timeout() != DefaultTimeout {
		t.Fatalf("Timeout: got %s want %s", on.Timeout(), DefaultTimeout)
	}

	custom := New("http://x", "llama3.2-vision:11b", 5*time.Second)
	if custom.Model() != "llama3.2-vision:11b" || custom.Timeout() != 5*time.Second {
		t.Fatalf("custom settings not kept: %+v", custom)
	}
}

func TestDisabledClient(t *testing.T) {
	t.Parallel()
	c := New("", "qwen2.5vl", time.Second)
	ctx := context.Background()

	if _, err := c.Read(ctx, ocr.Request{Images: [][]byte{testImage}}); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Fatalf("Extract: got %v want ErrFeatureDisabled", err)
	}
	if err := c.Ping(ctx); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Fatalf("Ping: got %v want ErrFeatureDisabled", err)
	}
	if _, err := c.Models(ctx); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Fatalf("Models: got %v want ErrFeatureDisabled", err)
	}
	if _, err := c.HasModel(ctx); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Fatalf("HasModel: got %v want ErrFeatureDisabled", err)
	}
}

func TestExtract_RequestBody(t *testing.T) {
	t.Parallel()
	var cap capturedRequest
	srv := generateServer(t, `{"kind":"unknown","amount":null,"currency":null,"date":null,"category":null,"reading":null,"meter_type":null,"confidence":0.1,"text":""}`, &cap)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	ext, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if ext.PromptTokens != 1500 || ext.OutputTokens != 40 {
		t.Errorf("usage = %d/%d", ext.PromptTokens, ext.OutputTokens)
	}

	if cap.method != http.MethodPost || cap.path != "/api/generate" {
		t.Fatalf("request went to %s %s", cap.method, cap.path)
	}
	if cap.req.Model != "qwen2.5vl" {
		t.Errorf("model: got %q", cap.req.Model)
	}
	if cap.req.Prompt == "" || !strings.Contains(cap.req.Prompt, `"kind"`) {
		t.Errorf("prompt missing or does not describe the JSON contract")
	}
	if len(cap.req.Images) != 1 || cap.req.Images[0] != base64.StdEncoding.EncodeToString(testImage) {
		t.Errorf("images: got %v", cap.req.Images)
	}
	if !strings.Contains(string(cap.raw), `"stream":false`) {
		t.Errorf("request body must contain \"stream\":false: %s", cap.raw)
	}
	if !strings.Contains(string(cap.raw), `"think":false`) {
		t.Errorf("request body must switch thinking off: %s", cap.raw)
	}
	if !strings.Contains(string(cap.raw), `"temperature":0`) {
		t.Errorf("request body must set temperature 0: %s", cap.raw)
	}
	if cap.format == nil || cap.format["type"] != "object" {
		t.Fatalf("format must be a JSON schema object: %v", cap.format)
	}
	props, ok := cap.format["properties"].(map[string]any)
	if !ok {
		t.Fatalf("format.properties missing: %v", cap.format)
	}
	for _, key := range []string{"kind", "amount", "currency", "date", "period", "category", "reading", "meter_type", "confidence", "text"} {
		if _, ok := props[key]; !ok {
			t.Errorf("format.properties lacks %q", key)
		}
	}
	req, ok := cap.format["required"].([]any)
	if !ok || len(req) != 11 {
		t.Errorf("format.required: got %v", cap.format["required"])
	}
}

func TestExtract_Receipt(t *testing.T) {
	t.Parallel()
	reply := `{"kind":"receipt","amount":1234.56,"currency":"UAH","date":"2024-03-05","category":"electricity","reading":null,"meter_type":null,"confidence":0.92,"text":"ЕЛЕКТРОЕНЕРГІЯ до сплати 1234,56 грн"}`
	srv := generateServer(t, reply, nil)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	ext, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if !ext.IsReceipt() || ext.IsMeter() {
		t.Fatalf("kind: got %q", ext.Kind)
	}
	if minor, ok := ext.AmountMinor(); !ok || minor != 123456 {
		t.Errorf("AmountMinor: got %d,%v", minor, ok)
	}
	if cur, ok := ext.CurrencyCode(); !ok || cur != domain.CurrencyUAH {
		t.Errorf("CurrencyCode: got %q,%v", cur, ok)
	}
	if d, ok := ext.ParsedDate(); !ok || d.Format("2006-01-02") != "2024-03-05" {
		t.Errorf("ParsedDate: got %v,%v", d, ok)
	}
	if cat, ok := ext.UtilityCategory(); !ok || cat != domain.CategoryElectricity {
		t.Errorf("UtilityCategory: got %q,%v", cat, ok)
	}
	if _, ok := ext.Meter(); ok {
		t.Errorf("Meter must be invalid for a receipt")
	}
	if ext.Reading != nil {
		t.Errorf("Reading must be nil for a receipt")
	}
	if ext.Confidence != 0.92 {
		t.Errorf("Confidence: got %v", ext.Confidence)
	}
	if ext.Model != "test-vision:latest" {
		t.Errorf("Model: got %q", ext.Model)
	}
	if ext.Elapsed <= 0 {
		t.Errorf("Elapsed must be measured")
	}
	if !strings.Contains(ext.Text, "ЕЛЕКТРОЕНЕРГІЯ") {
		t.Errorf("Text: got %q", ext.Text)
	}
}

func TestExtract_Meter(t *testing.T) {
	t.Parallel()
	reply := `{"kind":"meter","amount":null,"currency":null,"date":null,"category":null,"reading":12345.678,"meter_type":"water_cold","confidence":0.8,"text":"12345 678"}`
	srv := generateServer(t, reply, nil)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	ext, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if !ext.IsMeter() || ext.IsReceipt() {
		t.Fatalf("kind: got %q", ext.Kind)
	}
	if v, ok := ext.ReadingValue(); !ok || v != 12345.678 {
		t.Errorf("ReadingValue: got %v,%v", v, ok)
	}
	if m, ok := ext.Meter(); !ok || m != domain.MeterColdWater {
		t.Errorf("Meter: got %q,%v", m, ok)
	}
	if _, ok := ext.AmountMinor(); ok {
		t.Errorf("AmountMinor must be absent for a meter")
	}
	if _, ok := ext.UtilityCategory(); ok {
		t.Errorf("UtilityCategory must be invalid for a meter")
	}
	if _, ok := ext.ParsedDate(); ok {
		t.Errorf("ParsedDate must be absent")
	}
}

func TestExtract_FencedJSON(t *testing.T) {
	t.Parallel()
	reply := "Sure! Here is the extracted data:\n```json\n{\n  \"kind\": \"receipt\",\n  \"amount\": 850,\n  \"currency\": \"UAH\",\n  \"date\": \"2024-01-31\",\n  \"category\": \"gas\",\n  \"reading\": null,\n  \"meter_type\": null,\n  \"confidence\": 0.7,\n  \"text\": \"Газ {до сплати} 850 грн\"\n}\n```\nLet me know if you need anything else."
	srv := generateServer(t, reply, nil)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	ext, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if !ext.IsReceipt() {
		t.Fatalf("kind: got %q", ext.Kind)
	}
	if minor, ok := ext.AmountMinor(); !ok || minor != 85000 {
		t.Errorf("AmountMinor: got %d,%v", minor, ok)
	}
	if cat, _ := ext.UtilityCategory(); cat != domain.CategoryGas {
		t.Errorf("category: got %q", ext.Category)
	}
	if ext.Text != "Газ {до сплати} 850 грн" {
		t.Errorf("Text with braces inside string mangled: %q", ext.Text)
	}
}

func TestExtract_StringNumbersAndLocalDate(t *testing.T) {
	t.Parallel()
	reply := `{"kind":"Receipt","amount":"1 234,56 грн","currency":"грн","date":"05.03.2024","category":"Water","reading":"","meter_type":null,"confidence":"85","text":"x"}`
	srv := generateServer(t, reply, nil)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	ext, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if !ext.IsReceipt() {
		t.Fatalf("kind: got %q", ext.Kind)
	}
	if minor, ok := ext.AmountMinor(); !ok || minor != 123456 {
		t.Errorf("AmountMinor from string: got %d,%v", minor, ok)
	}
	if cur, ok := ext.CurrencyCode(); !ok || cur != domain.CurrencyUAH {
		t.Errorf("currency from грн: got %q,%v", cur, ok)
	}
	if ext.Date != "2024-03-05" {
		t.Errorf("date normalised: got %q", ext.Date)
	}
	if cat, ok := ext.UtilityCategory(); !ok || cat != domain.CategoryWater {
		t.Errorf("category: got %q,%v", cat, ok)
	}
	if ext.Reading != nil {
		t.Errorf("empty string reading must be nil, got %v", *ext.Reading)
	}
	if ext.Confidence != 0.85 {
		t.Errorf("confidence percentage: got %v", ext.Confidence)
	}
}

func TestExtract_MeterFromStringReading(t *testing.T) {
	t.Parallel()
	// No kind at all: inferred from the populated fields.
	reply := `{"amount":null,"reading":"00123,4","meter_type":"Cold water","confidence":0.5}`
	srv := generateServer(t, reply, nil)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	ext, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if !ext.IsMeter() {
		t.Fatalf("kind should be inferred as meter, got %q", ext.Kind)
	}
	if v, ok := ext.ReadingValue(); !ok || v != 123.4 {
		t.Errorf("reading: got %v,%v", v, ok)
	}
	if m, ok := ext.Meter(); !ok || m != domain.MeterColdWater {
		t.Errorf("meter type synonym: got %q,%v", m, ok)
	}
}

func TestExtract_ModelNotFound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"404 with message", http.StatusNotFound, `{"error":"model 'qwen2.5vl' not found, try pulling it first"}`},
		{"404 plain", http.StatusNotFound, `404 page not found`},
		{"500 with not found", http.StatusInternalServerError, `{"error":"model \"qwen2.5vl\" Not Found"}`},
		{"200 with error field", http.StatusOK, `{"model":"qwen2.5vl","response":"","error":"model not found"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := New(srv.URL, "qwen2.5vl", 5*time.Second)

			_, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
			if !errors.Is(err, ErrModelNotFound) {
				t.Fatalf("got %v, want ErrModelNotFound", err)
			}
			var mnf *ModelNotFoundError
			if !errors.As(err, &mnf) {
				t.Fatalf("got %T, want *ModelNotFoundError", err)
			}
			if mnf.Model != "qwen2.5vl" {
				t.Errorf("Model: got %q", mnf.Model)
			}
			if !strings.Contains(err.Error(), "ollama pull qwen2.5vl") {
				t.Errorf("error should tell how to fix it: %v", err)
			}
		})
	}
}

func TestExtract_APIError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"llama runner process has terminated"}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	_, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("got %T (%v), want *APIError", err, err)
	}
	if apiErr.StatusCode != http.StatusInternalServerError {
		t.Errorf("StatusCode: got %d", apiErr.StatusCode)
	}
	if !strings.Contains(apiErr.Message, "llama runner process has terminated") {
		t.Errorf("Message: got %q", apiErr.Message)
	}
	if errors.Is(err, ErrModelNotFound) {
		t.Errorf("generic error must not be classified as model-not-found")
	}
}

func TestExtract_APIError_PlainBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "<html>bad gateway</html>")
	}))
	defer srv.Close()
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	_, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("got %T (%v), want *APIError", err, err)
	}
	if apiErr.StatusCode != http.StatusBadGateway || !strings.Contains(apiErr.Message, "bad gateway") {
		t.Errorf("got %+v", apiErr)
	}
}

func TestExtract_InvalidResponse(t *testing.T) {
	t.Parallel()
	srv := generateServer(t, "I am sorry, I cannot read this image.", nil)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	_, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("got %v, want ErrInvalidResponse", err)
	}
}

func TestExtract_EmptyImage(t *testing.T) {
	t.Parallel()
	srv := generateServer(t, "{}", nil)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)

	for _, req := range []ocr.Request{{}, {Images: [][]byte{testImage, nil}}} {
		if _, err := c.Read(context.Background(), req); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Read(%d images) = %v, want ErrValidation", len(req.Images), err)
		}
	}
}

// TestExtract_Album sends every photo of an album in one request, in order,
// with the album prompt.
func TestExtract_Album(t *testing.T) {
	t.Parallel()
	var cap capturedRequest
	srv := generateServer(t, `{"kind":"receipt","amount":1042.5,"currency":"UAH","date":null,"category":"utilities","reading":null,"meter_type":null,"confidence":0.8,"text":"","items":[]}`, &cap)
	c := New(srv.URL, "qwen2.5vl", 5*time.Second)
	second := []byte("\xff\xd8\xff\xe0second")
	if _, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage, second}}); err != nil {
		t.Fatalf("Read: %v", err)
	}
	want := []string{base64.StdEncoding.EncodeToString(testImage), base64.StdEncoding.EncodeToString(second)}
	if len(cap.req.Images) != 2 || cap.req.Images[0] != want[0] || cap.req.Images[1] != want[1] {
		t.Errorf("images = %v", cap.req.Images)
	}
	if !strings.Contains(cap.req.Prompt, "The 2 images were sent together") {
		t.Error("the prompt must say how the photos belong together")
	}
}

// holdingServer answers only after release is closed (or the request context
// ends), which lets the tests exercise client-side timeouts. The handler does
// not read the body, so the server cannot notice the client going away by
// itself: tests must close release before the server is closed.
func holdingServer(t *testing.T) (*httptest.Server, chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs before srv.Close (LIFO)
	return srv, release
}

func TestExtract_Timeout(t *testing.T) {
	t.Parallel()
	srv, _ := holdingServer(t)
	c := New(srv.URL, "qwen2.5vl", 50*time.Millisecond)

	start := time.Now()
	_, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want wrapped context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error text should mention the timeout: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("client did not honour the timeout")
	}
}

func TestExtract_ParentContextCancelled(t *testing.T) {
	t.Parallel()
	srv, _ := holdingServer(t)
	c := New(srv.URL, "qwen2.5vl", 10*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	_, err := c.Read(ctx, ocr.Request{Images: [][]byte{testImage}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want wrapped context.Canceled", err)
	}
}

func TestExtract_Unavailable(t *testing.T) {
	t.Parallel()
	// Grab a free port and close it again so that connections are refused.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	c := New("http://"+addr, "qwen2.5vl", 2*time.Second)
	_, err = c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v, want ErrUnavailable", err)
	}
	if err := c.Ping(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Ping: got %v, want ErrUnavailable", err)
	}
}

func TestPingAndModels(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"name":"qwen2.5vl:latest","model":"qwen2.5vl:latest"},{"name":"llama3.2-vision:11b"},{"model":"only-model-field:1b"}]}`)
	}))
	defer srv.Close()

	c := New(srv.URL, "qwen2.5vl", 5*time.Second)
	ctx := context.Background()

	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	names, err := c.Models(ctx)
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	want := []string{"qwen2.5vl:latest", "llama3.2-vision:11b", "only-model-field:1b"}
	if len(names) != len(want) {
		t.Fatalf("Models: got %v want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Errorf("Models[%d]: got %q want %q", i, names[i], want[i])
		}
	}

	if ok, err := c.HasModel(ctx); err != nil || !ok {
		t.Errorf("HasModel(qwen2.5vl) = %v, %v; want true (matches :latest)", ok, err)
	}
	if ok, err := New(srv.URL, "llama3.2-vision:11b", time.Second).HasModel(ctx); err != nil || !ok {
		t.Errorf("HasModel(exact tag) = %v, %v; want true", ok, err)
	}
	if ok, err := New(srv.URL, "llama3.2-vision", time.Second).HasModel(ctx); err != nil || ok {
		t.Errorf("HasModel(no tag vs :11b) = %v, %v; want false", ok, err)
	}
	if ok, err := New(srv.URL, "minicpm-v", time.Second).HasModel(ctx); err != nil || ok {
		t.Errorf("HasModel(missing) = %v, %v; want false", ok, err)
	}
}

func TestPing_ServerError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := New(srv.URL, "qwen2.5vl", 5*time.Second)
	err := c.Ping(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Ping: got %v, want *APIError 503", err)
	}
	if _, err := c.Models(context.Background()); !errors.As(err, &apiErr) {
		t.Fatalf("Models: got %v, want *APIError", err)
	}
}

func TestModelMatches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		want, have string
		match      bool
	}{
		{"qwen2.5vl", "qwen2.5vl:latest", true},
		{"qwen2.5vl:latest", "qwen2.5vl", true},
		{"qwen2.5vl:7b", "qwen2.5vl:7b", true},
		{"qwen2.5vl", "qwen2.5vl:7b", false},
		{"hf.co/org/model", "hf.co/org/model:latest", true},
		{"hf.co/org:x/model", "hf.co/org:x/model:latest", true},
		{"a", "b", false},
	}
	for _, tc := range tests {
		if got := modelMatches(tc.want, tc.have); got != tc.match {
			t.Errorf("modelMatches(%q, %q) = %v want %v", tc.want, tc.have, got, tc.match)
		}
	}
}

func TestExtract_BusyServerIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"server busy, please try again. maximum pending requests exceeded"}`)
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "m", time.Second)
	_, err := c.Read(context.Background(), ocr.Request{Images: [][]byte{testImage}})
	if !errors.Is(err, ErrUnavailable) || ocr.Reason(err) != "unavailable" {
		t.Errorf("503 = %v (reason %q)", err, ocr.Reason(err))
	}
}
