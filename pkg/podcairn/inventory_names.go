package podcairn

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// A foreign basename is not a path that PodCairn may operate on. Its opaque
// identity hashes the original bytes, not a Unicode replacement or cleaned
// path. Slash makes the evidence domain disjoint from all legal basenames.
// Evidence keys must never be passed to filesystem operations.
func opaqueInventoryName(name string) string {
	return fmt.Sprintf("/foreign/%x", sha256.Sum256([]byte(name)))
}

func inventoryName(name string) string {
	if !safeComponent(name) {
		return opaqueInventoryName(name)
	}
	return name
}

// A valid Unicode portion may still collide with a reserved portable name,
// e.g. a foreign extension on a known stem. Invalid UTF-8 has no Unicode
// folding identity; do not normalize it into the replacement character.
func inventoryComparisonKey(name string) string {
	if !utf8.ValidString(name) {
		return opaqueInventoryName(name)
	}
	return foldName(name)
}

func inventoryStemKey(name string) string {
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	if strings.ContainsRune(stem, '\\') {
		return opaqueInventoryName(stem)
	}
	return inventoryComparisonKey(stem)
}

// passingInventory reports whether a folder was only not listed to its end. That
// ends neither the start nor work on other podcasts.
func passingInventory(e error) bool {
	return errors.Is(e, errInspectionUncertain) || errors.Is(e, errBudget)
}

// A trusted directory may exceed the finite enumeration budget. Unlike an
// unavailable root or failed database transaction this is local evidence
// incompleteness, not an archive-wide loss of trust.
var errDirectoryInventoryBudget = errors.Join(errBudget, errors.New("directory inventory exceeds entry limit"))
