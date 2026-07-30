package web

import "time"

// formatTimeMS renders a unix-millisecond timestamp as a human-readable
// UTC string, or "" when ms is zero/negative (never set).
func formatTimeMS(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04 UTC")
}
