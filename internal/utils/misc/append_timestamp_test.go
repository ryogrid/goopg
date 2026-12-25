package misc

import (
	"testing"
	"time"
)

func TestAppendTimestampIsFormatTimestamp(t *testing.T) {
	times := []time.Time{
		time.Date(1996, 2, 29, 0, 0, 0, 0, time.UTC),
		time.Date(2024, 12, 31, 23, 59, 59, 999999000, time.UTC),
		time.Date(2024, 1, 2, 3, 4, 5, 500000000, time.UTC),
		time.Date(12024, 1, 2, 3, 4, 5, 0, time.UTC),
		time.Date(7, 1, 2, 3, 4, 5, 0, time.UTC),
		time.Date(0, 2, 29, 1, 2, 3, 4000, time.UTC),
		time.Date(-43, 3, 15, 0, 0, 0, 0, time.UTC),
	}
	for _, style := range []string{"ISO", "SQL", "Postgres", "German"} {
		for _, order := range []string{"MDY", "DMY", "YMD"} {
			for _, at := range times {
				if got, want := string(AppendTimestamp([]byte("a"), at, style, order)), "a"+FormatTimestamp(at, style, order); got != want {
					t.Errorf("%s, %s: got %s, want %s", style, order, got, want)
				}
			}
		}
	}
}
