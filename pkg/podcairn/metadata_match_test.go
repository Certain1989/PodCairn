package podcairn

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// The matcher must agree with searching for every value in turn, also for
// overlapping values, short values and values inside the episode's own GUID.
func TestSecretMatcherAgreesWithPlainSearch(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	word := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = "abc"[rnd.IntN(3)]
		}
		return string(b)
	}
	found := 0
	for range 3000 {
		var secrets []string
		for range secretMatcherMin + rnd.IntN(40) {
			secrets = append(secrets, word(5+rnd.IntN(14)))
		}
		text, public := word(rnd.IntN(60)), ""
		if rnd.IntN(2) == 0 {
			text += secrets[rnd.IntN(len(secrets))] + word(rnd.IntN(4))
		}
		if rnd.IntN(3) == 0 {
			public = word(3) + secrets[rnd.IntN(len(secrets))]
		}
		want := false
		for _, v := range secrets {
			want = want || strings.Contains(text, v) && (public == "" || !strings.Contains(public, v))
		}
		if got := newSecretMatcher(secrets).contains(t.Context(), text, public); got != want {
			t.Fatalf("got %v, want %v: text %q, public %q, values %q", got, want, text, public, secrets)
		}
		if want {
			found++
		}
	}
	if found < 500 || found > 2900 {
		t.Fatalf("%d of 3000 cases hold a private value; the comparison is one-sided", found)
	}
}

func TestSecretMatcherCancelledSearchIsUnsafe(t *testing.T) {
	var secrets []string
	for i := range 100 {
		secrets = append(secrets, fmt.Sprintf("synthetic-value-%d", i))
	}
	ctx, cancel := context.WithCancel(t.Context())
	m := newSecretMatcher(secrets)
	if m.contains(ctx, "ordinary narration", "") {
		t.Fatal("ordinary text refused")
	}
	cancel()
	if !m.contains(ctx, "ordinary narration", "") || !m.contains(ctx, "", "") {
		t.Fatal("a cancelled search passed")
	}
}

func BenchmarkSecretMatcher(b *testing.B) {
	var secrets []string
	for i := range 30000 {
		secrets = append(secrets, fmt.Sprintf("synthetictoken%dvalue", i))
	}
	m := newSecretMatcher(secrets)
	text := strings.Repeat("in this episode the hosts talk about a synthetic topic. ", 200)
	for b.Loop() {
		if m.contains(b.Context(), text, "") {
			b.Fatal("refused")
		}
	}
}
