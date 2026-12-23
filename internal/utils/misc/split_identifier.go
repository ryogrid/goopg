package misc

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
)

// SearchPath returns the schemas a search_path value names, exactly as written,
// $user included. Like PG's check_search_path it takes a value that is no
// identifier list for an empty one.
// Every statement asks several times, nearly always for the same value, so
// the last answer is kept. The result is shared: callers must not change it.
func SearchPath(value string) []string {
	if last := lastSearchPath.Load(); last != nil && last.value == value {
		return last.items
	}
	items, _ := SplitIdentifierList(value)
	lastSearchPath.Store(&parsedSearchPath{value, slices.Clip(items)})
	return items
}

type parsedSearchPath struct {
	value string
	items []string
}

var lastSearchPath atomic.Pointer[parsedSearchPath]

// SplitIdentifierList is varlena.c SplitIdentifierString with a ','
// separator, the parser list GUCs such as log_destination use. Elements
// are separated by commas with optional whitespace. A double-quoted
// element keeps its case, and "" inside it is a literal quote. An unquoted
// element is downcased. An empty string is an empty list. An empty
// element, an unterminated quote, or junk after a quoted element makes
// ok false.
func SplitIdentifierList(raw string) (items []string, ok bool) {
	s := strings.TrimLeft(raw, " \t\n\r\f\v")
	if s == "" {
		return nil, true
	}
	for {
		var item string
		if strings.HasPrefix(s, `"`) {
			var b strings.Builder
			i := 1
			for {
				j := strings.IndexByte(s[i:], '"')
				if j < 0 {
					return nil, false // unterminated quote
				}
				b.WriteString(s[i : i+j])
				i += j + 1
				if i < len(s) && s[i] == '"' {
					b.WriteByte('"')
					i++
					continue
				}
				break
			}
			item = b.String()
			s = s[i:]
		} else {
			end := strings.IndexAny(s, ", \t\n\r\f\v")
			if end < 0 {
				end = len(s)
			}
			item = strings.ToLower(s[:end])
			s = s[end:]
		}
		if item == "" {
			return nil, false // empty element
		}
		items = append(items, item)
		s = strings.TrimLeft(s, " \t\n\r\f\v")
		if s == "" {
			return items, true
		}
		if s[0] != ',' {
			return nil, false // junk after an element
		}
		s = strings.TrimLeft(s[1:], " \t\n\r\f\v")
	}
}

// RoleSelfGrant reads a createrole_self_grant list (check_createrole_self_grant,
// commands/user.c).
func RoleSelfGrant(v string) (inherit, set bool, err error) {
	bad := func(detail string) error {
		return &ValidationError{Msg: fmt.Sprintf("invalid value for parameter %q: %q", "createrole_self_grant", v), Detail: detail}
	}
	items, ok := SplitIdentifierList(v)
	if !ok {
		return false, false, bad("List syntax is invalid.")
	}
	for _, tok := range items {
		switch {
		case strings.EqualFold(tok, "set"):
			set = true
		case strings.EqualFold(tok, "inherit"):
			inherit = true
		default:
			return false, false, bad(fmt.Sprintf("Unrecognized key word: %q.", tok))
		}
	}
	return inherit, set, nil
}

func checkCreateRoleSelfGrant(v string) error {
	_, _, err := RoleSelfGrant(v)
	return err
}
