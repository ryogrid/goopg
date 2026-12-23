package misc

import "strings"

// SearchPath returns the schemas a search_path value names, exactly as written,
// $user included. Like PG's check_search_path it takes a value that is no
// identifier list for an empty one.
func SearchPath(value string) []string {
	items, _ := SplitIdentifierList(value)
	return items
}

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
