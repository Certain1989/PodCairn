package podcairn

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

// Independently qualify the metadata of a hash-verified archived file without
// recovering historical secrets, changing bytes, or trusting its filename.
// A negative result is a policy exclusion; uncertain reads remain errors.
func genericArchiveProof(ctx context.Context, f *intentFile, item rssFile) (bool, error) {
	var before, after unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &before) != nil {
		return false, errInspectionUncertain
	}
	var allowed bool
	var e error
	if item.tag == "passthrough" {
		// All original formats share the acquisition inspector. An empty
		// disclosure context proves only context-independent metadata.
		q, err := inspectCatalogueMedia(ctx, f.file, f.size, mediaGeneric, catalogueJob{reserved: item.name})
		e = err
		allowed = e == nil && rssMIME(q.format) == item.mime
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if unix.Fstat(int(f.file.Fd()), &after) != nil || !statStable(before, after) {
		return false, errInspectionUncertain
	}
	// Passthrough inspection does not distinguish every malformed structure
	// from a read failure. Keep unqualified files excluded; propagate explicit
	// operational errors so clients can retry.
	if e != nil && errors.Is(e, errMediaHeld) {
		return false, nil
	}
	return allowed, e
}
