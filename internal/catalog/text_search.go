package catalog

import (
	"slices"
	"strconv"
	"sync"

	"github.com/goopg/goopg/internal/tsearch"
)

// The text search objects that initdb of PostgreSQL makes, next to those of users.

var builtinTSDicts = sync.OnceValue(func() (out []*UserTSDict) {
	for _, d := range tsearch.Dictionaries() {
		out = append(out, &UserTSDict{OID: d.OID, Name: d.Name, NamespaceOID: d.Nsp, Owner: d.Owner,
			Template: d.Template, InitOption: d.InitOption})
	}
	return out
})

var builtinTSConfigs = sync.OnceValue(func() (out []*UserTSConfig) {
	byOID := map[uint32]*UserTSConfig{}
	for _, c := range tsearch.Configs() {
		byOID[c.OID] = &UserTSConfig{OID: c.OID, Name: c.Name, NamespaceOID: c.Nsp, Owner: c.Owner, Parser: c.Parser}
		out = append(out, byOID[c.OID])
	}
	for _, m := range tsearch.ConfigMaps() { // in the order of (config, token type, number)
		c, token := byOID[m.Cfg], TSTokenTypeAlias(int(m.TokenType))
		if n := len(c.Mappings); n > 0 && c.Mappings[n-1].TokenType == token {
			c.Mappings[n-1].DictOIDs = append(c.Mappings[n-1].DictOIDs, m.Dict)
			continue
		}
		c.Mappings = append(c.Mappings, TSConfigMapping{TokenType: token, DictOIDs: []uint32{m.Dict}})
	}
	return out
})

// TSDicts returns all text search dictionaries of a database, the built-in ones first.
func (c *InMemory) TSDicts(dbOid uint32) []*UserTSDict {
	return slices.Concat(builtinTSDicts(), c.ListUserTSDictsForDBOid(dbOid))
}

// TSConfigs returns all text search configurations of a database, the built-in ones first.
func (c *InMemory) TSConfigs(dbOid uint32) []*UserTSConfig {
	return slices.Concat(builtinTSConfigs(), c.ListUserTSConfigs(dbOid))
}

func oidRowText(oid uint32) string { return strconv.FormatUint(uint64(oid), 10) }

// PGTSDictRowsForDBOid builds the rows of pg_ts_dict for a database.
func (c *InMemory) PGTSDictRowsForDBOid(dbOid uint32) (rows [][]string) {
	for _, d := range c.TSDicts(dbOid) {
		option := VirtualNull
		if d.InitOption != "" {
			option = d.InitOption
		}
		rows = append(rows, []string{oidRowText(d.OID), d.Name, oidRowText(d.NamespaceOID), oidRowText(d.Owner), oidRowText(d.Template), option})
	}
	return rows
}

// PGTSConfigRowsForDBOid builds the rows of pg_ts_config for a database.
func (c *InMemory) PGTSConfigRowsForDBOid(dbOid uint32) (rows [][]string) {
	for _, x := range c.TSConfigs(dbOid) {
		rows = append(rows, []string{oidRowText(x.OID), x.Name, oidRowText(x.NamespaceOID), oidRowText(x.Owner), oidRowText(x.Parser)})
	}
	return rows
}

func (c *InMemory) pgTSConfigMapRows(dbOid uint32) (rows [][]string) {
	for _, x := range c.TSConfigs(dbOid) {
		for _, m := range x.Mappings {
			token, ok := TSTokenTypeID(m.TokenType)
			if !ok {
				continue
			}
			for i, dict := range m.DictOIDs {
				rows = append(rows, []string{oidRowText(x.OID), strconv.Itoa(token), strconv.Itoa(i + 1), oidRowText(dict)})
			}
		}
	}
	return rows
}

func pgTSParserRows() (rows [][]string) {
	for _, p := range tsearch.Parsers() {
		rows = append(rows, []string{oidRowText(p.OID), p.Name, oidRowText(p.Nsp), oidRowText(p.Start), oidRowText(p.Token),
			oidRowText(p.End), oidRowText(p.Headline), oidRowText(p.LexType)})
	}
	return rows
}

func pgTSTemplateRows() (rows [][]string) {
	for _, t := range tsearch.Templates() {
		rows = append(rows, []string{oidRowText(t.OID), t.Name, oidRowText(t.Nsp), oidRowText(t.Init), oidRowText(t.Lexize)})
	}
	return rows
}

// TSTemplateName is the name of a template by its OID.
func TSTemplateName(oid uint32) string {
	name, _ := builtinTSTemplateNameForOID(oid)
	return name
}
