package executor

// The structured formats of EXPLAIN (explain_format.c): one string for the whole output.

import (
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

func renderExplainGroup(format parser.ExplainFormat, query explainGroup) string {
	var b strings.Builder
	switch format {
	case parser.ExplainFormatXML:
		b.WriteString("<explain xmlns=\"http://www.postgresql.org/2009/explain\">\n")
		writeXMLGroup(&b, "Query", query, 1)
		b.WriteString("</explain>")
	case parser.ExplainFormatYAML:
		b.WriteString("- ")
		writeYAMLGroup(&b, query, 1, true)
	default:
		b.WriteString("[\n  ")
		writeJSONGroup(&b, query, 1)
		b.WriteString("\n]")
	}
	return b.String()
}

func writeExplainIndent(b *strings.Builder, indent int) {
	for range indent {
		b.WriteString("  ")
	}
}

// writeJSONItems writes n items, each on a line of its own, between two brackets.
func writeJSONItems(b *strings.Builder, brackets string, n, indent int, item func(i int)) {
	b.WriteByte(brackets[0])
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
		writeExplainIndent(b, indent+1)
		item(i)
	}
	b.WriteByte('\n')
	writeExplainIndent(b, indent)
	b.WriteByte(brackets[1])
}

func writeJSONGroup(b *strings.Builder, g explainGroup, indent int) {
	writeJSONItems(b, "{}", len(g), indent, func(i int) {
		b.WriteString(explainQuoted(g[i].key) + ": ")
		switch v := g[i].val.(type) {
		case explainGroup:
			writeJSONGroup(b, v, indent+1)
		case explainList:
			writeJSONItems(b, "[]", len(v.groups), indent+1, func(i int) { writeJSONGroup(b, v.groups[i], indent+2) })
		case [][]string:
			writeJSONItems(b, "[]", len(v), indent+1, func(i int) { b.WriteString(explainInlineList(v[i])) })
		case []string:
			b.WriteString(explainInlineList(v))
		default:
			b.WriteString(explainScalar(v))
		}
	})
}

func explainInlineList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = explainQuoted(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func explainScalar(v any) string {
	if n, ok := v.(explainNumber); ok {
		return string(n)
	}
	return explainQuoted(v.(string))
}

// explainQuoted is escape_json, which YAML uses too.
func explainQuoted(s string) string {
	const hex = "0123456789abcdef"
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= ' ':
			b.WriteByte(c)
		default:
			if k := strings.IndexByte("\b\f\n\r\t", c); k >= 0 {
				b.WriteString(`\` + "bfnrt"[k:k+1])
			} else {
				b.WriteString(`\u00` + hex[c>>4:c>>4+1] + hex[c&15:c&15+1])
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func writeXMLGroup(b *strings.Builder, tag string, g explainGroup, indent int) {
	tag = xmlTagName(tag)
	open := func(tag string, indent int) {
		writeExplainIndent(b, indent)
		b.WriteString("<" + tag + ">\n")
	}
	open(tag, indent)
	indent++
	items := func(tag string, list []string) {
		open(tag, indent)
		for _, s := range list {
			writeExplainIndent(b, indent+1)
			b.WriteString("<Item>" + xmlEscapeText(s) + "</Item>\n")
		}
		open("/"+tag, indent)
	}
	for _, p := range g {
		name := xmlTagName(p.key)
		switch v := p.val.(type) {
		case explainGroup:
			writeXMLGroup(b, p.key, v, indent)
		case explainList:
			open(name, indent)
			for _, e := range v.groups {
				writeXMLGroup(b, v.element, e, indent+1)
			}
			open("/"+name, indent)
		case [][]string:
			open(name, indent)
			indent++
			for _, list := range v {
				items(strings.TrimSuffix(name, "s"), list)
			}
			indent--
			open("/"+name, indent)
		case []string:
			items(name, v)
		default:
			s, ok := v.(string)
			if !ok {
				s = string(v.(explainNumber))
			}
			writeExplainIndent(b, indent)
			b.WriteString("<" + name + ">" + xmlEscapeText(s) + "</" + name + ">\n")
		}
	}
	open("/"+tag, indent-1)
}

// xmlTagName replaces what a tag cannot have (ExplainXMLTag).
func xmlTagName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '-'
	}, name)
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#x0d;")

func xmlEscapeText(s string) string { return xmlEscaper.Replace(s) }

// writeYAMLGroup writes the properties of g; the first one continues the line of the
// "- " that opens an item of a list.
func writeYAMLGroup(b *strings.Builder, g explainGroup, indent int, item bool) {
	line := func(indent int) {
		b.WriteByte('\n')
		writeExplainIndent(b, indent)
	}
	for i, p := range g {
		if i > 0 || !item {
			line(indent)
		}
		b.WriteString(p.key + ": ")
		switch v := p.val.(type) {
		case explainGroup:
			writeYAMLGroup(b, v, indent+1, false)
		case explainList:
			for _, e := range v.groups {
				line(indent + 1)
				b.WriteString("- ")
				writeYAMLGroup(b, e, indent+2, true)
			}
		case [][]string:
			for _, list := range v {
				line(indent + 1)
				b.WriteString("- " + explainInlineList(list))
			}
		case []string:
			for _, s := range v {
				line(indent + 1)
				b.WriteString("- " + explainQuoted(s))
			}
		default:
			b.WriteString(explainScalar(v))
		}
	}
}
