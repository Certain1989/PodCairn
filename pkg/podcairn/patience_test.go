package podcairn

import "time"

// patience is how long a test waits for something that must happen. The race
// detector makes the application many times slower, so a wait that is ample in
// an ordinary build can end there although nothing is wrong. Ordinary builds
// keep the stated limit.
func patience(d time.Duration) time.Duration {
	if raceBuild {
		return 4 * d
	}
	return d
}
