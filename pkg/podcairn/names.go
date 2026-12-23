package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Length limits in bytes for the readable part of a name. Folder suffixes,
// dates, collision numbers and extensions still fit every supported limit.
const (
	maxFolderNameLen  = 80
	maxEpisodeNameLen = 100
)

// readableName turns a title into a portable, lower-case file or folder name.
// It keeps the letters, combining marks and digits of every script in their
// composed form (NFC). Apostrophes inside a word are dropped; every other
// character separates words and becomes a single hyphen. Control, invisible
// and bidirectional characters, path separators and dots are never kept.
func readableName(s string, maxLen int) string {
	var b strings.Builder
	var previous rune
	hyphen := func() {
		if previous != 0 && previous != '-' {
			b.WriteByte('-')
			previous = '-'
		}
	}
	for _, r := range norm.NFC.String(strings.ToValidUTF8(s, "-")) {
		switch {
		case invisibleRune(r), r == '\'', r == '’':
		case unicode.IsLetter(r), unicode.IsDigit(r):
			previous = unicode.ToLower(r)
			b.WriteRune(previous)
		case unicode.IsMark(r):
			// A mark belongs to the letter or digit before it.
			if previous != 0 && previous != '-' {
				b.WriteRune(r)
			}
		default:
			hyphen()
		}
	}
	return strings.TrimRight(cutName(norm.NFC.String(b.String()), maxLen), "-")
}

// invisibleRune covers format characters and the letters and marks that
// Unicode defines as having no visible form, and marks that enclose a
// character, as in keycap symbols.
func invisibleRune(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Me, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// cutName shortens s to at most n bytes without splitting a character or
// separating a letter from the marks that follow it.
func cutName(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for ; n > 0; n-- {
		if !utf8.RuneStart(s[n]) {
			continue
		}
		if r, _ := utf8.DecodeRuneInString(s[n:]); !unicode.IsMark(r) && norm.NFC.PropertiesString(s[n:]).BoundaryBefore() {
			break
		}
	}
	return s[:n]
}

// folderName is the readable name of a podcast folder, or "" when the text
// has no usable character. Windows reserves some device names.
func folderName(text string) string {
	name := readableName(text, maxFolderNameLen)
	if reservedDeviceName(name) {
		name += "-podcast"
	}
	return name
}

func reservedDeviceName(s string) bool {
	switch s {
	case "con", "prn", "aux", "nul":
		return true
	}
	return len(s) == 4 && (strings.HasPrefix(s, "com") || strings.HasPrefix(s, "lpt")) && s[3] >= '0' && s[3] <= '9'
}

// Normalization can turn a phrase into a known private path or query value.
// Never use such a value in a name, however it would be spelled: as written,
// with compatibility characters replaced, or reduced to plain ASCII letters.
func nameDisclosable(meta *PodcastMeta, title, name string) bool {
	compatible := norm.NFKC.String(title)
	for _, form := range []string{name, readableName(compatible, len(compatible)*2), asciiForm(title), asciiForm(compatible)} {
		if form != "" && publicText(meta, form, "") == "" {
			return false
		}
	}
	return true
}

func asciiForm(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == ' ' {
			return '-'
		}
		if r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			return unicode.ToLower(r)
		}
		return -1
	}, strings.TrimSpace(norm.NFD.String(s)))
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	return strings.Trim(s, "-")
}

func publicFolderName(meta *PodcastMeta) string {
	title := podcastLabel(meta)
	name := folderName(title)
	if !validPodcastFolder(name) || !nameDisclosable(meta, title, name) {
		return "podcast"
	}
	return name
}

func publicFileName(meta *PodcastMeta, ep *EpisodeEntry) string {
	title := episodeLabel(meta, ep)
	name := readableName(title, maxEpisodeNameLen)
	if name == "" || !nameDisclosable(meta, title, name) {
		return "episode"
	}
	return name
}

var errFolderChoice = errors.New("the chosen folder name is taken or not usable")

// folderOccupancy reports whether a folder name collides with a recorded
// claim or with anything in the media folder, regardless of letter case.
func folderOccupancy(ctx context.Context, r *archiveRoots) (func(string) (bool, error), error) {
	d, e := openArchiveDir(anchorDir(r.media))
	if e != nil {
		return nil, e
	}
	defer d.Close()
	present := map[string]bool{}
	for {
		entries, e := d.ReadDir(256)
		for _, entry := range entries {
			present[inventoryComparisonKey(inventoryName(entry.Name()))] = true
		}
		if e == io.EOF {
			break
		}
		if e == nil {
			e = ctx.Err()
		}
		if e != nil {
			return nil, e
		}
	}
	return func(name string) (bool, error) {
		key := foldName(name)
		if present[key] {
			return true, nil
		}
		var claimed bool
		e := r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM folder_claims WHERE claim_key=?)`, key).Scan(&claimed)
		})
		return claimed, e
	}, nil
}

// availableFolder returns base, or base with the first free number.
func availableFolder(ctx context.Context, r *archiveRoots, base string) (string, error) {
	taken, e := folderOccupancy(ctx, r)
	if e != nil {
		return "", e
	}
	for i := 1; i <= 10_000; i++ {
		name := base
		if i > 1 {
			suffix := fmt.Sprintf("-%d", i)
			name = strings.TrimRight(cutName(base, maxFolderNameLen-len(suffix)), "-") + suffix
		}
		occupied, e := taken(name)
		if e != nil {
			return "", e
		}
		if !occupied && validPodcastFolder(name) {
			return name, nil
		}
	}
	return "", errOccupied
}
