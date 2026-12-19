package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/pdfreceipt"
)

// documents.go reads the PDF files people send: payment receipts of a bank,
// one payment per page. A file is stored and queued like a photo (photos.go,
// domain.PhotoDocument) and ends on the same card as a receipt read from a
// photo; the files sent together (a media group) become one bill.
//
// The bot reads the files itself, and a model is asked as little as can be:
//
//  1. the text is taken out of the file in Go (internal/pdfreceipt);
//  2. a layout the home has learned is read in Go (none is built in). A
//     layout is known by the exact set and order of its labels, and what
//     is read is checked page by page; a file that fails the check is not
//     read by that template at all;
//  3. any other file has to look like a payment receipt, which Go checks
//     (pdfreceipt.LooksLikeReceipt: a date, an amount, words about
//     paying): a brochure or a contract is told so at once, no model is
//     asked and nothing is recorded. A file sent with "Upload receipt"
//     (receipt_upload.go, domain.Photo.AsReceipt) is a receipt because its
//     sender said so: it is not checked, and the model of step 4 is told
//     what it is instead of being asked;
//  4. a layout nobody knows is described by a model once (the numbered
//     pieces of its first page go out, never the file). The model also
//     says whether the page is a receipt of a utility payment: when it is
//     not, nothing is learned. The description becomes a template of the
//     home when it reads that very file right, and every later file of
//     the layout stops at step 2;
//  5. the utility of a service is told by the home's own answers (a
//     category set on a card is remembered), then by the words of its
//     name; a model is asked about the names nobody knows, once each.
//
// Without a model set up (the photo readers of the home) steps 4 and 5 are
// left out: an unknown layout is not read, an unknown service is "other".

const (
	// readerPDF names the bot itself as the reader of a file.
	readerPDF = "pdf"
	// pdfTextTimeout bounds taking the text out of one file.
	pdfTextTimeout = 20 * time.Second
	// modelAskTimeout bounds one question to a model about a file.
	modelAskTimeout = 2 * time.Minute
	// maxReceiptItems caps the services listed on a card; a file with more
	// payments is one bill for their sum.
	maxReceiptItems = 40
)

// learnOptions are the options of the questions about a file: no
// creativity, a short answer.
var learnOptions = llm.Options{Temperature: 0, Thinking: "low", MaxTokens: 2048}

// document is one PDF file being read.
type document struct {
	p     *domain.Photo
	pages []pdfreceipt.Page
	// payments are what was read (nil: nothing), layout the name of the
	// layout they were read by.
	payments []pdfreceipt.Payment
	layout   string
	// failures tell why nothing was read ("pdf:no_text", "pdf:not_receipt",
	// "gemini:invalid").
	failures []string
}

// learnedTemplate is a template of the home, ready to use.
type learnedTemplate struct {
	row *domain.ReceiptTemplate
	tpl *pdfreceipt.Template
}

// receiptKnowledge is what a home has learned about its receipts, loaded
// for the files of one read.
type receiptKnowledge struct {
	templates []learnedTemplate
	services  map[string]domain.UtilityCategory
	// learnFailed: a model could not describe a layout during this read;
	// the other files of the read do not ask again.
	learnFailed bool
}

// knowledge loads what the home has learned (nothing without the store).
func (b *Bot) knowledge(ctx context.Context, homeID int64) *receiptKnowledge {
	k := &receiptKnowledge{services: map[string]domain.UtilityCategory{}}
	repo := b.deps.Repos.Receipts
	if repo == nil {
		return k
	}
	rows, err := repo.Templates(ctx, homeID)
	if err != nil {
		b.log.Warn("telegram: load the receipt templates", "user", homeID, "err", err)
	}
	for _, row := range rows {
		tpl, ok := templateOf(row)
		if !ok {
			b.log.Warn("telegram: a stored receipt template is not usable", "template", row.ID)
			continue
		}
		k.templates = append(k.templates, learnedTemplate{row: row, tpl: tpl})
	}
	if services, err := repo.Services(ctx, homeID); err != nil {
		b.log.Warn("telegram: load the receipt services", "user", homeID, "err", err)
	} else if services != nil {
		k.services = services
	}
	return k
}

// templateOf is the template a stored row holds; ok is false when it is not
// usable (damaged, or no longer the layout its signature names).
func templateOf(row *domain.ReceiptTemplate) (*pdfreceipt.Template, bool) {
	var tpl pdfreceipt.Template
	if err := json.Unmarshal(row.Spec, &tpl); err != nil || tpl.Check() != nil || tpl.Signature() != row.Signature {
		return nil, false
	}
	return &tpl, true
}

// readDocuments reads the claimed PDF files ps (one, or those sent
// together; files are their bytes) and shows the outcome: one bill for the
// files when every one of them was read, a card per file otherwise. It
// reports true when the bot is stopping (the files are queued again at the
// next start).
func (b *Bot) readDocuments(ctx context.Context, user *domain.User, settings *domain.HomeSettings, lang domain.Language, ps []*domain.Photo, files [][]byte) (retry bool) {
	start := time.Now()
	know := b.knowledge(ctx, user.ID)
	docs := make([]*document, len(ps))
	all := true
	for i, p := range ps {
		d := &document{p: p}
		docs[i] = d
		if d.pages, d.failures = pdfPages(files[i]); d.failures == nil {
			b.readLayout(ctx, user, settings, know, d)
			if ctx.Err() != nil {
				return true
			}
		}
		all = all && d.payments != nil
	}
	b.nameServices(ctx, user, settings, know, docs)
	if ctx.Err() != nil {
		return true
	}
	if all && len(docs) > 1 {
		var payments []pdfreceipt.Payment
		for _, d := range docs {
			payments = append(payments, d.payments...)
		}
		if rc := sentAs(b.paymentsReceipt(user, settings, payments), ps...); rc != nil {
			b.finishAlbum(ctx, user, settings, lang, ps, pdfResult(docs[0].layout), rc, nil, start)
			return false
		}
	}
	for _, d := range docs {
		var rc *domain.Receipt
		if d.payments != nil {
			if rc = sentAs(b.paymentsReceipt(user, settings, d.payments), d.p); rc == nil {
				d.failures = []string{readerPDF + ":unknown"}
			}
		}
		if rc == nil {
			b.failDocument(ctx, user, settings, lang, d.p, d.failures, start)
			continue
		}
		b.finishReceipt(ctx, user, settings, lang, d.p, pdfResult(d.layout), rc, nil, start)
	}
	return false
}

// pdfResult is the outcome of a file the bot read itself, by the layout
// named.
func pdfResult(layout string) ocr.Result {
	return ocr.Result{
		Extraction: &ocr.Extraction{Kind: ocr.KindReceipt, Confidence: 1},
		Reader:     readerPDF, Model: layout, Tried: []string{readerPDF},
	}
}

// pdfPages takes the text out of a file within pdfTextTimeout; failures
// tell why there is none.
func pdfPages(data []byte) (pages []pdfreceipt.Page, failures []string) {
	type result struct {
		pages []pdfreceipt.Page
		err   error
	}
	done := make(chan result, 1)
	go func() {
		pages, err := pdfreceipt.Text(data)
		done <- result{pages, err}
	}()
	var res result
	select {
	case res = <-done:
	case <-time.After(pdfTextTimeout):
		return nil, []string{readerPDF + ":timeout"}
	}
	switch {
	case res.err == nil:
		return res.pages, nil
	case errors.Is(res.err, pdfreceipt.ErrNoText):
		return nil, []string{readerPDF + ":no_text"}
	case errors.Is(res.err, pdfreceipt.ErrTooLong):
		return nil, []string{readerPDF + ":too_long"}
	}
	return nil, []string{readerPDF + ":invalid"}
}

// readLayout reads the pages of d by a layout the home has learned, or by
// one a model describes now. A file with no layout of the home that does
// not look like a payment receipt is not shown to a model at all, unless
// its sender said that it is one.
func (b *Bot) readLayout(ctx context.Context, user *domain.User, settings *domain.HomeSettings, know *receiptKnowledge, d *document) {
	for _, k := range know.templates {
		if !k.tpl.Match(d.pages) {
			continue
		}
		payments, err := k.tpl.Parse(d.pages)
		if err != nil {
			b.journalTemplate(ctx, user.ID, domain.EntryReceiptTemplateMissed, map[string]any{
				"photo_id": d.p.ID, "template_id": k.row.ID, "template": k.row.Name, "reason": err.Error(),
			})
			continue
		}
		d.payments, d.layout = payments, k.row.Name
		k.row.Hits++
		if k.row.ID != 0 {
			sctx, cancel := storeCtx(ctx)
			if err := b.deps.Repos.Receipts.TemplateUsed(sctx, user.ID, k.row.ID, b.now()); err != nil {
				b.log.Warn("telegram: count a receipt template", "template", k.row.ID, "err", err)
			}
			cancel()
		}
		b.journalTemplate(ctx, user.ID, domain.EntryReceiptTemplateUsed, map[string]any{
			"photo_id": d.p.ID, "template_id": k.row.ID, "template": k.row.Name, "pages": len(d.pages), "hits": k.row.Hits,
		})
		return
	}
	// A file sent as a receipt ("Upload receipt") is one: nothing to check.
	if !d.p.AsReceipt && !pdfreceipt.LooksLikeReceipt(d.pages) {
		d.failures = []string{readerPDF + ":not_receipt"}
		return
	}
	b.learnLayout(ctx, user, settings, know, d)
}

// documentModels are the models that may be asked about a file: those of
// the photo readers the home switched on and set up, in their order.
func (b *Bot) documentModels(s *domain.HomeSettings) []llm.Chatter {
	if b.deps.Chats == nil {
		return nil
	}
	var out []llm.Chatter
	for _, rc := range b.readerConfigs(s.OCR) {
		if !rc.on || !rc.ready {
			continue
		}
		switch rc.name {
		case ocr.ReaderOllama:
			out = append(out, b.deps.Chats.OllamaChat(rc.url, rc.model))
		case ocr.ReaderGemini:
			out = append(out, b.deps.Chats.GeminiChat(rc.key, rc.model))
		}
	}
	return out
}

// askModel asks a model one question about the file p and logs it with the
// questions to the assistant (the tokens it took are counted there). what
// names the question in the log; the text sent is not kept. It returns the
// answer and the model that gave it.
func (b *Bot) askModel(ctx context.Context, user *domain.User, p *domain.Photo, model llm.Chatter, what, system, text string) (answer, name string, err error) {
	if model.Name() == ocr.ReaderOllama {
		// The home server's model works for one at a time.
		b.gpu.Lock()
		defer b.gpu.Unlock()
	}
	cctx, cancel := context.WithTimeout(ctx, modelAskTimeout)
	defer cancel()
	start := b.now()
	reply, err := model.Chat(cctx, []llm.Message{{Role: llm.RoleSystem, Content: system}, {Role: llm.RoleUser, Content: text}}, nil, learnOptions)
	q := &domain.AssistantRequest{
		UserID: user.ID, ActorID: p.SentBy, Language: user.Lang(), AskedAt: start,
		Question: "[receipt] " + what, Provider: model.Name(), Model: model.Model(), Rounds: 1,
		Duration: b.now().Sub(start), Status: "ok",
	}
	if err != nil {
		q.Status, q.Error = "error", err.Error()
	} else {
		answer = reply.Message.Content
		q.Answer, q.PromptTokens, q.OutputTokens = answer, reply.Usage.PromptTokens, reply.Usage.OutputTokens
		if reply.Model != "" {
			q.Model = reply.Model
		}
	}
	usage := domain.AIUsage{HomeID: user.ID, ActorID: p.SentBy, Day: aiusage.Local(start, user.Location()), Feature: domain.AILearning,
		Provider: q.Provider, Model: q.Model, PromptTokens: int64(q.PromptTokens), OutputTokens: int64(q.OutputTokens)}
	if err != nil {
		usage.Failed = 1
	}
	aiusage.Record(ctx, b.deps.Repos.AIUsage, b.log, usage)
	if b.deps.Repos.AssistantLog != nil {
		lctx, lcancel := storeCtx(ctx)
		if err := b.deps.Repos.AssistantLog.Add(lctx, q); err != nil {
			b.log.Warn("telegram: log a question about a receipt", "err", err)
		}
		lcancel()
	}
	return answer, q.Model, err
}

// learnLayout has a model describe the layout of d, once: the description
// is kept as a template of the home when it reads d right, and thrown away
// otherwise (d then stays unread). A file the model calls no receipt of a
// utility payment teaches nothing and says so on its card.
func (b *Bot) learnLayout(ctx context.Context, user *domain.User, settings *domain.HomeSettings, know *receiptKnowledge, d *document) {
	d.failures = []string{readerPDF + ":unknown"}
	chatters := b.documentModels(settings)
	if b.deps.Repos.Receipts == nil || len(chatters) == 0 || know.learnFailed {
		return
	}
	// The model is told what the sender said about the file, and then not
	// asked whether it is a receipt.
	known, system := d.p.AsReceipt, pdfreceipt.LearnSystem
	if known {
		system = pdfreceipt.LearnSystemKnown
	}
	for _, model := range chatters {
		if kind := b.aiBlocked(ctx, user, settings, d.p.SentBy, domain.AILearning, model.Name()); kind != "" {
			// The limit of the home: this model is not asked, the file is
			// typed by hand unless a model of the home's server reads it.
			d.failures = append(d.failures, model.Name()+":"+limitReason+string(kind))
			continue
		}
		answer, name, err := b.askModel(ctx, user, d.p, model, "layout", system, pdfreceipt.LearnText(d.pages[0]))
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			b.log.Warn("telegram: a model could not describe a receipt", "photo", d.p.ID, "model", model.Name(), "err", err)
			reason := "failed"
			if errors.Is(err, context.DeadlineExceeded) {
				reason = "timeout"
			}
			d.failures = append(d.failures, model.Name()+":"+reason)
			continue
		}
		tpl, payments, err := learnedLayout(answer, d.pages, known)
		if errors.Is(err, pdfreceipt.ErrNotUtility) {
			b.log.Info("telegram: a file is no utility payment receipt", "photo", d.p.ID, "model", model.Name())
			b.journalTemplate(ctx, user.ID, domain.EntryReceiptTemplateDiscarded, map[string]any{
				"photo_id": d.p.ID, "model": name, "reason": "not a utility payment receipt",
			})
			d.failures = []string{readerPDF + ":not_utility"}
			return
		}
		if err != nil {
			b.log.Info("telegram: a receipt template was thrown away", "photo", d.p.ID, "model", model.Name(), "err", err)
			b.journalTemplate(ctx, user.ID, domain.EntryReceiptTemplateDiscarded, map[string]any{
				"photo_id": d.p.ID, "model": name, "reason": err.Error(),
			})
			d.failures = append(d.failures, model.Name()+":invalid")
			continue
		}
		spec, _ := json.Marshal(tpl)
		row := &domain.ReceiptTemplate{
			UserID: user.ID, Name: tpl.Name, Signature: tpl.Signature(), Spec: spec, Model: name, CreatedBy: d.p.SentBy, CreatedAt: b.now(),
		}
		sctx, cancel := storeCtx(ctx)
		err = b.deps.Repos.Receipts.SaveTemplate(sctx, row)
		cancel()
		if err != nil {
			// Read this file all the same; the next one asks again.
			b.log.Warn("telegram: store a receipt template", "user", user.ID, "err", err)
		} else {
			b.journalTemplate(ctx, user.ID, domain.EntryReceiptTemplateLearned, map[string]any{
				"photo_id": d.p.ID, "template_id": row.ID, "template": row.Name, "labels": len(tpl.Labels), "model": name,
			})
		}
		know.templates = append(know.templates, learnedTemplate{row: row, tpl: tpl})
		d.payments, d.layout, d.failures = payments, row.Name, nil
		return
	}
	know.learnFailed = true
}

// learnedLayout makes a template out of a model's answer and tries it on
// the very pages it was made for: it has to read every one of them, the
// first to the amount the model read itself. ErrNotUtility when the model
// says the page is no receipt of a utility payment; of a file sent as one
// (known) the model is not asked that, and such an answer is as invalid as
// any other that makes no sense.
func learnedLayout(answer string, pages []pdfreceipt.Page, known bool) (*pdfreceipt.Template, []pdfreceipt.Payment, error) {
	draft, err := pdfreceipt.ParseDraft(answer)
	if err != nil {
		return nil, nil, err
	}
	template := draft.Template
	if known {
		template = draft.KnownTemplate
	}
	tpl, err := template(pages[0])
	if err != nil {
		return nil, nil, err
	}
	if tpl.Name == "" {
		tpl.Name = "PDF"
	}
	payments, err := tpl.Parse(pages)
	if err != nil {
		return nil, nil, err
	}
	if paid, ok := draft.PaidMinor(); !ok || paid != payments[0].Amount {
		return nil, nil, errors.New("the template reads another amount than the model")
	}
	return tpl, payments, nil
}

// nameServices tells the utilities of the services of docs: what the home
// said before goes first, then the words of the name; the names nobody
// knows are asked of a model, once each (the answer is remembered), and
// are "other" without one.
func (b *Bot) nameServices(ctx context.Context, user *domain.User, settings *domain.HomeSettings, know *receiptKnowledge, docs []*document) {
	var (
		unknown []string
		first   *domain.Photo
	)
	for _, d := range docs {
		for i := range d.payments {
			pay := &d.payments[i]
			key := pdfreceipt.ServiceKey(pay.Service)
			if c, ok := know.services[key]; ok {
				pay.Category, pay.Known = c, true
			} else if !pay.Known && key != "" && !slices.Contains(unknown, pay.Service) {
				unknown = append(unknown, pay.Service)
				if first == nil {
					first = d.p
				}
			}
		}
	}
	if len(unknown) == 0 || b.deps.Repos.Receipts == nil {
		return
	}
	for _, model := range b.documentModels(settings) {
		if b.aiBlocked(ctx, user, settings, first.SentBy, domain.AILearning, model.Name()) != "" {
			continue
		}
		answer, _, err := b.askModel(ctx, user, first, model, "services", pdfreceipt.CategoriesSystem, pdfreceipt.CategoriesText(unknown))
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			b.log.Warn("telegram: a model could not name the services of a receipt", "model", model.Name(), "err", err)
			continue
		}
		named := pdfreceipt.ParseCategories(answer, len(unknown))
		if len(named) == 0 {
			continue
		}
		for i, c := range named {
			key := pdfreceipt.ServiceKey(unknown[i])
			know.services[key] = c
			sctx, cancel := storeCtx(ctx)
			if err := b.deps.Repos.Receipts.SetService(sctx, user.ID, key, c, domain.ServiceFromModel); err != nil {
				b.log.Warn("telegram: remember a receipt service", "user", user.ID, "err", err)
			}
			cancel()
		}
		for _, d := range docs {
			for i := range d.payments {
				if c, ok := know.services[pdfreceipt.ServiceKey(d.payments[i].Service)]; ok {
					d.payments[i].Category, d.payments[i].Known = c, true
				}
			}
		}
		return
	}
}

// paymentsReceipt turns the payments of receipts (the pages of one file, or
// of the files sent together) into what the card shows: one bill for their
// sum, commissions included, paid on their day for the month before, each
// payment a service of it. nil when they do not add up to one bill (two
// currencies, nothing to pay).
func (b *Bot) paymentsReceipt(user *domain.User, s *domain.HomeSettings, payments []pdfreceipt.Payment) *domain.Receipt {
	if len(payments) == 0 {
		return nil
	}
	r := &domain.Receipt{Currency: homeCurrencyOf(s)}
	if cur := domain.Currency(payments[0].Currency); cur.Valid() {
		r.Currency = cur
	}
	var paid time.Time
	for _, pay := range payments {
		if pay.Currency != payments[0].Currency || pay.Amount <= 0 {
			return nil
		}
		r.Amount += pay.Amount
		r.Fee += pay.Fee
		if pay.Date.After(paid) {
			paid = pay.Date
		}
	}
	r.Date, r.Period, r.PrintedDate = b.receiptWhen(user, paid, !paid.IsZero(), nil)
	if len(payments) == 1 {
		r.Category, r.Service = payments[0].Category, truncateRunes(payments[0].Service, maxItemNote)
		return r
	}
	if len(payments) > maxReceiptItems {
		r.Category = domain.CategoryUtilities
		return r
	}
	for _, pay := range payments {
		r.Items = append(r.Items, domain.ReceiptItem{
			Name: truncateRunes(pay.Service, maxItemNote), Category: pay.Category, Amount: pay.Amount, Fee: pay.Fee,
		})
	}
	r.Category = commonCategory(r.Items)
	return r
}

// failDocument closes a file no bill was read from: there is nothing to
// check and no value to type, so it is done with and only says why. A file
// that carried a receipt before (it was read again) keeps it.
func (b *Bot) failDocument(ctx context.Context, user *domain.User, settings *domain.HomeSettings, lang domain.Language, p *domain.Photo, failures []string, start time.Time) {
	if p.Receipt != nil {
		b.finishReceipt(ctx, user, settings, lang, p, ocr.Result{}, nil, failures, start)
		return
	}
	p.Status, p.Kind, p.Failures, p.Readers, p.CardPending = domain.PhotoDone, ocr.KindUnknown, failures, nil, true
	if !slices.Contains(p.Tried, readerPDF) {
		p.Tried = append(p.Tried, readerPDF)
	}
	if !b.storePhoto(ctx, p) {
		return
	}
	sctx, cancel := storeCtx(ctx)
	if err := b.deps.Photos.SetImage(sctx, p.ID, nil); err != nil && !errors.Is(err, domain.ErrNotFound) {
		b.log.Warn("telegram: drop the copy of a file", "photo", p.ID, "err", err)
	}
	cancel()
	b.deps.Photos.RecordRead(ctx, p, time.Since(start))
	b.log.Info("telegram: no bill read from a file", "photo", p.ID, "failures", strings.Join(failures, ","))
	b.showReadCard(ctx, user, settings, lang, p)
}

// documentFailed says why no bill was read from the file p: what is wrong
// with the file for everybody, what went wrong with a model for the owner
// of the home only (a reader is theirs to set up).
func (b *Bot) documentFailed(lang domain.Language, user *domain.User, p *domain.Photo) string {
	lines := []string{b.t(lang, "finance.pdf_failed")}
	var readers []string
	for _, f := range p.Failures {
		name, reason, _ := strings.Cut(f, ":")
		switch name {
		case readerPDF, "telegram":
			lines = append(lines, b.t(lang, "finance.pdf_fail."+reason))
		default:
			readers = append(readers, f)
		}
	}
	if len(readers) > 0 && (p.SentBy == 0 || p.SentBy == user.ID) {
		if notes := b.failureLines(lang, readers); notes != "" {
			lines = append(lines, b.t(lang, "finance.photo_failed"), notes)
		}
	}
	if limit := b.limitNote(lang, readers); limit != "" {
		lines = append(lines, limit)
	}
	return strings.Join(append(lines, b.t(lang, "finance.pdf_manual_hint")), "\n")
}

// journalTemplate records what happened to a template of receipts.
func (b *Bot) journalTemplate(ctx context.Context, homeID int64, kind string, details map[string]any) {
	journal.Record(context.WithoutCancel(ctx), b.deps.Repos.Journal, domain.JournalEntry{
		UserID: homeID, Category: domain.JournalFinance, Type: kind, Details: details,
	})
}

// --- the utility of a service, set on the card -----------------------------------

// itemCategories are the utilities a service can be of.
var itemCategories = []domain.UtilityCategory{
	domain.CategoryElectricity, domain.CategoryGas, domain.CategoryWater, domain.CategoryHeating, domain.CategoryInternet, domain.CategoryOther,
}

// receiptServices are the services of the receipt of a file whose utility
// can be set: its items, or the one service it is for.
func receiptServices(p *domain.Photo) []domain.ReceiptItem {
	r := p.Receipt
	switch {
	case r == nil || p.Purpose != domain.PhotoDocument:
		return nil
	case len(r.Items) > 0:
		return r.Items
	case r.Service != "":
		return []domain.ReceiptItem{{Name: r.Service, Category: r.Category, Amount: r.Amount, Fee: r.Fee}}
	}
	return nil
}

// categoryPicker shows the services of the receipt of p to pick one (arg
// ""), or the utilities for the service picked (arg its number); ok is
// false for a choice that makes no sense.
func (b *Bot) categoryPicker(lang domain.Language, p *domain.Photo, arg string) (text string, kb *models.InlineKeyboardMarkup, ok bool) {
	services := receiptServices(p)
	id := strconv.FormatInt(p.ID, 10)
	back := b.backRow(lang, cbPhoto+"back:"+id)
	if arg == "" && len(services) > 1 {
		var rows [][]models.InlineKeyboardButton
		for i, it := range services {
			label := b.categoryName(lang, string(it.Category)) + " · " + it.Name
			rows = append(rows, row(btn(truncateRunes(label, 48), cbPhoto+"cat:"+id+":"+strconv.Itoa(i))))
		}
		return b.t(lang, "finance.receipt_service_pick"), keyboard(append(rows, back)...), true
	}
	i := 0
	if arg != "" {
		n, err := strconv.Atoi(arg)
		if err != nil {
			return "", nil, false
		}
		i = n
	}
	if i < 0 || i >= len(services) {
		return "", nil, false
	}
	var rows [][]models.InlineKeyboardButton
	var line []models.InlineKeyboardButton
	for _, c := range itemCategories {
		line = append(line, btn(b.categoryName(lang, string(c)), cbPhoto+"cs:"+id+":"+strconv.Itoa(i)+"."+string(c)))
		if len(line) == 2 {
			rows, line = append(rows, line), nil
		}
	}
	return b.t(lang, "finance.receipt_category_pick", map[string]any{"Service": services[i].Name}), keyboard(append(rows, back)...), true
}

// setServiceCategory sets the utility of a service of the receipt of p
// (arg "<number>.<utility>") and remembers it for the next receipts of the
// home. It reports false for a choice that makes no sense.
func (b *Bot) setServiceCategory(ctx context.Context, p *domain.Photo, arg string) bool {
	num, name, _ := strings.Cut(arg, ".")
	i, err := strconv.Atoi(num)
	cat := domain.UtilityCategory(name)
	services := receiptServices(p)
	if err != nil || i < 0 || i >= len(services) || !slices.Contains(itemCategories, cat) {
		return false
	}
	r := p.Receipt
	if len(r.Items) > 0 {
		r.Items[i].Category = cat
		r.Category = commonCategory(r.Items)
	} else {
		r.Category = cat
	}
	if !b.storePhoto(ctx, p) {
		return false
	}
	if repo := b.deps.Repos.Receipts; repo != nil {
		if key := pdfreceipt.ServiceKey(services[i].Name); key != "" {
			if err := repo.SetService(ctx, p.UserID, key, cat, domain.ServiceFromUser); err != nil {
				b.log.Warn("telegram: remember a receipt service", "user", p.UserID, "err", err)
			}
		}
	}
	return true
}
