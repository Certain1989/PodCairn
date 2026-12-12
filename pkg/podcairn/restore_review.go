package podcairn

import (
	"context"
	"database/sql"
)

// Counts are exact through 1000; 1001 means more than 1000. No review state
// is persisted separately, and no operator choice is inferred from a pause.
type restoreReviewTask struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	State string `json:"state"`
	Count int    `json:"count,omitempty"`
	Link  string `json:"link,omitempty"`
}

type restoreReviewProjection struct {
	Pending   bool                `json:"pending"`
	Uncertain bool                `json:"uncertain"`
	Tasks     []restoreReviewTask `json:"tasks"`
}

const restoreReviewSQL = `SELECT network_review_required,
 (SELECT count(*) FROM (SELECT 1 FROM rss_grants INDEXED BY rss_grants_restore_review WHERE restore_pending=1 LIMIT 1001)),
 min(1001,(SELECT count(*) FROM (SELECT 1 FROM intents INDEXED BY intents_restore_review WHERE held_reason='restored-identity-unverified' LIMIT 1001))+
 (SELECT count(*) FROM (SELECT 1 FROM deletion_intents INDEXED BY deletion_intents_restore_review WHERE held_reason='restored-identity-unverified' LIMIT 1001))+
 (SELECT count(*) FROM (SELECT 1 FROM artwork_intents INDEXED BY artwork_intents_restore_review WHERE restored=1 LIMIT 1001))+
 (SELECT count(*) FROM (SELECT 1 FROM protected_promotions INDEXED BY protected_promotions_restore_review WHERE restored=1 LIMIT 1001))+
 (SELECT count(*) FROM (SELECT 1 FROM companion_file_intents INDEXED BY companion_file_intents_restore_review WHERE restored=1 LIMIT 1001))+
 (SELECT count(*) FROM (SELECT 1 FROM companion_file_repairs INDEXED BY companion_file_repairs_restore_review WHERE restored=1 LIMIT 1001))),
 (SELECT count(*) FROM (SELECT 1 FROM podcasts INDEXED BY podcast_operational_paused WHERE paused=1 AND retired=0 LIMIT 1001)),
 EXISTS(SELECT 1 FROM notification_settings WHERE review_required=1),
 EXISTS(SELECT 1 FROM catalogue_backup_policy WHERE retain_count>0 AND enabled=0)
 FROM archive WHERE singleton=1`

func readRestoreReview(ctx context.Context, r *archiveRoots) (v restoreReviewProjection, result error) {
	v.Tasks = []restoreReviewTask{{Key: "external", Label: "Host mounts, ownership, archive binding and external credentials must be checked independently", State: "unobservable"}}
	if r == nil || r.config == nil {
		v.Uncertain = true
		return v, nil
	}
	if pathExistsAt(r.config, ".restore-pending") || pathExistsAt(r.config, restoreMarker) {
		b, err := privateInput(r.config, restoreMarker, 32)
		v.Pending = true
		v.Uncertain = pathExistsAt(r.config, ".restore-pending") || err != nil || string(b) != r.id
		v.Tasks = append(v.Tasks, restoreReviewTask{Key: "transaction", Label: "Restore transaction marker remains; keep the writer stopped and use supported recovery", State: "pending", Count: 1})
		return v, nil
	}
	if r.catalogue == nil {
		v.Uncertain = true
		return v, nil
	}
	var trust, grants, holds, paused, notifications, schedule int
	if e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, restoreReviewSQL).Scan(&trust, &grants, &holds, &paused, &notifications, &schedule)
	}); e != nil {
		v.Uncertain = true
		return v, e
	}
	for _, task := range []restoreReviewTask{
		{"grants", "Review restored RSS grants and distribution settings", "pending", grants, "/settings/distribution"},
		{"network", "Review restored trusted network rules", "pending", trust, "/settings/network"},
		{"notifications", "Review notification destination and provision credentials", "pending", notifications, "/settings/notifications"},
		{"held", "Inspect restored transaction holds and preserved evidence", "pending", holds, "/problems?issue=recovery"},
		{"subscriptions", "Paused subscriptions (resume only by deliberate choice)", "operator-choice", paused, "/"},
		{"schedule", "Configured backup schedule is disabled (enable only by deliberate choice)", "operator-choice", schedule, "/settings/backups"},
	} {
		if task.Count == 0 {
			continue
		}
		v.Pending = v.Pending || task.State == "pending"
		v.Tasks = append(v.Tasks, task)
	}
	return v, nil
}
