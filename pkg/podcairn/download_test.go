package podcairn

import (
	"testing"
)

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"Episode 1: The Beginning!", "episode-1-the-beginning"},
		{"What's Up? #42", "whats-up-42"},
		{"  spaces  ", "spaces"},
		{"Über Café", "uber-cafe"},
		{"", "episode"},
		{"---", "episode"},
		{"UPPERCASE", "uppercase"},
		{"a/b\\c:d", "abcd"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := SanitizeFilename(tt.input)
			if got != tt.want {
				t.Errorf("SanitizeFilename(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}
