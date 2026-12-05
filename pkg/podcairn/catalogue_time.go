package podcairn

import (
	"database/sql"
	"time"
)

// Catalogue operational times use UTC Unix milliseconds. A due time is
// rounded up, not down: persistence must never admit a retry or new pass
// before the actual deadline. A clock observation uses UnixMilli directly.
// Zero remains the explicit immediately-due marker in companion scheduling.
func catalogueTime(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64).UTC()
}

func catalogueDeadline(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		ms++
	}
	return ms
}

// Authorization windows use a floored expiry, unlike retry deadlines.
// A missing expiry or a clock rollback outside the window cannot authorize
// publication. Cleanup of expired private scratch is separately admitted.
func repairExpiryValid(expiry sql.NullInt64, now time.Time) bool {
	if !expiry.Valid {
		return false
	}
	t := catalogueTime(expiry)
	return now.Before(t) && !now.Before(t.Add(-repairPreviewLifetime))
}
