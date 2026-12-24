package podcairn

import (
	"context"
	"encoding/binary"
	"strings"
	"sync"
)

// secretMatcher finds the private values of an in-memory redaction context in
// a text. It gives exactly the answer of searching for every value in turn,
// but reads the text once, however many values there are. It is built at the
// first search, because most contexts never see a long text.
type secretMatcher struct {
	once    sync.Once
	secrets []string
	short   []string            // values shorter than metadataPrefix
	values  map[string]struct{} // all others
	lengths map[uint64][]int    // their lengths by their first bytes
	filter  metadataBloom       // skips almost every other position
}

// Below this many values a plain search for each is as fast.
const secretMatcherMin = 32

func newSecretMatcher(secrets []string) *secretMatcher {
	if len(secrets) < secretMatcherMin {
		return nil
	}
	return &secretMatcher{secrets: secrets}
}

func prefixKey(s string) uint64 {
	return binary.LittleEndian.Uint64([]byte(s[:metadataPrefix]))
}

func prefixBit(key uint64, words int) (int, uint64) {
	h := key * 0x9e3779b97f4a7c15
	bit := h >> 32 & uint64(words*64-1)
	return int(bit / 64), 1 << (bit % 64)
}

func (m *secretMatcher) build() {
	words := 64
	for words*8 < len(m.secrets) {
		words *= 2
	}
	m.filter = make(metadataBloom, words)
	m.values = make(map[string]struct{}, len(m.secrets))
	m.lengths = make(map[uint64][]int)
	type seenLength struct {
		key uint64
		n   int
	}
	seen := make(map[seenLength]bool)
	for _, v := range m.secrets {
		if len(v) < metadataPrefix {
			m.short = append(m.short, v)
			continue
		}
		m.values[v] = struct{}{}
		key := prefixKey(v)
		word, bit := prefixBit(key, words)
		m.filter[word] |= bit
		if l := (seenLength{key, len(v)}); !seen[l] {
			seen[l] = true
			m.lengths[key] = append(m.lengths[key], len(v))
		}
	}
}

// contains reports a private value in s that does not lie wholly inside
// public. A cancelled search counts as a match.
func (m *secretMatcher) contains(ctx context.Context, s, public string) bool {
	return m.find(ctx, s, func(v string) bool { return public == "" || !strings.Contains(public, v) })
}

// find shows every private value in s to match until that returns true. A
// value can be shown more than once.
func (m *secretMatcher) find(ctx context.Context, s string, match func(v string) bool) bool {
	m.once.Do(m.build)
	for _, v := range m.short {
		if strings.Contains(s, v) && match(v) {
			return true
		}
	}
	for pos := 0; pos+metadataPrefix <= len(s); pos++ {
		if pos%4096 == 0 && ctx.Err() != nil {
			return true
		}
		key := prefixKey(s[pos:])
		if word, bit := prefixBit(key, len(m.filter)); m.filter[word]&bit == 0 {
			continue
		}
		for _, n := range m.lengths[key] {
			if n > len(s)-pos {
				continue
			}
			if _, found := m.values[s[pos:pos+n]]; found && match(s[pos:pos+n]) {
				return true
			}
		}
	}
	return ctx.Err() != nil
}
