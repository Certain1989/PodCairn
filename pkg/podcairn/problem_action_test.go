package podcairn

import "testing"

func TestProblemNextActionUsesConservativePriority(t *testing.T) {
	tests := []struct {
		name     string
		problem  problemArchive
		deleting bool
		paused   bool
		retired  bool
		want     string
		kind     string
	}{
		{name: "deletion dominates", deleting: true, problem: problemArchive{Integrity: archiveStatus{RepairPending: 1}}, kind: "inspect-deletion", want: "Look at the deletion on the podcast’s page"},
		{name: "held transaction", problem: problemArchive{Integrity: archiveStatus{IntentHeld: 1, Damaged: 1}}, kind: "inspect-recovery", want: "Look at the unfinished repair or download on the podcast’s page"},
		{name: "cover", problem: problemArchive{Integrity: archiveStatus{CoverStatus: "missing", Missing: 1}}, kind: "review-cover", want: "Look at the cover, or verify the podcast’s files"},
		{name: "integrity", problem: problemArchive{Integrity: archiveStatus{CompanionDamaged: 1}}, kind: "verify-integrity", want: "Look at the affected episodes, or verify the podcast’s files"},
		{name: "paused retry", paused: true, problem: problemArchive{Failed: true}, kind: "review-paused-retry", want: "The podcast is paused; look at the failed downloads before you resume it"},
		{name: "retry", problem: problemArchive{FeedRetry: true}, kind: "refresh-if-eligible", want: "Look at the failed downloads; PodCairn tries again by itself"},
		{name: "paused policy", paused: true, problem: problemArchive{}, kind: "review-paused-policy", want: "The podcast is paused; check its settings before you resume it"},
		{name: "retired policy", retired: true, problem: problemArchive{}, kind: "review-retired-policy", want: "The podcast is unsubscribed; look at what is archived before you subscribe again"},
		{name: "retired retry stays review only", retired: true, problem: problemArchive{FeedRetry: true}, kind: "review-retired-policy", want: "The podcast is unsubscribed; look at what is archived before you subscribe again"},
		{name: "skipped scope", problem: problemArchive{Integrity: archiveStatus{Skipped: 1}}, kind: "review-skipped-scope", want: "Look at the skipped episodes before you change the filters"},
		{name: "unknown defaults to review", problem: problemArchive{}, kind: "inspect-status", want: "Look at the podcast’s page"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, got := problemActionProjection(tt.problem.Integrity, tt.deleting, tt.paused, tt.retired, tt.problem.Failed, tt.problem.FeedRetry, tt.problem.OtherRetry)
			if got != tt.want || kind != tt.kind {
				t.Fatalf("problem action = %q/%q, want %q/%q", kind, got, tt.kind, tt.want)
			}
		})
	}
}
