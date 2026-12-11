package catalog

import "sync"

// Command progress (pgstat_progress_start_command / pg_stat_get_progress_info):
// a backend running a reportable command registers a row source under its
// pid; the pg_stat_progress_* views list the current rows. M0149-0033d.
var progressRows sync.Map // command → *sync.Map (pid → func() []string)

// StartCommandProgress registers rowFn as pid's progress row for command
// ("VACUUM", ...) and returns the function that ends it
// (pgstat_progress_end_command).
func StartCommandProgress(command, pid string, rowFn func() []string) (end func()) {
	m, _ := progressRows.LoadOrStore(command, &sync.Map{})
	rows := m.(*sync.Map)
	rows.Store(pid, rowFn)
	return func() { rows.Delete(pid) }
}

// commandProgressRows returns the current progress rows of command.
func commandProgressRows(command string) [][]string {
	out := [][]string{}
	m, ok := progressRows.Load(command)
	if !ok {
		return out
	}
	m.(*sync.Map).Range(func(_, v any) bool {
		out = append(out, v.(func() []string)())
		return true
	})
	return out
}
