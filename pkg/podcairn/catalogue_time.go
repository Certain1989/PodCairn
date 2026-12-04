package podcairn

import "time"

// Catalogue operational times use UTC Unix milliseconds. A due time is
// rounded up, not down: persistence must never admit a retry or new pass
// before the actual deadline. A clock observation uses UnixMilli directly.
// Zero remains the explicit immediately-due marker in companion scheduling.
func catalogueDeadline(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		ms++
	}
	return ms
}
