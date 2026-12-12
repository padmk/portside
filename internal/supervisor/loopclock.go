package supervisor

import "time"

// unixNano is t as the loop keeps a time: Unix nanoseconds, 0 for the zero
// time (the loop packages do not import time).
func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// clockOf is the time the loop kept as n, the zero time for 0.
func clockOf(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}
