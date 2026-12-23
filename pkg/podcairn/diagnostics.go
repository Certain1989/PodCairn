package podcairn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	errMediaLength   = fmt.Errorf("media response length mismatch: %w", errBodyRead)
	errMediaEncoding = fmt.Errorf("media encoding unqualified: %w", errMediaHeld)
	errMediaRange    = fmt.Errorf("media response has unexpected content range: %w", errMediaHeld)
	errMediaType     = fmt.Errorf("media type unqualified: %w", errMediaHeld)
)

type mediaHTTPFailure struct {
	status  int
	retryAt time.Time
}

// Only a bounded parsed deadline survives; never retain an upstream header.
func upstreamHTTPFailure(resp *http.Response) *mediaHTTPFailure {
	return &mediaHTTPFailure{status: resp.StatusCode, retryAt: retryAfter(resp, time.Now())}
}

func retryAfter(resp *http.Response, now time.Time) time.Time {
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
		return time.Time{}
	}
	values := resp.Header.Values("Retry-After")
	if len(values) != 1 || len(values[0]) > 128 {
		return time.Time{}
	}
	value := strings.TrimSpace(values[0])
	if n, err := strconv.ParseUint(value, 10, 64); err == nil {
		return now.Add(time.Duration(min(n, uint64(3600))) * time.Second)
	}
	if when, err := http.ParseTime(value); err == nil && when.After(now) {
		return minTime(when, now.Add(time.Hour))
	}
	return time.Time{}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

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
	case errors.Is(err, errIdentityCapacity):
		return "identity-evidence-capacity"
	case errors.Is(err, errFolderChoice):
		return "folder-name-unavailable"
	case errors.Is(err, errUpstreamDeferred):
		return "upstream-retry-deferred"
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
	case errors.Is(err, errObjectCapacity):
		return "object-capacity-limit"
	case errors.Is(err, errFeedCapacity):
		return "feed-capacity-limit"
	case errors.Is(err, errXMLBounds):
		return "unreadable-document"
	case errors.Is(err, errBodyLimit):
		return "size-limit"
	case errors.Is(err, errMediaEncoding):
		return "unsupported-content-encoding"
	case errors.Is(err, errMediaRange):
		return "unexpected-content-range"
	case errors.Is(err, errMediaType):
		return "unsupported-content-type"
	case errors.Is(err, errMediaUnrecognized):
		return "unrecognized-audio-format"
	case errors.Is(err, errMediaMetadata):
		return "unqualified-media-metadata"
	case errors.Is(err, errMediaPicture):
		return "unqualified-embedded-artwork"
	case errors.Is(err, errMediaCodec):
		return "unqualified-media-codec"
	case errors.Is(err, errMediaPrivacy):
		return "unqualified-media-disclosure"
	case errors.Is(err, errMediaInspectionLimit):
		return "media-inspection-limit"
	case errors.Is(err, errMediaHeld):
		return "unqualified-media"
	case errors.Is(err, errCover):
		return "unqualified-artwork"
	case errors.Is(err, errOccupied):
		return "name-occupied"
	case errors.Is(err, errUnsafePath):
		return "unsafe-path"
	case errors.Is(err, errStorageEvidenceUnavailable):
		return "resource-budget-evidence-unavailable"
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

// structureDetail names the part of an MPEG file that was refused. The stored
// reason stays the general one.
func structureDetail(err error) string {
	switch {
	case errors.Is(err, errMediaTag):
		return "leading-tag"
	case errors.Is(err, errMediaFrames):
		return "audio-frames"
	}
	return ""
}

func logAcquisitionFailure(id, episode string, err error) {
	attrs := []any{"reason", failureReason(err), "podcast", publicID(id)}
	if validRootBinding(episode) {
		attrs = append(attrs, "episode", episode)
	}
	if detail := structureDetail(err); detail != "" {
		attrs = append(attrs, "detail", detail)
	}
	var status *mediaHTTPFailure
	if errors.As(err, &status) && status.status >= 100 && status.status <= 599 {
		attrs = append(attrs, "http_status", status.status)
	}
	slog.Warn("media acquisition incomplete", attrs...)
}
