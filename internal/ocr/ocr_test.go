package ocr

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// fakeReader answers with a canned extraction or error.
type fakeReader struct {
	name  string
	ext   *Extraction
	err   error
	calls int
	got   Request
}

func (r *fakeReader) Name() string                { return r.name }
func (r *fakeReader) Model() string               { return r.name + "-model" }
func (r *fakeReader) Check(context.Context) error { return nil }

func (r *fakeReader) Read(_ context.Context, req Request) (*Extraction, error) {
	r.calls++
	r.got = req
	return r.ext, r.err
}

func TestReadChain(t *testing.T) {
	meter := &Extraction{Kind: KindMeter, Reading: f(42), Model: "served-model"}
	t.Run("first reader wins", func(t *testing.T) {
		a := &fakeReader{name: ReaderOllama, ext: meter}
		b := &fakeReader{name: ReaderGemini, ext: meter}
		res := ReadChain(context.Background(), []Reader{a, b}, Request{Images: [][]byte{{1}}, Meter: true})
		if res.Extraction != meter || res.Reader != ReaderOllama || res.Model != "served-model" || b.calls != 0 || len(res.Failures) != 0 {
			t.Errorf("result = %+v", res)
		}
		if !a.got.Meter || len(a.got.Images) != 1 {
			t.Errorf("request = %+v", a.got)
		}
	})
	t.Run("fallback after an error and an empty answer", func(t *testing.T) {
		down := &fakeReader{name: ReaderOllama, err: fmt.Errorf("dial: %w", ErrUnavailable)}
		empty := &fakeReader{name: "second", ext: &Extraction{Kind: KindUnknown, Text: "blurry"}}
		ok := &fakeReader{name: ReaderGemini, ext: &Extraction{Kind: KindMeter, Reading: f(7), PromptTokens: 900, OutputTokens: 50}}
		var next []string
		res := ReadChainNotify(context.Background(), []Reader{down, empty, ok}, Request{}, func(r string) { next = append(next, r) })
		if res.Reader != ReaderGemini || res.Model != "gemini-model" || strings.Join(res.Tried, ",") != "ollama,second,gemini" {
			t.Fatalf("result = %+v", res)
		}
		if c := res.Calls; len(c) != 3 || !c[0].Failed || c[1].Failed || c[2].Reader != ReaderGemini || c[2].Model != "gemini-model" ||
			c[2].PromptTokens != 900 || c[2].OutputTokens != 50 {
			t.Errorf("calls = %+v", res.Calls)
		}
		if strings.Join(next, ",") != "second,gemini" {
			t.Errorf("told of the readers taking over: %v", next)
		}
		if len(res.Failures) != 2 || !errors.Is(res.Failures[0].Err, ErrUnavailable) || !errors.Is(res.Failures[1].Err, ErrNothingRead) {
			t.Errorf("failures = %+v", res.Failures)
		}
	})
	t.Run("nothing usable", func(t *testing.T) {
		receipt := &fakeReader{name: ReaderOllama, ext: &Extraction{Kind: KindReceipt, Amount: f(10), Text: "a receipt"}}
		res := ReadChain(context.Background(), []Reader{receipt}, Request{Meter: true})
		if res.Extraction != nil || res.Last == nil || res.Last.Text != "a receipt" || len(res.Failures) != 1 {
			t.Errorf("a receipt amount does not count on a meter photo: %+v", res)
		}
		if res := ReadChain(context.Background(), nil, Request{}); res.Extraction != nil || len(res.Tried) != 0 {
			t.Errorf("no readers = %+v", res)
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := &fakeReader{name: ReaderOllama, ext: meter}
		res := ReadChain(ctx, []Reader{r}, Request{})
		if r.calls != 0 || res.Extraction != nil || len(res.Failures) != 1 || !errors.Is(res.Failures[0].Err, context.Canceled) {
			t.Errorf("result = %+v", res)
		}
	})
}

func TestUsable(t *testing.T) {
	tests := []struct {
		name      string
		ext       *Extraction
		meterOnly bool
		want      bool
	}{
		{"meter", &Extraction{Kind: KindMeter, Reading: f(1)}, false, true},
		{"meter without reading", &Extraction{Kind: KindMeter}, false, false},
		{"reading of an unknown kind on a meter photo", &Extraction{Kind: KindUnknown, Reading: f(1)}, true, true},
		{"reading of an unknown kind", &Extraction{Kind: KindUnknown, Reading: f(1)}, false, false},
		{"receipt", &Extraction{Kind: KindReceipt, Amount: f(12.5)}, false, true},
		{"receipt on a meter photo", &Extraction{Kind: KindReceipt, Amount: f(12.5)}, true, false},
		{"zero amount", &Extraction{Kind: KindReceipt, Amount: f(0)}, false, false},
		{"nil", nil, false, false},
	}
	for _, tc := range tests {
		if got := tc.ext.Usable(tc.meterOnly); got != tc.want {
			t.Errorf("%s: Usable = %v", tc.name, got)
		}
	}
}

func TestPrompt(t *testing.T) {
	plain := Prompt(Request{})
	if plain != basePrompt {
		t.Error("a request without hints must use the base prompt")
	}
	p := Prompt(Request{Meter: true, Meters: []domain.MeterType{domain.MeterColdWater, domain.MeterHotWater}})
	for _, want := range []string{basePrompt, "shows a utility meter", `only these meters: "water_cold", "water_hot"`} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(p, "sent together") || strings.Contains(Prompt(Request{Images: [][]byte{{1}}}), "sent together") {
		t.Error("one photo is not an album")
	}
	album := Prompt(Request{Images: [][]byte{{1}, {2}, {3}}})
	for _, want := range []string{"The 3 images were sent together", "list every service once", `"kind": "meter" for the first image`} {
		if !strings.Contains(album, want) {
			t.Errorf("album prompt lacks %q", want)
		}
	}
}

// TestKnownReceipt: a photo its sender called the receipt of a utilities
// payment is told so to the reader (nothing about meters) and read as a
// receipt whatever the reader calls it; one with no amount is not read.
func TestKnownReceipt(t *testing.T) {
	p := Prompt(Request{Receipt: true, Meters: []domain.MeterType{domain.MeterGas}})
	if !strings.Contains(p, basePrompt) || !strings.Contains(p, `receipt of a payment for home utilities: answer "kind": "receipt"`) ||
		strings.Contains(p, "only these meters") {
		t.Errorf("prompt of a known receipt ends with %q", p[len(basePrompt):])
	}
	req := Request{Images: [][]byte{{1}}, Receipt: true}
	unsure := &fakeReader{name: ReaderOllama, ext: &Extraction{Kind: KindUnknown, Amount: f(250)}}
	res := ReadChain(context.Background(), []Reader{unsure}, req)
	if res.Extraction == nil || !res.Extraction.IsReceipt() || !unsure.got.Receipt {
		t.Errorf("a known receipt called unknown: %+v", res)
	}
	meter := &fakeReader{name: ReaderOllama, ext: &Extraction{Kind: KindMeter, Reading: f(42)}}
	paid := &fakeReader{name: ReaderGemini, ext: &Extraction{Kind: KindReceipt, Amount: f(100)}}
	res = ReadChain(context.Background(), []Reader{meter, paid}, req)
	if res.Reader != ReaderGemini || len(res.Failures) != 1 || !errors.Is(res.Failures[0].Err, ErrNothingRead) {
		t.Errorf("a meter reading is no answer about a known receipt: %+v", res)
	}
}

func TestRequestHasImages(t *testing.T) {
	for _, tc := range []struct {
		images [][]byte
		want   bool
	}{{nil, false}, {[][]byte{{}}, false}, {[][]byte{{1}, {}}, false}, {[][]byte{{1}}, true}, {[][]byte{{1}, {2}}, true}} {
		if got := (Request{Images: tc.images}).HasImages(); got != tc.want {
			t.Errorf("HasImages(%v) = %v", tc.images, got)
		}
	}
}

func TestReason(t *testing.T) {
	tests := map[error]string{
		ErrNothingRead:                        "nothing",
		fmt.Errorf("x: %w", ErrModelNotFound): "model",
		ErrAuth:                               "auth",
		ErrQuota:                              "quota",
		fmt.Errorf("x: %w", context.DeadlineExceeded): "timeout",
		ErrUnavailable:     "unavailable",
		ErrInvalidResponse: "invalid",
		errors.New("boom"): "failed",
	}
	for err, want := range tests {
		if got := Reason(err); got != want {
			t.Errorf("Reason(%v) = %q, want %q", err, got, want)
		}
	}
}
