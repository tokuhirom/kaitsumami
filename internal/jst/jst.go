// Package jst provides the fixed time zone kaitsumami uses for display,
// backup file names and the monthly usage window.
package jst

import "time"

// Zone is Asia/Tokyo as a fixed offset, so the binary doesn't depend on a
// tzdata installation (Japan has no DST).
var Zone = time.FixedZone("JST", 9*60*60)

// Month returns the "YYYY-MM" usage bucket t falls in.
func Month(t time.Time) string { return t.In(Zone).Format("2006-01") }
