package podcairn

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestStartupDiagnosticRedactsCause(t *testing.T) {
	cause := fmt.Errorf("synthetic-private-path https://secret.invalid/token: %w", errUnsafePath)
	wrapped := startupError("open bound archive and settings", cause)
	if !errors.Is(wrapped, errUnsafePath) {
		t.Fatal("lost typed cause")
	}
	message := StartupDiagnostic(wrapped)
	if !strings.Contains(message, "open bound archive and settings") || !strings.Contains(message, "unsafe or inaccessible") || strings.Contains(message, "secret.invalid") || strings.Contains(message, "synthetic-private-path") {
		t.Fatal("invalid startup diagnostic")
	}
	if strings.Contains(StartupDiagnostic(cause), "secret.invalid") {
		t.Fatal("unknown cause disclosed")
	}
}
