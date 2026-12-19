package main

import (
	"os"
	"testing"
)

func TestInventoryScratchDirectory(t *testing.T) {
	for _, tc := range []struct{ name, env, output, want string }{
		{"explicit operator choice", "/mnt/tmp", "/mnt/report/inventory.jsonl", "/mnt/tmp"},
		{"report directory by default", "", "/mnt/report/inventory.jsonl", "/mnt/report"},
		{"relative output is left to the command's refusal", "", "inventory.jsonl", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SQLITE_TMPDIR", tc.env)
			if err := setInventoryScratch(tc.output); err != nil {
				t.Fatal(err)
			}
			if got := os.Getenv("SQLITE_TMPDIR"); got != tc.want {
				t.Fatalf("SQLITE_TMPDIR = %q, want %q", got, tc.want)
			}
		})
	}
}
