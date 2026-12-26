package executor

import (
	"syscall"
	"time"
)

// statTimes are st_atime and st_ctime in whole seconds.
func statTimes(st *syscall.Stat_t) (atime, ctime time.Time) {
	return time.Unix(int64(st.Atim.Sec), 0), time.Unix(int64(st.Ctim.Sec), 0)
}
