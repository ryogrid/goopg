package initdb

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/utils/misc"
)

// SetLocales is setlocales of initdb.c for the options of the command line: what neither
// --locale nor an option of its own names comes from the environment. It returns what
// initdb prints about it.
//
// goopg orders text by its bytes, as C, POSIX and C.UTF-8 do. LC_COLLATE of the environment
// is taken only if it is one of these, and is C otherwise.
func (o *Options) SetLocales(getenv func(string) string) (messages []string, err error) {
	// goopg does not choose the encoding by the locale: one of another encoding is not used.
	unusable := ""
	names := make([]string, 6)
	for i, c := range []struct {
		option   *string
		category string
	}{{&o.LCCollate, "LC_COLLATE"}, {&o.LCCtype, "LC_CTYPE"}, {&o.LCMessages, "LC_MESSAGES"},
		{&o.LCMonetary, "LC_MONETARY"}, {&o.LCNumeric, "LC_NUMERIC"}, {&o.LCTime, "LC_TIME"}} {
		name := *c.option
		if name == "" {
			name = o.Locale
		}
		if name != "" {
			if !misc.LocaleAvailable(name) {
				return nil, fmt.Errorf("goopg init: invalid locale name \"%s\"\nhint: If the locale name is specific to ICU, use --icu-locale.", name)
			}
			if c.category == "LC_COLLATE" && !ordersByBytes(name) {
				messages = append(messages, fmt.Sprintf("WARNING:  goopg orders text by its bytes, not by LC_COLLATE \"%s\".", name))
			}
			names[i] = name
			continue
		}
		name = "C"
		for _, v := range []string{"LC_ALL", c.category, "LANG"} {
			if s := getenv(v); s != "" {
				name = s
				break
			}
		}
		if !misc.LocaleAvailable(name) {
			return nil, fmt.Errorf("goopg init: invalid locale settings; check LANG and LC_* environment variables")
		}
		if enc := pgGetEncodingFromLocale(name); o.Encoding == "" && enc != pgEncUTF8 && enc != pgEncSQLASCII && enc != -1 {
			unusable, name = name, "C"
		}
		if c.category == "LC_COLLATE" && !ordersByBytes(name) {
			messages = append(messages, fmt.Sprintf("LC_COLLATE is \"C\", not \"%s\": goopg orders text by its bytes.", name))
			name = "C"
		}
		if names[i] = name; name != "C" {
			*c.option = name
		}
	}
	if unusable != "" {
		messages = append(messages, fmt.Sprintf("The locale \"%s\" of the environment is not used: its encoding is not UTF8.", unusable))
	}
	same := true
	for _, n := range names {
		same = same && n == names[0]
	}
	if same && (o.LocaleProvider == "" || o.LocaleProvider == "libc") {
		return append([]string{fmt.Sprintf("The database cluster will be initialized with locale \"%s\".", names[0])}, messages...), nil
	}
	provider := o.LocaleProvider
	if provider == "" {
		provider = "libc"
	}
	return append([]string{"The database cluster will be initialized with this locale configuration:",
		"  locale provider:   " + provider,
		"  LC_COLLATE:  " + names[0], "  LC_CTYPE:    " + names[1], "  LC_MESSAGES: " + names[2],
		"  LC_MONETARY: " + names[3], "  LC_NUMERIC:  " + names[4], "  LC_TIME:     " + names[5]}, messages...), nil
}

// ordersByBytes reports whether a locale of libc orders text of UTF8 as goopg does.
func ordersByBytes(name string) bool {
	switch strings.ToLower(name) {
	case "c", "posix", "c.utf-8", "c.utf8":
		return true
	}
	return false
}
