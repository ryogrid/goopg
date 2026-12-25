package executor

import (
	"syscall"
	"time"
)

// statTimes are st_atime and st_ctime in whole seconds.
func statTimes(st *syscall.Stat_t) (atime, ctime time.Time) {
	return time.Unix(st.Atimespec.Sec, 0), time.Unix(st.Ctimespec.Sec, 0)
}
