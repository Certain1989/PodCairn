package podcairn

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func (v problemOverview) rows() []problemArchive { return slices.Concat(v.Owner, v.Waiting) }

// Rows that need the owner come first; every row appears on exactly one page.
func TestProblemPagerOrdersAndPagesBothGroups(t *testing.T) {
	for _, tc := range []struct{ owner, waiting int }{
		{0, 0}, {1, 0}, {0, 1}, {3, 4}, {problemPageSize, 0}, {problemPageSize, 1}, {problemPageSize - 1, 2},
		{problemPageSize + 1, problemPageSize + 1}, {0, problemPageSize + 1}, {2*problemPageSize + 1, 3},
	} {
		t.Run(fmt.Sprintf("%d-%d", tc.owner, tc.waiting), func(t *testing.T) {
			var all []problemArchive
			for i := range tc.owner + tc.waiting {
				all = append(all, problemArchive{id: fmt.Sprintf("%032x", i+1), NeedsOwner: i < tc.owner})
			}
			// Mix the groups in identifier order, as the catalogue returns them.
			for i := range all {
				all[i].id = fmt.Sprintf("%032x", (i*13)%len(all)+1)
			}
			slices.SortFunc(all, func(a, b problemArchive) int {
				if a.id < b.id {
					return -1
				}
				return 1
			})
			seen := map[string]bool{}
			after, sawWaiting := "", false
			for pages := 0; ; pages++ {
				if pages > 6 {
					t.Fatal("paging does not end")
				}
				waiting, id, ok := parseProblemAfter(after)
				if !ok {
					t.Fatalf("own cursor refused: %q", after)
				}
				p := problemPager{waiting: waiting, after: id}
				for _, row := range all {
					p.add(row)
				}
				owner, waiters, next := p.page()
				if len(owner)+len(waiters) > problemPageSize || sawWaiting && len(owner) > 0 {
					t.Fatal("page too long or groups out of order")
				}
				sawWaiting = sawWaiting || len(waiters) > 0
				for _, row := range slices.Concat(owner, waiters) {
					if seen[row.id] {
						t.Fatal("row repeated", row.id)
					}
					seen[row.id] = true
				}
				if next == "" {
					break
				}
				after = next
			}
			if len(seen) != len(all) {
				t.Fatalf("saw %d of %d rows", len(seen), len(all))
			}
		})
	}
	for _, bad := range []string{"w-", "x", "w-w-" + problemWaitingStart, "W-" + problemWaitingStart} {
		if _, _, ok := parseProblemAfter(bad); ok {
			t.Errorf("cursor %q accepted", bad)
		}
	}
}

func TestProblemSentencesCoverEveryCategory(t *testing.T) {
	set := map[string]func(*problemArchive){
		"missing":             func(p *problemArchive) { p.Integrity.Missing = 2 },
		"damaged":             func(p *problemArchive) { p.Integrity.Damaged = 2 },
		"cover":               func(p *problemArchive) { p.Integrity.CoverStatus = "missing" },
		"unreadable":          func(p *problemArchive) { p.Integrity.Unreadable = 2 },
		"ambiguous":           func(p *problemArchive) { p.Integrity.Ambiguous = 1 },
		"held":                func(p *problemArchive) { p.Integrity.Held = 1 },
		"changed":             func(p *problemArchive) { p.Integrity.Choices, p.Integrity.ChangedAudio = 2, 2 },
		"credentials":         func(p *problemArchive) { p.Integrity.Choices = 1 },
		"stale":               func(p *problemArchive) { p.Integrity.Stale = 1 },
		"unchecked":           func(p *problemArchive) { p.Integrity.Unchecked = 1 },
		"protected":           func(p *problemArchive) { p.Integrity.Protected = 1 },
		"incomplete":          func(p *problemArchive) { p.Integrity.CompanionIncomplete = 1 },
		"companion-damaged":   func(p *problemArchive) { p.Integrity.CompanionDamaged = 1 },
		"companion-stale":     func(p *problemArchive) { p.Integrity.CompanionStale = 1 },
		"companion-unchecked": func(p *problemArchive) { p.Integrity.CompanionUnchecked = 1 },
		"unavailable":         func(p *problemArchive) { p.CoverGone = 1 },
		"conflict":            func(p *problemArchive) { p.Integrity.Conflicts = 1 },
		"unknown":             func(p *problemArchive) { p.Integrity.UnknownPaths = 1 },
		"recovery":            func(p *problemArchive) { p.Integrity.RepairPending = 1 },
		"acknowledged":        func(p *problemArchive) { p.Integrity.Known.Total = 1 },
		"refresh":             func(p *problemArchive) { p.Failed = true },
		"upstream":            func(p *problemArchive) { p.OtherRetry = true },
		"actionable": func(p *problemArchive) {
			p.NotificationIncidents = []notificationIncidentView{{Rule: "media", Label: "Downloads keep failing", First: time.Unix(1, 0)}}
		},
	}
	// Work that PodCairn repeats by itself does not ask for the owner.
	waiting := []string{"stale", "unchecked", "protected", "incomplete", "companion-stale", "companion-unchecked", "recovery", "refresh", "upstream", "acknowledged", "unavailable"}
	for _, k := range problemCategories {
		if k.Key == "degraded" {
			continue // only repeats the other categories
		}
		t.Run(k.Key, func(t *testing.T) {
			var p problemArchive
			p.Meta.Slug = "p-example"
			set[k.Key](&p)
			if p.count(k.Key) == 0 {
				t.Fatal("category does not count its own evidence")
			}
			p.describe()
			if k.Key == "unavailable" { // stands apart from the problems
				p.Sentences, p.NotOffered = p.NotOffered, p.Sentences
			}
			if len(p.NotOffered) != 0 || len(p.Sentences) != 1 || p.Sentences[0].Text == "" || p.Sentences[0].Detail == "" && !p.Sentences[0].Known {
				t.Fatalf("sentences: %+v", p.Sentences)
			}
			if want := !slices.Contains(waiting, k.Key); p.NeedsOwner != want {
				t.Fatalf("needs owner = %v, want %v", p.NeedsOwner, want)
			}
		})
	}
	// An address that stays unreachable moves from the waiting group up.
	p := problemArchive{Failed: true, NotificationIncidents: []notificationIncidentView{{Rule: "feed", First: time.Unix(1, 0)}}}
	if p.describe(); !p.NeedsOwner || len(p.Sentences) != 1 {
		t.Fatalf("lasting feed failure: %+v", p.Sentences)
	}
}

// Each sentence stands in its own section, also of a podcast that needs the
// owner for something else.
func TestProblemSectionsSplitPodcasts(t *testing.T) {
	texts := func(rows []problemArchive) (out string) {
		for _, p := range rows {
			for _, s := range p.Sentences {
				out += s.Text
			}
			out += map[bool]string{true: "+ ", false: " "}[p.Repeated]
		}
		return
	}
	owner := []problemSentence{{Owner: true, Text: "a"}, {Text: "b"}, {Known: true, Text: "c"}}
	v := problemOverview{Owner: []problemArchive{{Sentences: owner}, {Sentences: owner[:1]}}, Waiting: []problemArchive{{Sentences: owner[1:]}, {Sentences: owner[2:]}}}
	for i, want := range []string{"a a ", "b+ b ", "c+ c+ c "} {
		if got := texts([]func() []problemArchive{v.NeedsYou, v.ByItself, v.Acknowledged}[i]()); got != want {
			t.Errorf("section %d: %q", i, got)
		}
	}
}
