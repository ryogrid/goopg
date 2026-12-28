package catalog

// DatabaseLocale is what pg_database says about the locale of a database.
type DatabaseLocale struct {
	Provider       byte // datlocprovider
	Collate, Ctype string
	Locale         string // datlocale, "" for NULL
}

// DefaultLocale is the locale of a database without a row in pg_database, as an embedded
// catalog has.
var DefaultLocale = DatabaseLocale{Provider: 'c', Collate: "C", Ctype: "C"}

// CharacterTypes is the built-in collation that has the character types of the database:
// "" stands for those of Unicode with a single character for each, as in C.UTF-8.
func (l DatabaseLocale) CharacterTypes() string {
	name := l.Ctype
	if l.Provider != 'c' {
		name = l.Locale
	}
	switch name {
	case "C", "POSIX":
		return "C"
	case "PG_UNICODE_FAST":
		return "pg_unicode_fast"
	}
	return ""
}

// SetDatabaseLocales sets what reads the locale of a database from pg_database.
func (c *InMemory) SetDatabaseLocales(read func(rowOid uint32) (DatabaseLocale, bool)) {
	c.databaseLocales.Store(&read)
}

// DatabaseLocale is the locale of a database, which never changes; ok is false if it has
// no row in pg_database.
func (c *InMemory) DatabaseLocale(dbOid uint32) (l DatabaseLocale, ok bool) {
	oid := PgDatabaseRowOid(NamespaceDBOid(dbOid))
	if known, ok := c.localeOfDatabase.Load(oid); ok {
		return known.(DatabaseLocale), true
	}
	if read := c.databaseLocales.Load(); read != nil {
		if l, ok = (*read)(oid); ok {
			c.localeOfDatabase.Store(oid, l)
			return l, true
		}
	}
	return DefaultLocale, false
}

// CurrentDBOid is the database of the session, for the planner.
func (c *SearchPathCatalog) CurrentDBOid() uint32 { return c.DBOid }
