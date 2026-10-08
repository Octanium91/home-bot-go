package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// photos_fakes_test.go: the in-memory photo repository, fake photo readers
// and the helpers that send a photo and run the photo worker in line.

// --- photos repository -----------------------------------------------------------

// memPhotos behaves like the photos table: the image is stored and loaded
// on its own (rows come back without it), Claim honours RetryAt and the
// photos of an album that follow a deleted one go with it.
type memPhotos struct{ db *memDB }

func copyPhoto(p *domain.Photo) *domain.Photo {
	c := *p
	c.Image = append([]byte(nil), p.Image...)
	if p.Image == nil {
		c.Image = nil
	}
	c.Readers = append([]string(nil), p.Readers...)
	c.Tried = append([]string(nil), p.Tried...)
	c.Failures = append([]string(nil), p.Failures...)
	if p.Value != nil {
		v := *p.Value
		c.Value = &v
	}
	if p.Receipt != nil {
		rc := *p.Receipt
		rc.Items = append([]domain.ReceiptItem(nil), p.Receipt.Items...)
		c.Receipt = &rc
	}
	return &c
}

// photoRow is a stored photo as the repository returns it: without the image.
func photoRow(p *domain.Photo) *domain.Photo {
	c := copyPhoto(p)
	c.Image = nil
	return c
}

func (r *memPhotos) now() time.Time { return r.db.now() }

func (r *memPhotos) Create(_ context.Context, p *domain.Photo) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	r.db.nextPhoto++
	p.ID = r.db.nextPhoto
	if p.Status == "" {
		p.Status = domain.PhotoQueued
	}
	if p.Purpose == "" {
		p.Purpose = domain.PhotoAuto
	}
	p.CreatedAt, p.UpdatedAt = r.now(), r.now()
	r.db.photos[p.ID] = copyPhoto(p)
	return nil
}

func (r *memPhotos) Get(_ context.Context, userID, id int64) (*domain.Photo, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	p, ok := r.db.photos[id]
	if !ok || p.UserID != userID {
		return nil, domain.ErrNotFound
	}
	return photoRow(p), nil
}

func (r *memPhotos) Update(_ context.Context, p *domain.Photo) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	old, ok := r.db.photos[p.ID]
	if !ok {
		return domain.ErrNotFound
	}
	p.UpdatedAt = r.now()
	c := copyPhoto(p)
	c.Image = old.Image // stored on its own
	r.db.photos[p.ID] = c
	return nil
}

func (r *memPhotos) Image(_ context.Context, id int64) ([]byte, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	p, ok := r.db.photos[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return append([]byte(nil), p.Image...), nil
}

func (r *memPhotos) SetImage(_ context.Context, id int64, image []byte) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	p, ok := r.db.photos[id]
	if !ok {
		return domain.ErrNotFound
	}
	p.Image = append([]byte(nil), image...)
	if image == nil {
		p.Image = nil
	}
	return nil
}

func (r *memPhotos) SetCard(_ context.Context, id int64, replyID int, pending bool) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	p, ok := r.db.photos[id]
	if !ok {
		return domain.ErrNotFound
	}
	p.ReplyID, p.CardPending = replyID, pending
	return nil
}

func (r *memPhotos) Transition(_ context.Context, id int64, to domain.PhotoStatus, from ...domain.PhotoStatus) (bool, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	p, ok := r.db.photos[id]
	if !ok {
		return false, nil
	}
	for _, s := range from {
		if p.Status == s {
			p.Status, p.UpdatedAt = to, r.now()
			return true, nil
		}
	}
	return false, nil
}

func (r *memPhotos) Claim(context.Context) (*domain.Photo, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var oldest *domain.Photo
	for _, p := range r.db.photos {
		if p.Status == domain.PhotoQueued && !p.RetryAt.After(r.now()) && (oldest == nil || p.ID < oldest.ID) {
			oldest = p
		}
	}
	if oldest == nil {
		return nil, domain.ErrNotFound
	}
	oldest.Status, oldest.UpdatedAt = domain.PhotoReading, r.now()
	return photoRow(oldest), nil
}

func (r *memPhotos) Requeue(_ context.Context, before time.Time) (int64, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var n int64
	for _, p := range r.db.photos {
		if p.Status == domain.PhotoReading && p.UpdatedAt.Before(before) {
			p.Status = domain.PhotoQueued
			n++
		}
	}
	return n, nil
}

func (r *memPhotos) PendingCards(_ context.Context, limit int) ([]*domain.Photo, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.Photo
	for _, p := range r.db.photos {
		if p.CardPending {
			out = append(out, photoRow(p))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memPhotos) Album(_ context.Context, userID int64, groupID string) ([]*domain.Photo, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.Photo
	for _, p := range r.db.photos {
		if groupID != "" && p.UserID == userID && p.GroupID == groupID {
			out = append(out, photoRow(p))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *memPhotos) Hold(_ context.Context, userID int64, groupID string, until time.Time) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, p := range r.db.photos {
		if groupID != "" && p.UserID == userID && p.GroupID == groupID && p.Status == domain.PhotoQueued {
			p.RetryAt = until
		}
	}
	return nil
}

func (r *memPhotos) Delete(_ context.Context, userID, id int64) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if p, ok := r.db.photos[id]; !ok || p.UserID != userID {
		return domain.ErrNotFound
	}
	delete(r.db.photos, id)
	for qid, q := range r.db.photos {
		if q.LeadID == id {
			delete(r.db.photos, qid) // ON DELETE CASCADE
		}
	}
	return nil
}

func (r *memPhotos) Ahead(_ context.Context, userID int64, groupID string, beforeID int64) (int, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	n := 0
	for _, p := range r.db.photos {
		if (p.Status == domain.PhotoQueued || p.Status == domain.PhotoReading) && (beforeID == 0 || p.ID < beforeID) &&
			(groupID == "" || p.UserID != userID || p.GroupID != groupID) {
			n++
		}
	}
	return n, nil
}

func (r *memPhotos) Waiting(_ context.Context, from, to time.Time, maxNudges, limit int) ([]*domain.Photo, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.Photo
	for _, p := range r.db.photos {
		if (p.Status == domain.PhotoReview || p.Status == domain.PhotoManual) && !p.CardPending && p.ReplyID != 0 &&
			p.LeadID == 0 && p.UpdatedAt.After(from) && p.UpdatedAt.Before(to) && p.Nudges < maxNudges {
			out = append(out, photoRow(p))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memPhotos) Nudged(_ context.Context, id int64, at time.Time) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	p, ok := r.db.photos[id]
	if !ok {
		return domain.ErrNotFound
	}
	p.NudgedAt, p.Nudges = at, p.Nudges+1
	return nil
}

// storedPhoto returns the stored photo with id.
func (tb *testBot) storedPhoto(t *testing.T, id int64) *domain.Photo {
	t.Helper()
	tb.db.mu.Lock()
	defer tb.db.mu.Unlock()
	p, ok := tb.db.photos[id]
	if !ok {
		t.Fatalf("photo %d not stored", id)
	}
	return copyPhoto(p)
}

// lastPhoto returns the newest stored photo.
func (tb *testBot) lastPhoto(t *testing.T) *domain.Photo {
	t.Helper()
	tb.db.mu.Lock()
	id := tb.db.nextPhoto
	tb.db.mu.Unlock()
	if id == 0 {
		t.Fatal("no photo stored")
	}
	return tb.storedPhoto(t, id)
}

// --- readers ---------------------------------------------------------------------

// fakeReader answers with a canned extraction or error.
type fakeReader struct {
	name, model string
	mu          sync.Mutex
	ext         *ocr.Extraction
	err         error
	checkErr    error
	calls       int
	got         ocr.Request
}

func (f *fakeReader) Name() string  { return f.name }
func (f *fakeReader) Model() string { return f.model }

func (f *fakeReader) Read(_ context.Context, req ocr.Request) (*ocr.Extraction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.got = req
	if f.err != nil {
		return nil, f.err
	}
	cp := *f.ext
	return &cp, nil
}

func (f *fakeReader) Check(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checkErr
}

// set replaces the answer of the reader.
func (f *fakeReader) set(ext *ocr.Extraction, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ext, f.err = ext, err
}

// callCount returns how often the reader was asked.
func (f *fakeReader) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeReaders is the ReaderFactory of the tests: one fake per reader, plus
// the addresses, models and keys the bot asked for.
type fakeReaders struct {
	ollama, gemini *fakeReader
	mu             sync.Mutex
	asked          []string
}

func (f *fakeReaders) Ollama(url, model string) ocr.Reader {
	f.mu.Lock()
	f.asked = append(f.asked, "ollama "+url+" "+model)
	f.mu.Unlock()
	f.ollama.model = model
	return f.ollama
}

func (f *fakeReaders) Gemini(key, model string) ocr.Reader {
	f.mu.Lock()
	f.asked = append(f.asked, "gemini "+key+" "+model)
	f.mu.Unlock()
	f.gemini.model = model
	return f.gemini
}

// wasAsked reports whether the factory created the reader described by
// "<name> <url or key> <model>".
func (f *fakeReaders) wasAsked(what string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.asked {
		if a == what {
			return true
		}
	}
	return false
}

// lastAsked returns the newest factory request.
func (f *fakeReaders) lastAsked() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.asked) == 0 {
		return ""
	}
	return f.asked[len(f.asked)-1]
}

// setupReaders serves photoBytes for every download, points Ollama at a
// test address (the server default) and installs fake readers: Ollama
// answers ext / err, Gemini is set up only when gemini is true.
func setupReaders(t *testing.T, tb *testBot, ext *ocr.Extraction, err error, gemini bool) *fakeReaders {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/photo.jpg") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(photoBytes)
	}))
	t.Cleanup(srv.Close)
	tb.Bot.api = &fileAPI{fakeAPI: tb.api, link: srv.URL + "/photo.jpg"}
	tb.setOCR(t, func(o *domain.OCRSettings) { o.OllamaURL, o.OllamaModel = "http://ollama.test:11434", "vision-test" })
	f := &fakeReaders{
		ollama: &fakeReader{name: ocr.ReaderOllama, ext: ext, err: err},
		gemini: &fakeReader{name: ocr.ReaderGemini, ext: &ocr.Extraction{Kind: ocr.KindUnknown}},
	}
	tb.Bot.deps.Readers = f
	if gemini {
		tb.setOCR(t, func(o *domain.OCRSettings) {
			o.GeminiEnabled, o.GeminiKey = true, "AIzaSyTest0123456789abcdefghijklmnopq"
		})
	}
	return f
}

// setOCR changes the photo reader settings of the test user.
func (tb *testBot) setOCR(t *testing.T, fn func(*domain.OCRSettings)) {
	t.Helper()
	tb.setSettings(t, func(s *domain.HomeSettings) { fn(&s.OCR) })
}

// setSettings changes the home settings of the test user.
func (tb *testBot) setSettings(t *testing.T, fn func(*domain.HomeSettings)) {
	t.Helper()
	ctx := context.Background()
	s, err := tb.deps.Home.Settings(ctx, tb.user(t).ID)
	if err != nil {
		t.Fatal(err)
	}
	fn(s)
	if err := tb.deps.Home.SaveSettings(ctx, s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
}

// sendPhoto delivers a photo and returns the progress message that
// answers it (the future card).
func (tb *testBot) sendPhoto(t *testing.T, fileID, caption string) sentMessage {
	t.Helper()
	tb.photo(t, fileID, caption)
	m := tb.api.last()
	if m.edit || m.replyTo != tb.nextMsg {
		t.Fatalf("the photo was not answered with a reply: %+v", m)
	}
	return m
}

// readPhotos runs the photo worker until the queue is empty.
func (tb *testBot) readPhotos() {
	tb.drainPhotos(context.Background())
}

// cardOf returns the newest version of the card that replaced msg.
func (tb *testBot) cardOf(t *testing.T, msg sentMessage) sentMessage {
	t.Helper()
	msgs := tb.api.all()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].messageID == msg.messageID {
			return msgs[i]
		}
	}
	t.Fatalf("message %d not found", msg.messageID)
	return sentMessage{}
}

// photoAndRead sends a photo, runs the worker and returns its card.
func (tb *testBot) photoAndRead(t *testing.T, fileID, caption string) sentMessage {
	t.Helper()
	progress := tb.sendPhoto(t, fileID, caption)
	tb.readPhotos()
	return tb.cardOf(t, progress)
}

// photoData is the callback data of a photo card button.
func photoData(action string, id int64, arg ...string) string {
	d := cbPhoto + action + ":" + strconv.FormatInt(id, 10)
	for _, a := range arg {
		d += ":" + a
	}
	return d
}
