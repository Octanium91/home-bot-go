package postgres

import (
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// TestReceipts: the layouts of PDF receipts a home has learned (one per
// signature, counted when used, forgotten on request) and the utilities of
// services (what a person said is not replaced by what a model says); a
// PDF file is kept with the photos.
func TestReceipts(t *testing.T) {
	db := newTestDB(t)
	ctx, receipts := db.ctx, db.repos.Receipts
	u := db.newUser(t, 1)
	other := db.newUser(t, 2)

	first := &domain.ReceiptTemplate{UserID: u.ID, Name: "Testbank", Signature: "sig-1", Spec: []byte(`{"name": "Testbank", "labels": ["a", "b"]}`),
		Model: "model-1", CreatedBy: u.ID}
	mustNoErr(t, "save", receipts.SaveTemplate(ctx, first))
	mustNoErr(t, "save another layout", receipts.SaveTemplate(ctx, &domain.ReceiptTemplate{UserID: u.ID, Name: "Second", Signature: "sig-2", Spec: []byte(`{}`)}))
	mustNoErr(t, "save for another home", receipts.SaveTemplate(ctx, &domain.ReceiptTemplate{UserID: other.ID, Name: "Theirs", Signature: "sig-1", Spec: []byte(`{}`)}))
	if first.ID == 0 || first.CreatedAt.IsZero() {
		t.Fatalf("saved = %+v", first)
	}
	at := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	mustNoErr(t, "used", receipts.TemplateUsed(ctx, u.ID, first.ID, at))
	mustNoErr(t, "used again", receipts.TemplateUsed(ctx, u.ID, first.ID, at.Add(time.Hour)))
	mustErrIs(t, "someone else's template", receipts.TemplateUsed(ctx, other.ID, first.ID, at), domain.ErrNotFound)

	rows, err := receipts.Templates(ctx, u.ID)
	mustNoErr(t, "list", err)
	if len(rows) != 2 || rows[0].ID != first.ID || rows[0].Name != "Testbank" || rows[0].Signature != "sig-1" || rows[0].Model != "model-1" ||
		rows[0].CreatedBy != u.ID || rows[0].Hits != 2 || !rows[0].LastUsedAt.Equal(at.Add(time.Hour)) || len(rows[0].Spec) == 0 ||
		rows[1].Hits != 0 || !rows[1].LastUsedAt.IsZero() {
		t.Fatalf("templates = %+v %+v", rows[0], rows[1])
	}

	// The same layout learned again replaces the template and its counts.
	again := &domain.ReceiptTemplate{UserID: u.ID, Name: "Testbank 2", Signature: "sig-1", Spec: []byte(`{"name": "x"}`), Model: "model-2"}
	mustNoErr(t, "save again", receipts.SaveTemplate(ctx, again))
	rows, err = receipts.Templates(ctx, u.ID)
	mustNoErr(t, "list again", err)
	if len(rows) != 2 || again.ID != first.ID || rows[0].Name != "Testbank 2" || rows[0].Hits != 0 || !rows[0].LastUsedAt.IsZero() {
		t.Fatalf("replaced = %+v (id %d)", rows[0], again.ID)
	}

	mustErrIs(t, "delete someone else's", receipts.DeleteTemplate(ctx, other.ID, first.ID), domain.ErrNotFound)
	mustNoErr(t, "delete", receipts.DeleteTemplate(ctx, u.ID, first.ID))
	mustErrIs(t, "delete twice", receipts.DeleteTemplate(ctx, u.ID, first.ID), domain.ErrNotFound)
	if rows, _ = receipts.Templates(ctx, u.ID); len(rows) != 1 || rows[0].Name != "Second" {
		t.Errorf("after the delete = %+v", rows)
	}
	if rows, _ = receipts.Templates(ctx, other.ID); len(rows) != 1 {
		t.Errorf("the other home lost its template: %+v", rows)
	}

	mustNoErr(t, "model says", receipts.SetService(ctx, u.ID, "service a", domain.CategoryGas, domain.ServiceFromModel))
	mustNoErr(t, "model says again", receipts.SetService(ctx, u.ID, "service a", domain.CategoryWater, domain.ServiceFromModel))
	mustNoErr(t, "a person says", receipts.SetService(ctx, u.ID, "service b", domain.CategoryHeating, domain.ServiceFromUser))
	mustNoErr(t, "a model after a person", receipts.SetService(ctx, u.ID, "service b", domain.CategoryGas, domain.ServiceFromModel))
	mustNoErr(t, "a person after a model", receipts.SetService(ctx, u.ID, "service a", domain.CategoryInternet, domain.ServiceFromUser))
	mustErrIs(t, "no category", receipts.SetService(ctx, u.ID, "service c", "pizza", domain.ServiceFromUser), domain.ErrValidation)
	mustErrIs(t, "no source", receipts.SetService(ctx, u.ID, "service c", domain.CategoryGas, "guess"), domain.ErrValidation)
	services, err := receipts.Services(ctx, u.ID)
	mustNoErr(t, "services", err)
	if len(services) != 2 || services["service a"] != domain.CategoryInternet || services["service b"] != domain.CategoryHeating {
		t.Errorf("services = %+v", services)
	}
	if services, _ = receipts.Services(ctx, other.ID); len(services) != 0 {
		t.Errorf("the other home's services = %+v", services)
	}

	// A PDF file waits in the queue of the photos.
	doc := &domain.Photo{UserID: u.ID, ChatID: 1, FileID: "pdf-1", Period: period(2026, time.October), Purpose: domain.PhotoDocument,
		Image: []byte("%PDF-1.4")}
	mustNoErr(t, "create a document", db.repos.Photos.Create(ctx, doc))
	got, err := db.repos.Photos.Get(ctx, u.ID, doc.ID)
	mustNoErr(t, "get the document", err)
	if got.Purpose != domain.PhotoDocument {
		t.Errorf("purpose = %q", got.Purpose)
	}
}
