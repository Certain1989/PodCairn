package podcairn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"syscall"
)

var (
	errMediaLength   = fmt.Errorf("media response length mismatch: %w", errBodyRead)
	errMediaEncoding = fmt.Errorf("media encoding unqualified: %w", errMediaHeld)
	errMediaRange    = fmt.Errorf("media response has unexpected content range: %w", errMediaHeld)
	errMediaType     = fmt.Errorf("media type unqualified: %w", errMediaHeld)
)

type mediaHTTPFailure struct{ status int }

func (e *mediaHTTPFailure) Error() string { return "media HTTP status rejected" }
func (e *mediaHTTPFailure) Unwrap() error { return errOutboundFetch }

// Never pass an error carrying a request URL, local path or credentials to
// logs or a management view. Preserve only an allowlisted error identity.
func safeFetchFailure(err error) error {
	for _, known := range []error{errOutboundPolicy, errBudget, errBodyLimit, errBodyRead, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, known) {
			return known
		}
	}
	return errOutboundFetch
}

func failureReason(err error) string {
	var status *mediaHTTPFailure
	switch {
	case errors.Is(err, errCatalogueUncertain):
		return "catalogue-recovery-required"
	case errors.As(err, &status):
		return "http-status"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, errOutboundPolicy):
		return "outbound-policy"
	case errors.Is(err, errOutboundFetch):
		return "network-or-upstream"
	case errors.Is(err, errMediaLength):
		return "length-mismatch"
	case errors.Is(err, errBodyRead):
		return "incomplete-response"
	case errors.Is(err, errBodyLimit):
		return "size-limit"
	case errors.Is(err, errMediaEncoding):
		return "unsupported-content-encoding"
	case errors.Is(err, errMediaRange):
		return "unexpected-content-range"
	case errors.Is(err, errMediaType):
		return "unsupported-content-type"
	case errors.Is(err, errMediaHeld):
		return "unqualified-media"
	case errors.Is(err, errCover):
		return "unqualified-artwork"
	case errors.Is(err, errOccupied):
		return "name-occupied"
	case errors.Is(err, errUnsafePath):
		return "unsafe-path"
	case errors.Is(err, errBudget), errors.Is(err, syscall.ENOSPC):
		return "resource-budget"
	case errors.Is(err, errWriterBusy):
		return "writer-busy"
	case errors.Is(err, errAcquisitionHeld):
		return "publication-or-reconciliation-held"
	case errors.Is(err, errCatalogue):
		return "catalogue-unavailable"
	default:
		return "operation-incomplete"
	}
}

func logAcquisitionFailure(id, episode string, err error) {
	attrs := []any{"reason", failureReason(err), "podcast", publicID(id)}
	if validRootBinding(episode) {
		attrs = append(attrs, "episode", episode)
	}
	var status *mediaHTTPFailure
	if errors.As(err, &status) && status.status >= 100 && status.status <= 599 {
		attrs = append(attrs, "http_status", status.status)
	}
	slog.Warn("media acquisition incomplete", attrs...)
}
