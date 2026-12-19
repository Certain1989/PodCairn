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
		{name: "deletion dominates", deleting: true, problem: problemArchive{Integrity: archiveStatus{RepairPending: 1}}, kind: "inspect-deletion", want: "Inspect deletion recovery on the archive page"},
		{name: "held transaction", problem: problemArchive{Integrity: archiveStatus{IntentHeld: 1, Damaged: 1}}, kind: "inspect-recovery", want: "Inspect pending repair and recovery on the archive page"},
		{name: "cover", problem: problemArchive{Integrity: archiveStatus{CoverStatus: "missing", Missing: 1}}, kind: "review-cover", want: "Inspect owned cover evidence or verify the archive"},
		{name: "integrity", problem: problemArchive{Integrity: archiveStatus{CompanionDamaged: 1}}, kind: "verify-integrity", want: "Inspect affected episodes or verify the archive"},
		{name: "paused retry", paused: true, problem: problemArchive{Failed: true}, kind: "review-paused-retry", want: "Acquisition is paused; inspect recorded retry evidence before resuming"},
		{name: "retry", problem: problemArchive{FeedRetry: true}, kind: "refresh-if-eligible", want: "Inspect source and retry status; refresh when allowed"},
		{name: "paused policy", paused: true, problem: problemArchive{}, kind: "review-paused-policy", want: "Acquisition is paused; review archive policy before resuming"},
		{name: "retired policy", retired: true, problem: problemArchive{}, kind: "review-retired-policy", want: "Subscription is retired; review retained archive state before resuming"},
		{name: "retired retry stays review only", retired: true, problem: problemArchive{FeedRetry: true}, kind: "review-retired-policy", want: "Subscription is retired; review retained archive state before resuming"},
		{name: "skipped scope", problem: problemArchive{Integrity: archiveStatus{Skipped: 1}}, kind: "review-skipped-scope", want: "Review skipped episodes and archive filters before changing acquisition policy"},
		{name: "unknown defaults to review", problem: problemArchive{}, kind: "inspect-status", want: "Inspect affected archive and recorded integrity details"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, got := problemActionProjection(tt.problem.Integrity, tt.deleting, tt.paused, tt.retired, tt.problem.Failed, tt.problem.FeedRetry, tt.problem.OtherRetry)
			tt.problem.Meta.Retired = tt.retired
			if got != tt.want || kind != tt.kind || problemNextAction(tt.problem, tt.deleting, tt.paused) != got {
				t.Fatalf("problem action = %q/%q, want %q/%q", kind, got, tt.kind, tt.want)
			}
		})
	}
}
