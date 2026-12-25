// Package syslogger is goopg's logging collector: PostgreSQL's
// src/backend/postmaster/syslogger.c.
//
// With logging_collector = on, PG's postmaster starts a syslogger process.
// The process reads every server process's stderr through a pipe and
// writes it to log_directory/strftime(log_filename). It records the files
// in use in $PGDATA/current_logfiles (update_metainfo_datafile). goopg's
// backends are goroutines of one process, so the collector is a file
// descriptor redirect instead of a process: fds 1 and 2 are pointed at the
// current log file, so the server's slog output and anything written to
// stderr lands there, as it would through the syslogger pipe.
//
// M0095-0004h1 covers the stderr destination, the file naming and
// current_logfiles. csvlog/jsonlog (h3) and rotation (h5) build on it.
package syslogger

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goopg/goopg/internal/common/fileperm"
)

// MetainfoFile is LOG_METAINFO_DATAFILE, relative to the data directory.
const MetainfoFile = "current_logfiles"

// metainfoTmp is LOG_METAINFO_DATAFILE_TMP.
const metainfoTmp = MetainfoFile + ".tmp"

// Options are the collector's GUCs as read at server start.
type Options struct {
	Enabled      bool     // logging_collector
	Destinations []string // log_destination, lower-cased
	Directory    string   // log_directory, relative to the data directory or absolute
	Filename     string   // log_filename, a strftime pattern
	FileMode     os.FileMode
	Location     *time.Location // log_timezone
}

// Collector is a running logging collector.
type Collector struct {
	dataDir string
	opts    Options
	file    *os.File
	// stderrName is last_sys_file_name: log_directory/name, as written to
	// current_logfiles.
	stderrName string
	// csv and json are the csvlog and jsonlog files, open when
	// log_destination lists them (last_csv_file_name, last_json_file_name).
	mu       sync.Mutex
	csv      *os.File
	csvName  string
	json     *os.File
	jsonName string
}

// RemoveMetainfo is PostmasterMain's unlink of a stale current_logfiles,
// done at every start before the collector (if any) writes a new one.
func RemoveMetainfo(dataDir string) error {
	err := os.Remove(filepath.Join(dataDir, MetainfoFile))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("could not remove file %q: %w", MetainfoFile, err)
	}
	return nil
}

// Start is SysLogger_Start. It opens the first stderr log file, redirects
// fds 1 and 2 to it, and writes current_logfiles. With the collector off it
// returns nil and does nothing.
func Start(dataDir string, opts Options, now time.Time) (*Collector, error) {
	if !opts.Enabled {
		return nil, nil
	}
	if opts.Location == nil {
		opts.Location = time.UTC
	}
	c := &Collector{dataDir: dataDir, opts: opts}
	// MakePGDirectory(Log_directory): an existing directory is fine.
	if err := os.MkdirAll(c.abs(opts.Directory), fileperm.Dir()); err != nil {
		return nil, fmt.Errorf("could not create log directory %q: %w", opts.Directory, err)
	}
	name := FileName(opts.Directory, opts.Filename, now.In(opts.Location), "")
	f, err := c.open(name)
	if err != nil {
		return nil, err
	}
	for _, fd := range []int{1, 2} {
		if err := unix.Dup2(int(f.Fd()), fd); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("could not redirect stderr: %w", err)
		}
	}
	c.file, c.stderrName = f, name
	// open_csvlogfile / open_jsonlogfile: the same name with .csv / .json.
	if c.has("csvlog") {
		c.csvName = FileName(opts.Directory, opts.Filename, now.In(opts.Location), ".csv")
		if c.csv, err = c.open(c.csvName); err != nil {
			return nil, err
		}
	}
	if c.has("jsonlog") {
		c.jsonName = FileName(opts.Directory, opts.Filename, now.In(opts.Location), ".json")
		if c.json, err = c.open(c.jsonName); err != nil {
			return nil, err
		}
	}
	if err := c.updateMetainfo(); err != nil {
		return c, err
	}
	return c, nil
}

// WriteRecord writes r to the csvlog and jsonlog files that are open
// (write_csvlog / write_jsonlog). A nil collector does nothing.
func (c *Collector) WriteRecord(r Record) {
	if c == nil || (c.csv == nil && c.json == nil) {
		return
	}
	line := nextLine(r.PID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.csv != nil {
		_, _ = c.csv.WriteString(FormatCSV(r, line))
	}
	if c.json != nil {
		_, _ = c.json.WriteString(FormatJSON(r, line))
	}
}

// StderrFile is the stderr log file currently in use, relative to the data
// directory when log_directory is relative.
func (c *Collector) StderrFile() string { return c.stderrName }

func (c *Collector) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.dataDir, p)
}

// open is logfile_open(filename, "a"): append, created at
// log_file_mode | S_IWUSR (the syslogger sets the umask for the call).
func (c *Collector) open(name string) (*os.File, error) {
	path := c.abs(name)
	_, statErr := os.Stat(path)
	mode := c.opts.FileMode | 0o200
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, mode)
	if err != nil {
		return nil, fmt.Errorf("could not open log file %q: %w", name, err)
	}
	if os.IsNotExist(statErr) {
		_ = f.Chmod(mode) // the process umask must not narrow log_file_mode
	}
	return f, nil
}

func (c *Collector) has(dest string) bool {
	for _, d := range c.opts.Destinations {
		if d == dest {
			return true
		}
	}
	return false
}

// updateMetainfo is update_metainfo_datafile: one "<format> <file>" line per
// file-based destination in use, written to a temporary file and renamed;
// no file-based destination removes current_logfiles.
func (c *Collector) updateMetainfo() error {
	var b strings.Builder
	if c.has("stderr") && c.stderrName != "" {
		fmt.Fprintf(&b, "stderr %s\n", c.stderrName)
	}
	if c.has("csvlog") && c.csvName != "" {
		fmt.Fprintf(&b, "csvlog %s\n", c.csvName)
	}
	if c.has("jsonlog") && c.jsonName != "" {
		fmt.Fprintf(&b, "jsonlog %s\n", c.jsonName)
	}
	if b.Len() == 0 {
		return RemoveMetainfo(c.dataDir)
	}
	tmp := filepath.Join(c.dataDir, metainfoTmp)
	if err := os.WriteFile(tmp, []byte(b.String()), fileperm.File()); err != nil {
		return fmt.Errorf("could not write file %q: %w", metainfoTmp, err)
	}
	if err := os.Rename(tmp, filepath.Join(c.dataDir, MetainfoFile)); err != nil {
		return fmt.Errorf("could not rename file %q to %q: %w", metainfoTmp, MetainfoFile, err)
	}
	return nil
}

// FileName is logfile_getname: directory + "/" + strftime(pattern, t). A
// non-empty suffix (".csv", ".json") replaces a trailing ".log", or is
// appended.
func FileName(directory, pattern string, t time.Time, suffix string) string {
	name := directory + "/" + Strftime(pattern, t)
	if suffix != "" {
		name = strings.TrimSuffix(name, ".log") + suffix
	}
	return name
}

// Strftime is pg_strftime (src/timezone/strftime.c) for the conversions a
// log_filename uses. Any other conversion is copied unchanged.
func Strftime(pattern string, t time.Time) string {
	var b strings.Builder
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if ch != '%' || i+1 == len(pattern) {
			b.WriteByte(ch)
			continue
		}
		i++
		switch pattern[i] {
		case 'Y':
			fmt.Fprintf(&b, "%04d", t.Year())
		case 'y':
			fmt.Fprintf(&b, "%02d", t.Year()%100)
		case 'C':
			fmt.Fprintf(&b, "%02d", t.Year()/100)
		case 'm':
			fmt.Fprintf(&b, "%02d", int(t.Month()))
		case 'd':
			fmt.Fprintf(&b, "%02d", t.Day())
		case 'e':
			fmt.Fprintf(&b, "%2d", t.Day())
		case 'H':
			fmt.Fprintf(&b, "%02d", t.Hour())
		case 'I':
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			fmt.Fprintf(&b, "%02d", h)
		case 'M':
			fmt.Fprintf(&b, "%02d", t.Minute())
		case 'S':
			fmt.Fprintf(&b, "%02d", t.Second())
		case 'j':
			fmt.Fprintf(&b, "%03d", t.YearDay())
		case 'a':
			b.WriteString(t.Format("Mon"))
		case 'A':
			b.WriteString(t.Weekday().String())
		case 'b', 'h':
			b.WriteString(t.Format("Jan"))
		case 'B':
			b.WriteString(t.Month().String())
		case 'p':
			if t.Hour() < 12 {
				b.WriteString("AM")
			} else {
				b.WriteString("PM")
			}
		case 'u':
			wd := int(t.Weekday())
			if wd == 0 {
				wd = 7
			}
			b.WriteString(strconv.Itoa(wd))
		case 'w':
			b.WriteString(strconv.Itoa(int(t.Weekday())))
		case 's':
			b.WriteString(strconv.FormatInt(t.Unix(), 10))
		case 'Z':
			z, _ := t.Zone()
			b.WriteString(z)
		case 'z':
			b.WriteString(t.Format("-0700"))
		case 'F':
			b.WriteString(t.Format("2006-01-02"))
		case 'T':
			b.WriteString(t.Format("15:04:05"))
		case 'R':
			b.WriteString(t.Format("15:04"))
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case '%':
			b.WriteByte('%')
		default:
			b.WriteByte('%')
			b.WriteByte(pattern[i])
		}
	}
	return b.String()
}

// LogrotateSignalFile is LOGROTATE_SIGNAL_FILE: pg_ctl logrotate creates it
// in the data directory before it sends the postmaster SIGUSR1.
const LogrotateSignalFile = "logrotate"

// CheckLogrotateSignal is postmaster.c CheckLogrotateSignal: it reports
// whether the logrotate file exists, and removes it.
func CheckLogrotateSignal(dataDir string) bool {
	path := filepath.Join(dataDir, LogrotateSignalFile)
	if _, err := os.Stat(path); err != nil {
		return false
	}
	_ = os.Remove(path)
	return true
}

// Rotate is logfile_rotate for a requested rotation (pg_ctl logrotate,
// rotation_requested). Each open destination switches to
// strftime(log_filename) at now, with the stderr file dup2'ed onto fds 1 and
// 2 again. current_logfiles is then rewritten. A rotation that lands on the
// same file name reopens that file in append mode; log_truncate_on_rotation
// applies only to time-based rotation, so it is not used here.
func (c *Collector) Rotate(now time.Time) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t := now.In(c.opts.Location)
	name := FileName(c.opts.Directory, c.opts.Filename, t, "")
	f, err := c.open(name)
	if err != nil {
		return err
	}
	for _, fd := range []int{1, 2} {
		if err := unix.Dup2(int(f.Fd()), fd); err != nil {
			_ = f.Close()
			return fmt.Errorf("could not redirect stderr: %w", err)
		}
	}
	if c.file != nil {
		_ = c.file.Close()
	}
	c.file, c.stderrName = f, name
	if c.csv != nil {
		c.csvName = FileName(c.opts.Directory, c.opts.Filename, t, ".csv")
		nf, err := c.open(c.csvName)
		if err != nil {
			return err
		}
		_ = c.csv.Close()
		c.csv = nf
	}
	if c.json != nil {
		c.jsonName = FileName(c.opts.Directory, c.opts.Filename, t, ".json")
		nf, err := c.open(c.jsonName)
		if err != nil {
			return err
		}
		_ = c.json.Close()
		c.json = nf
	}
	return c.updateMetainfo()
}
