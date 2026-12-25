package optimizer

import (
	"testing"
	"time"
)

// TestISOTime compares isoTime with time.Parse, which reads what isoTime declines.
func TestISOTime(t *testing.T) {
	for _, s := range []string{
		"1995-06-17", "2000-02-29", "1900-02-29", "0001-01-01", "2021-13-01", "2021-00-10", "2021-01-00", "2021-04-31", "2021-1-011",
		"1995-06-17 00:00:00", "1995-06-17 23:59:59", "1995-06-17 24:00:00", "1995-06-17 12:60:00", "1995-06-17T12:00:00", "1995-06-17 1a:00:00",
		"1995-06-17 12:00", "infinity", "", "abcdefghij", "10000-01-01",
	} {
		layout := "2006-01-02"
		if len(s) > 10 {
			layout = "2006-01-02 15:04:05"
		}
		want, err := time.Parse(layout, s)
		got, ok := isoTime(s)
		if ok != (err == nil) || ok && !got.Equal(want) {
			t.Errorf("isoTime(%q) = %v, %v; time.Parse gives %v, %v", s, got, ok, want, err)
		}
	}
	if n := testing.AllocsPerRun(10, func() { numericValue("1995-06-17 00:00:00", "timestamp") }); n != 0 {
		t.Errorf("%v allocations", n)
	}
}
