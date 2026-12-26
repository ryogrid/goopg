package vacuum

import "time"

// Delay makes a VACUUM or ANALYZE sleep in proportion to the pages it uses
// (vacuum_delay_point), and stops it when it is canceled. A nil Delay does
// nothing.
type Delay struct {
	// Costs gives vacuum_cost_delay in milliseconds, 0 for no sleeping, and
	// vacuum_cost_limit. They can change while a table is worked on.
	Costs func() (delay float64, limit int)
	// The costs of a page that was read and of one that was changed.
	PageMiss, PageDirty int
	// Interrupt gives the error that ends the work.
	Interrupt func() error

	balance, calls int
	delay          float64
	limit          int
	failsafe       bool
}

// Page counts a page.
func (d *Delay) Page(dirtied bool) {
	if d == nil {
		return
	}
	d.balance += d.PageMiss
	if dirtied {
		d.balance += d.PageDirty
	}
}

// Point is to be called without a lock on a page.
func (d *Delay) Point() error {
	if d == nil {
		return nil
	}
	if d.Interrupt != nil {
		if err := d.Interrupt(); err != nil {
			return err
		}
	}
	if d.Costs == nil || d.failsafe {
		return nil
	}
	if d.calls%64 == 0 || d.balance >= d.limit {
		d.delay, d.limit = d.Costs()
	}
	d.calls++
	if d.delay <= 0 {
		d.balance = 0
	} else if d.balance >= d.limit {
		ms := min(d.delay*float64(d.balance)/float64(d.limit), d.delay*4)
		time.Sleep(time.Duration(ms * float64(time.Millisecond)))
		d.balance = 0
	}
	return nil
}
