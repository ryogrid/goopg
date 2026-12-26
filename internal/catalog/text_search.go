package catalog

import (
	"cmp"
	"fmt"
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

// PGTSConfigMapRowsForDBOid builds the rows of pg_ts_config_map for a database.
func (c *InMemory) PGTSConfigMapRowsForDBOid(dbOid uint32) (rows [][]string) {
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

func (c *InMemory) TSDictByOID(oid, dbOid uint32) *UserTSDict {
	for _, d := range c.TSDicts(dbOid) {
		if d.OID == oid {
			return d
		}
	}
	return nil
}

func (c *InMemory) TSConfigByOID(oid, dbOid uint32) *UserTSConfig {
	for _, cfg := range c.TSConfigs(dbOid) {
		if cfg.OID == oid {
			return cfg
		}
	}
	return nil
}

// TSTemplateByOID and the next ones find a template or a parser. All of them are in
// pg_catalog, because goopg cannot load the C functions of another.
func TSTemplateByOID(oid uint32) (tsearch.TemplateRow, bool) {
	return findRow(tsearch.Templates(), func(t tsearch.TemplateRow) bool { return t.OID == oid })
}

func TSTemplateByName(name string) (tsearch.TemplateRow, bool) {
	return findRow(tsearch.Templates(), func(t tsearch.TemplateRow) bool { return t.Name == name })
}

func TSParserByName(name string) (tsearch.ParserRow, bool) {
	return findRow(tsearch.Parsers(), func(p tsearch.ParserRow) bool { return p.Name == name })
}

func TSParserByOID(oid uint32) (tsearch.ParserRow, bool) {
	return findRow(tsearch.Parsers(), func(p tsearch.ParserRow) bool { return p.OID == oid })
}

func findRow[T any](rows []T, is func(T) bool) (row T, found bool) {
	if i := slices.IndexFunc(rows, is); i >= 0 {
		return rows[i], true
	}
	return row, false
}

// DefaultTSParserOID is the only row of pg_ts_parser.
const DefaultTSParserOID = 3722

// CreateTSDict registers a dictionary under a new OID. It fails if the schema has one of
// that name.
func (c *InMemory) CreateTSDict(ud *UserTSDict, schema string, dbOid ...uint32) (uint32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	db, ns := resolveDBOid(dbOid), c.tsNamespaceLocked(schema, dbOid)
	if c.findTSDictLocked(ud.Name, ns, db) != nil {
		return 0, fmt.Errorf("text search dictionary %q already exists: %w", ud.Name, ErrRenameNameConflict)
	}
	ud.OID, ud.NamespaceOID, ud.DBOid = c.allocOIDLocked(), ns, db
	c.userTSDicts = append(c.userTSDicts, ud)
	return ud.OID, nil
}

// CreateTSConfig is CreateTSDict for a configuration.
func (c *InMemory) CreateTSConfig(uc *UserTSConfig, schema string, dbOid ...uint32) (uint32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	db, ns := resolveDBOid(dbOid), c.tsNamespaceLocked(schema, dbOid)
	if c.findTSConfigLocked(uc.Name, ns, db) != nil {
		return 0, fmt.Errorf("text search configuration %q already exists: %w", uc.Name, ErrRenameNameConflict)
	}
	uc.OID, uc.NamespaceOID, uc.DBOid = c.allocOIDLocked(), ns, db
	c.userTSConfigs = append(c.userTSConfigs, uc)
	return uc.OID, nil
}

func (c *InMemory) tsNamespaceLocked(schema string, dbOid []uint32) uint32 {
	return cmp.Or(c.schemaOIDInLocked(schema, dbOid), c.schemas["public"])
}

// LoadTSDict and LoadTSConfig register an object that was read from the catalog.
func (c *InMemory) LoadTSDict(ud *UserTSDict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userTSDicts = append(slices.DeleteFunc(c.userTSDicts, func(d *UserTSDict) bool { return d.OID == ud.OID && d.DBOid == ud.DBOid }), ud)
	c.nextOID = max(c.nextOID, ud.OID+1)
}

func (c *InMemory) LoadTSConfig(uc *UserTSConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userTSConfigs = append(slices.DeleteFunc(c.userTSConfigs, func(o *UserTSConfig) bool { return o.OID == uc.OID && o.DBOid == uc.DBOid }), uc)
	c.nextOID = max(c.nextOID, uc.OID+1)
}

func (c *InMemory) findTSDictLocked(name string, ns, db uint32) *UserTSDict {
	if ns == PGCatalogNamespaceOID {
		for _, d := range builtinTSDicts() {
			if d.Name == name {
				return d
			}
		}
		return nil
	}
	for _, d := range c.userTSDicts {
		if d.DBOid == db && d.NamespaceOID == ns && d.Name == name {
			return d
		}
	}
	return nil
}

func (c *InMemory) findTSConfigLocked(name string, ns, db uint32) *UserTSConfig {
	if ns == PGCatalogNamespaceOID {
		for _, cfg := range builtinTSConfigs() {
			if cfg.Name == name {
				return cfg
			}
		}
		return nil
	}
	for _, cfg := range c.userTSConfigs {
		if cfg.DBOid == db && cfg.NamespaceOID == ns && cfg.Name == name {
			return cfg
		}
	}
	return nil
}

// FindTSDict and FindTSConfig look in one schema.
func (c *InMemory) FindTSDict(name, schema string, dbOid ...uint32) *UserTSDict {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ns := c.schemaOIDInLocked(schema, dbOid)
	if ns == 0 {
		return nil
	}
	return c.findTSDictLocked(name, ns, resolveDBOid(dbOid))
}

func (c *InMemory) FindTSConfig(name, schema string, dbOid ...uint32) *UserTSConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ns := c.schemaOIDInLocked(schema, dbOid)
	if ns == 0 {
		return nil
	}
	return c.findTSConfigLocked(name, ns, resolveDBOid(dbOid))
}

// ChangeTSDict and ChangeTSConfig run change on an object under the lock, so that a
// rollback can undo it. They fail if another one has the new name.
func (c *InMemory) ChangeTSDict(d *UserTSDict, change func(*UserTSDict)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := *d
	change(&changed)
	if o := c.findTSDictLocked(changed.Name, changed.NamespaceOID, changed.DBOid); o != nil && o != d {
		return ErrRenameNameConflict
	}
	*d = changed
	return nil
}

func (c *InMemory) ChangeTSConfig(cfg *UserTSConfig, change func(*UserTSConfig)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := *cfg
	change(&changed)
	if o := c.findTSConfigLocked(changed.Name, changed.NamespaceOID, changed.DBOid); o != nil && o != cfg {
		return ErrRenameNameConflict
	}
	*cfg = changed
	return nil
}

func (c *InMemory) DropTSDict(name, schema string, dbOid ...uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.findTSDictLocked(name, c.schemaOIDInLocked(schema, dbOid), resolveDBOid(dbOid))
	i := slices.Index(c.userTSDicts, d)
	if i >= 0 {
		c.userTSDicts = append(c.userTSDicts[:i:i], c.userTSDicts[i+1:]...)
	}
	return i >= 0
}

func (c *InMemory) DropTSConfig(name, schema string, dbOid ...uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg := c.findTSConfigLocked(name, c.schemaOIDInLocked(schema, dbOid), resolveDBOid(dbOid))
	i := slices.Index(c.userTSConfigs, cfg)
	if i >= 0 {
		c.userTSConfigs = append(c.userTSConfigs[:i:i], c.userTSConfigs[i+1:]...)
	}
	return i >= 0
}

// ListUserTSDicts lists the dictionaries of all databases, the others those of one.
func (c *InMemory) ListUserTSDicts() []*UserTSDict {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.userTSDicts)
}

func (c *InMemory) ListUserTSDictsForDBOid(dbOid uint32) (out []*UserTSDict) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, d := range c.userTSDicts {
		if d.DBOid == dbOid {
			out = append(out, d)
		}
	}
	return out
}

func (c *InMemory) ListUserTSConfigs(dbOid ...uint32) (out []*UserTSConfig) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	db := resolveDBOid(dbOid)
	for _, cfg := range c.userTSConfigs {
		if cfg.DBOid == db {
			out = append(out, cfg)
		}
	}
	return out
}
