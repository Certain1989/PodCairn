package podcairn

import (
	_ "embed"
	"strings"
)

//go:embed VERSION
var versionFile string

// Version returns the application release version, independent of the catalogue schema.
func Version() string { return strings.TrimSpace(versionFile) }
