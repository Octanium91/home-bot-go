package service

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestValidationError(t *testing.T) {
	err := invalid(ReasonAmount)
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ValidationError must unwrap to domain.ErrValidation")
	}
	if got := ValidationReason(err); got != ReasonAmount {
		t.Fatalf("ValidationReason = %q, want %q", got, ReasonAmount)
	}
	wrapped := fmt.Errorf("outer: %w", err)
	if got := ValidationReason(wrapped); got != ReasonAmount {
		t.Fatalf("ValidationReason through wrapping = %q", got)
	}
	if got := ValidationReason(nil); got != "" {
		t.Fatalf("ValidationReason(nil) = %q", got)
	}
	if got := ValidationReason(fmt.Errorf("%w: bad", domain.ErrValidation)); got != "" {
		t.Fatalf("plain domain.ErrValidation must yield no reason, got %q", got)
	}
	if err.Error() != "validation error: amount" {
		t.Fatalf("Error() = %q", err.Error())
	}
}

func TestDaysBetweenAcrossDST(t *testing.T) {
	loc := kyiv(t)
	// Ukraine switches to summer time on 2026-03-29: that day has 23 hours.
	a := at(t, loc, "2026-03-28 00:00")
	b := at(t, loc, "2026-03-30 00:00")
	if got := daysBetween(a, b); got != 2 {
		t.Fatalf("daysBetween over DST = %d, want 2", got)
	}
	if got := daysBetween(b, a); got != -2 {
		t.Fatalf("reverse daysBetween = %d, want -2", got)
	}
	if got := daysBetween(a, a); got != 0 {
		t.Fatalf("same day = %d", got)
	}
}

func TestStartOfDay(t *testing.T) {
	loc := kyiv(t)
	// 22:30 UTC on Feb 28 is already 00:30 on Mar 1 in Kyiv.
	utc := time.Date(2026, time.February, 28, 22, 30, 0, 0, time.UTC)
	got := startOfDay(utc, loc)
	want := at(t, loc, "2026-03-01 00:00")
	if !got.Equal(want) {
		t.Fatalf("startOfDay = %v, want %v", got, want)
	}
	if startOfDay(utc, nil).Location() != time.UTC {
		t.Fatalf("nil loc must default to UTC")
	}
}
