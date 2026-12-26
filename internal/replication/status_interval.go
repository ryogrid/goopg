package replication

import (
	"strconv"
	"strings"
	"time"
)

// statusClock says when a receiver has to report without a reason: each
// wal_receiver_status_interval, which a reload can change. 0 turns it off.
type statusClock struct {
	interval func() time.Duration
	last     time.Time
	ticker   *time.Ticker
}

// newStatusClock uses fixed without a function.
func newStatusClock(interval func() time.Duration, fixed time.Duration) *statusClock {
	every := time.Second
	if interval == nil {
		interval = func() time.Duration { return fixed }
		every = min(every, fixed)
	}
	return &statusClock{interval: interval, last: time.Now(), ticker: time.NewTicker(every)}
}

// due is asked at each tick.
func (c *statusClock) due() bool {
	iv := c.interval()
	// The ticks are not exact.
	if iv <= 0 || time.Since(c.last) < iv-iv/10 {
		return false
	}
	c.last = time.Now()
	return true
}

// walWriterDelayOf reads wal_writer_delay.
func walWriterDelayOf(setting func(name string) (string, bool)) func() time.Duration {
	return func() time.Duration {
		if setting != nil {
			if v, ok := setting("wal_writer_delay"); ok {
				if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
					return time.Duration(n) * time.Millisecond
				}
			}
		}
		return 200 * time.Millisecond
	}
}

// statusIntervalOf reads wal_receiver_status_interval.
func statusIntervalOf(setting func(name string) (string, bool)) func() time.Duration {
	if setting == nil {
		return nil
	}
	return func() time.Duration {
		if v, ok := setting("wal_receiver_status_interval"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
				return time.Duration(n) * time.Second
			}
		}
		return 10 * time.Second
	}
}
