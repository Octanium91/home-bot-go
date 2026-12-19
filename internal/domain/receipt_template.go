package domain

import (
	"context"
	"time"
)

// ReceiptTemplate is the layout of a PDF receipt a home has learned: a
// model described it once, and the bot reads every later receipt of the
// layout by itself (internal/pdfreceipt).
type ReceiptTemplate struct {
	ID     int64
	UserID int64
	// Name is the issuer, for people.
	Name string
	// Signature identifies the layout (pdfreceipt.Template.Signature); a
	// home has one template per signature.
	Signature string
	// Spec is the template itself (a pdfreceipt.Template as JSON: the
	// labels of the layout in order and where its values are).
	Spec []byte
	// Model is the model that described the layout; CreatedBy the member
	// whose file it was learned from.
	Model     string
	CreatedBy int64
	CreatedAt time.Time
	// Hits counts the files read with the template since; LastUsedAt is the
	// latest of them (zero: none yet).
	Hits       int
	LastUsedAt time.Time
}

// Who told the utility of a service (ReceiptRepository.SetService).
const (
	ServiceFromUser  = "user"
	ServiceFromModel = "model"
)

// ReceiptRepository keeps what a home has learned about its PDF receipts:
// their layouts and the utilities of the services they name.
type ReceiptRepository interface {
	// SaveTemplate stores t (replacing the home's template of the same
	// signature) and sets t.ID and t.CreatedAt.
	SaveTemplate(ctx context.Context, t *ReceiptTemplate) error
	// Templates lists the templates of a home, oldest first.
	Templates(ctx context.Context, userID int64) ([]*ReceiptTemplate, error)
	// TemplateUsed counts one more file read with the template.
	TemplateUsed(ctx context.Context, userID, id int64, at time.Time) error
	// DeleteTemplate forgets a template (ErrNotFound when the home has no
	// such template).
	DeleteTemplate(ctx context.Context, userID, id int64) error
	// Services returns the utilities the home was told, by service
	// (folded: pdfreceipt.ServiceKey).
	Services(ctx context.Context, userID int64) (map[string]UtilityCategory, error)
	// SetService remembers the utility of a service; source is
	// ServiceFromUser or ServiceFromModel (what a person said is not
	// replaced by what a model says).
	SetService(ctx context.Context, userID int64, service string, c UtilityCategory, source string) error
}
