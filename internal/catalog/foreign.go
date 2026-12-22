package catalog

import (
	"fmt"
	"sort"
	"strconv"
)

// Foreign-data wrappers, foreign servers and user mappings
// (pg_foreign_data_wrapper, pg_foreign_server, pg_user_mapping), and the
// lookups of foreign.c. All three catalogs are per-database.
//
// Entries are immutable: a change stores a new entry (Update*), so what a
// lookup returned stays as it was while another session alters the object. The
// undo journal reverses the change of the registry if the transaction aborts.
//
// Options are "name=value" elements, the text[] form of the catalogs. A server
// names its wrapper, and a mapping and a foreign table name their server; a
// rename rewrites these names under the same lock.

// ForeignDataWrapper is a pg_foreign_data_wrapper row. Owner 0 is the
// bootstrap superuser; HandlerOID and ValidatorOID are 0 when there is none.
type ForeignDataWrapper struct {
	Name         string
	OID          uint32
	Owner        uint32
	Options      []string
	HandlerOID   uint32
	ValidatorOID uint32
	DBOid        uint32
}

// ForeignServer is a pg_foreign_server row.
type ForeignServer struct {
	Name    string
	OID     uint32
	Owner   uint32 // 0 is the bootstrap superuser
	FdwName string
	Type    *string // nil is NULL
	Version *string
	Options []string
	DBOid   uint32
}

// UserMapping is a pg_user_mapping row. UserOID 0 is PUBLIC.
type UserMapping struct {
	OID     uint32
	UserOID uint32
	SrvName string
	Options []string
	DBOid   uint32
}

func fdwKey(dbOid uint32, name string) string {
	return strconv.FormatUint(uint64(dbOid), 10) + ":" + name
}

func foreignServerKey(dbOid uint32, name string) string { return fdwKey(dbOid, name) }

func userMappingKey(dbOid, userOID uint32, server string) string {
	return fmt.Sprintf("%d:%d:%s", dbOid, userOID, server)
}

// AddForeignDataWrapper registers a wrapper and assigns its OID. It returns
// the existing one and false if the database has a wrapper of that name.
func (c *InMemory) AddForeignDataWrapper(f ForeignDataWrapper) (*ForeignDataWrapper, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.addFdwLocked(f, false)
}

func (c *InMemory) addFdwLocked(f ForeignDataWrapper, replace bool) (*ForeignDataWrapper, bool) {
	if f.DBOid == 0 {
		f.DBOid = DefaultDBOid
	}
	key := fdwKey(f.DBOid, f.Name)
	if old, ok := c.fdws[key]; ok && !replace {
		return old, false
	}
	if c.fdws == nil {
		c.fdws = make(map[string]*ForeignDataWrapper)
	}
	f.OID = c.foreignOIDLocked(f.OID)
	c.fdws[key] = &f
	return &f, true
}

// foreignOIDLocked returns oid, or a new one for 0, and keeps the counter
// above it.
func (c *InMemory) foreignOIDLocked(oid uint32) uint32 {
	if oid == 0 {
		return c.allocOIDLocked()
	}
	c.advanceNextOIDLocked(oid)
	return oid
}

// AddForeignServer is AddForeignDataWrapper for a server.
func (c *InMemory) AddForeignServer(s ForeignServer) (*ForeignServer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.addServerLocked(s, false)
}

func (c *InMemory) addServerLocked(s ForeignServer, replace bool) (*ForeignServer, bool) {
	if s.DBOid == 0 {
		s.DBOid = DefaultDBOid
	}
	key := foreignServerKey(s.DBOid, s.Name)
	if old, ok := c.foreignServers[key]; ok && !replace {
		return old, false
	}
	if c.foreignServers == nil {
		c.foreignServers = make(map[string]*ForeignServer)
	}
	s.OID = c.foreignOIDLocked(s.OID)
	c.foreignServers[key] = &s
	return &s, true
}

// AddUserMapping is AddForeignDataWrapper for a user mapping.
func (c *InMemory) AddUserMapping(m UserMapping) (*UserMapping, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.addMappingLocked(m, false)
}

func (c *InMemory) addMappingLocked(m UserMapping, replace bool) (*UserMapping, bool) {
	if m.DBOid == 0 {
		m.DBOid = DefaultDBOid
	}
	key := userMappingKey(m.DBOid, m.UserOID, m.SrvName)
	if old, ok := c.userMappings[key]; ok && !replace {
		return old, false
	}
	if c.userMappings == nil {
		c.userMappings = make(map[string]*UserMapping)
	}
	m.OID = c.foreignOIDLocked(m.OID)
	c.userMappings[key] = &m
	return &m, true
}

// The *DuringRecovery functions register what the heap reload found.

func (c *InMemory) RegisterForeignDataWrapperDuringRecovery(f ForeignDataWrapper) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addFdwLocked(f, true)
}

func (c *InMemory) RegisterForeignServerDuringRecovery(s ForeignServer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addServerLocked(s, true)
}

func (c *InMemory) RegisterUserMappingDuringRecovery(m UserMapping) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addMappingLocked(m, true)
}

// RegisterForeignDataWrapper registers a wrapper, or returns the existing one
// with non-empty options replaced. DDL uses AddForeignDataWrapper.
func (c *InMemory) RegisterForeignDataWrapper(name string, options []string, dbOid ...uint32) *ForeignDataWrapper {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, added := c.addFdwLocked(ForeignDataWrapper{Name: name, Options: options, DBOid: resolveDBOid(dbOid)}, false)
	if added || len(options) == 0 {
		return f
	}
	n := *f
	n.Options = options
	f, _ = c.addFdwLocked(n, true)
	return f
}

// RegisterForeignServer is RegisterForeignDataWrapper for a server.
func (c *InMemory) RegisterForeignServer(name, fdwName, srvType, srvVersion string, options []string, dbOid ...uint32) *ForeignServer {
	c.mu.Lock()
	defer c.mu.Unlock()
	optional := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	s, added := c.addServerLocked(ForeignServer{Name: name, FdwName: fdwName, Type: optional(srvType),
		Version: optional(srvVersion), Options: options, DBOid: resolveDBOid(dbOid)}, false)
	if added {
		return s
	}
	n := *s
	if fdwName != "" {
		n.FdwName = fdwName
	}
	if srvType != "" {
		n.Type = &srvType
	}
	if srvVersion != "" {
		n.Version = &srvVersion
	}
	if len(options) > 0 {
		n.Options = options
	}
	s, _ = c.addServerLocked(n, true)
	return s
}

// RegisterUserMapping is RegisterForeignDataWrapper for a user mapping.
func (c *InMemory) RegisterUserMapping(userOID uint32, server string, options []string, dbOid ...uint32) *UserMapping {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, added := c.addMappingLocked(UserMapping{UserOID: userOID, SrvName: server, Options: options, DBOid: resolveDBOid(dbOid)}, false)
	if added || len(options) == 0 {
		return m
	}
	n := *m
	n.Options = options
	m, _ = c.addMappingLocked(n, true)
	return m
}

// UpdateForeignDataWrapper replaces the wrapper that has f's OID, whose name
// must not have changed. It returns nil if the wrapper is gone.
func (c *InMemory) UpdateForeignDataWrapper(f ForeignDataWrapper) *ForeignDataWrapper {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := fdwKey(f.DBOid, f.Name)
	if old, ok := c.fdws[key]; !ok || old.OID != f.OID {
		return nil
	}
	c.fdws[key] = &f
	return &f
}

// UpdateForeignServer is UpdateForeignDataWrapper for a server.
func (c *InMemory) UpdateForeignServer(s ForeignServer) *ForeignServer {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := foreignServerKey(s.DBOid, s.Name)
	if old, ok := c.foreignServers[key]; !ok || old.OID != s.OID {
		return nil
	}
	c.foreignServers[key] = &s
	return &s
}

// UpdateUserMapping is UpdateForeignDataWrapper for a user mapping.
func (c *InMemory) UpdateUserMapping(m UserMapping) *UserMapping {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := userMappingKey(m.DBOid, m.UserOID, m.SrvName)
	if old, ok := c.userMappings[key]; !ok || old.OID != m.OID {
		return nil
	}
	c.userMappings[key] = &m
	return &m
}

// RenameForeignDataWrapper renames f and the references of its servers. It
// returns nil when the new name is taken or f is gone.
func (c *InMemory) RenameForeignDataWrapper(f *ForeignDataWrapper, newName string) *ForeignDataWrapper {
	c.mu.Lock()
	defer c.mu.Unlock()
	old, ok := c.fdws[fdwKey(f.DBOid, f.Name)]
	if _, taken := c.fdws[fdwKey(f.DBOid, newName)]; taken || !ok || old.OID != f.OID {
		return nil
	}
	n := *old
	n.Name = newName
	delete(c.fdws, fdwKey(f.DBOid, f.Name))
	c.fdws[fdwKey(f.DBOid, newName)] = &n
	for key, s := range c.foreignServers {
		if s.DBOid == f.DBOid && s.FdwName == f.Name {
			ns := *s
			ns.FdwName = newName
			c.foreignServers[key] = &ns
		}
	}
	return &n
}

// RenameForeignServer renames s and the references of its user mappings and
// foreign tables. The catalogs refer to a server by OID, so only the server's
// own row changes. It returns nil when the new name is taken or s is gone.
func (c *InMemory) RenameForeignServer(s *ForeignServer, newName string) *ForeignServer {
	c.mu.Lock()
	defer c.mu.Unlock()
	old, ok := c.foreignServers[foreignServerKey(s.DBOid, s.Name)]
	if _, taken := c.foreignServers[foreignServerKey(s.DBOid, newName)]; taken || !ok || old.OID != s.OID {
		return nil
	}
	n := *old
	n.Name = newName
	delete(c.foreignServers, foreignServerKey(s.DBOid, s.Name))
	c.foreignServers[foreignServerKey(s.DBOid, newName)] = &n
	var mappings []UserMapping
	for key, m := range c.userMappings {
		if m.DBOid == s.DBOid && m.SrvName == s.Name {
			mappings = append(mappings, *m)
			delete(c.userMappings, key)
		}
	}
	for _, m := range mappings {
		m.SrvName = newName
		c.userMappings[userMappingKey(m.DBOid, m.UserOID, newName)] = &m
	}
	ns := c.ns(s.DBOid)
	for key, t := range ns.tables {
		if t.ForeignServerName == s.Name {
			c.noteTable(ns, key)
			t.ForeignServerName = newName
		}
	}
	return &n
}

func (c *InMemory) DropForeignDataWrapper(name string, dbOid ...uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return dropForeign(c.fdws, fdwKey(resolveDBOid(dbOid), name))
}

func (c *InMemory) DropForeignServer(name string, dbOid ...uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return dropForeign(c.foreignServers, foreignServerKey(resolveDBOid(dbOid), name))
}

func (c *InMemory) DropUserMapping(userOID uint32, server string, dbOid ...uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return dropForeign(c.userMappings, userMappingKey(resolveDBOid(dbOid), userOID, server))
}

func dropForeign[T any](m map[string]*T, key string) bool {
	_, ok := m[key]
	delete(m, key)
	return ok
}

// LookupForeignDataWrapper is GetForeignDataWrapperByName. dbOid is a
// namespace oid (NamespaceDBOid), here and below.
func (c *InMemory) LookupForeignDataWrapper(name string, dbOid ...uint32) (*ForeignDataWrapper, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	f, ok := c.fdws[fdwKey(resolveDBOid(dbOid), name)]
	return f, ok
}

// LookupForeignDataWrapperByOID is GetForeignDataWrapper; nil when missing.
func (c *InMemory) LookupForeignDataWrapperByOID(oid uint32) *ForeignDataWrapper {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, f := range c.fdws {
		if f.OID == oid {
			return f
		}
	}
	return nil
}

// LookupForeignServer is GetForeignServerByName.
func (c *InMemory) LookupForeignServer(name string, dbOid ...uint32) (*ForeignServer, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s, ok := c.foreignServers[foreignServerKey(resolveDBOid(dbOid), name)]
	return s, ok
}

// LookupForeignServerByOID is GetForeignServer; nil when missing.
func (c *InMemory) LookupForeignServerByOID(oid uint32) *ForeignServer {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, s := range c.foreignServers {
		if s.OID == oid {
			return s
		}
	}
	return nil
}

// LookupUserMapping is the exact lookup of USERMAPPINGUSERSERVER;
// GetUserMapping has the PUBLIC fallback.
func (c *InMemory) LookupUserMapping(userOID uint32, server string, dbOid ...uint32) (*UserMapping, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.userMappings[userMappingKey(resolveDBOid(dbOid), userOID, server)]
	return m, ok
}

// ForeignDataWrapperOID is get_foreign_data_wrapper_oid, 0 when missing.
func (c *InMemory) ForeignDataWrapperOID(name string, dbOid ...uint32) uint32 {
	if f, ok := c.LookupForeignDataWrapper(name, dbOid...); ok {
		return f.OID
	}
	return 0
}

// ForeignServerOID is get_foreign_server_oid, 0 when missing.
func (c *InMemory) ForeignServerOID(name string, dbOid ...uint32) uint32 {
	if s, ok := c.LookupForeignServer(name, dbOid...); ok {
		return s.OID
	}
	return 0
}

// ListForeignDataWrappers returns a database's wrappers by name.
func (c *InMemory) ListForeignDataWrappers(dbOid ...uint32) []*ForeignDataWrapper {
	db := resolveDBOid(dbOid)
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []*ForeignDataWrapper
	for _, f := range c.fdws {
		if f.DBOid == db {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ListForeignServers returns a database's servers by name.
func (c *InMemory) ListForeignServers(dbOid ...uint32) []*ForeignServer {
	db := resolveDBOid(dbOid)
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []*ForeignServer
	for _, s := range c.foreignServers {
		if s.DBOid == db {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ListUserMappings returns a database's user mappings by server and OID.
func (c *InMemory) ListUserMappings(dbOid ...uint32) []*UserMapping {
	db := resolveDBOid(dbOid)
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []*UserMapping
	for _, m := range c.userMappings {
		if m.DBOid == db {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SrvName != out[j].SrvName {
			return out[i].SrvName < out[j].SrvName
		}
		return out[i].OID < out[j].OID
	})
	return out
}

// ListForeignTables returns the foreign tables of a server by OID.
func (c *InMemory) ListForeignTables(server string, dbOid ...uint32) []*Table {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []*Table
	for _, t := range c.ns(resolveDBOid(dbOid)).tables {
		if t.ForeignServerName == server {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OID < out[j].OID })
	return out
}

// MappingUserName is foreign.h's macro of the same name.
func (c *InMemory) MappingUserName(userOID uint32) string {
	if userOID == 0 {
		return "public"
	}
	return c.RoleNameForOID(userOID)
}

func foreignOIDText(oid uint32) string { return strconv.FormatUint(uint64(oid), 10) }

func foreignOwner(owner uint32) uint32 {
	if owner == 0 {
		return BootstrapSuperuserOID
	}
	return owner
}

// PGForeignDataWrapperRowsForDBOid builds pg_foreign_data_wrapper; "" is NULL.
func (c *InMemory) PGForeignDataWrapperRowsForDBOid(dbOid uint32) [][]string {
	var out [][]string
	for _, f := range c.ListForeignDataWrappers(NamespaceDBOid(dbOid)) {
		owner := foreignOwner(f.Owner)
		out = append(out, []string{foreignOIDText(f.OID), f.Name, foreignOIDText(owner), foreignOIDText(f.HandlerOID), foreignOIDText(f.ValidatorOID),
			c.ForeignDataWrapperACLText(f.OID, c.RoleNameForOID(owner)), optionsArrayLiteral(f.Options)})
	}
	return out
}

// PGForeignServerRowsForDBOid builds pg_foreign_server; "" is NULL.
func (c *InMemory) PGForeignServerRowsForDBOid(dbOid uint32) [][]string {
	var out [][]string
	text := func(v *string) string {
		if v == nil {
			return VirtualNull
		}
		return *v
	}
	for _, s := range c.ListForeignServers(dbOid) {
		owner := foreignOwner(s.Owner)
		out = append(out, []string{foreignOIDText(s.OID), s.Name, foreignOIDText(owner), foreignOIDText(c.ForeignDataWrapperOID(s.FdwName, s.DBOid)),
			text(s.Type), text(s.Version), c.ForeignServerACLText(s.OID, c.RoleNameForOID(owner)), optionsArrayLiteral(s.Options)})
	}
	return out
}

// PGForeignTableRowsForDBOid builds pg_foreign_table.
func (c *InMemory) PGForeignTableRowsForDBOid(dbOid uint32) [][]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var tables []*Table
	for _, t := range c.ns(dbOid).tables {
		if t.ForeignServerName != "" {
			tables = append(tables, t)
		}
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].OID < tables[j].OID })
	var out [][]string
	for _, t := range tables {
		var srvOID uint32
		if s, ok := c.foreignServers[foreignServerKey(dbOid, t.ForeignServerName)]; ok {
			srvOID = s.OID
		}
		out = append(out, []string{foreignOIDText(t.OID), foreignOIDText(srvOID), optionsArrayLiteral(t.ForeignOptions)})
	}
	return out
}

// PGUserMappingsRowsForDBOid builds the pg_user_mappings rows of dbOid's
// database. The mapping options hold remote passwords, so umoptions is NULL
// except where showOptions says the current role may see it; a caller that
// knows no role passes nil and gets none.
func (c *InMemory) PGUserMappingsRowsForDBOid(dbOid uint32, showOptions func(umuser uint32, srv *ForeignServer) bool) [][]string {
	var out [][]string
	for _, m := range c.ListUserMappings(dbOid) {
		srv, ok := c.LookupForeignServer(m.SrvName, dbOid)
		if !ok {
			continue // the view joins pg_foreign_server
		}
		options := ""
		if showOptions != nil && showOptions(m.UserOID, srv) {
			options = optionsArrayLiteral(m.Options)
		}
		out = append(out, []string{foreignOIDText(m.OID), foreignOIDText(srv.OID), srv.Name, foreignOIDText(m.UserOID),
			c.MappingUserName(m.UserOID), options})
	}
	return out
}

// PGUserMappingRowsForDBOid builds the rows of pg_user_mapping itself, which
// only superusers may read (isPublicRevokedCatalog).
func (c *InMemory) PGUserMappingRowsForDBOid(dbOid uint32) [][]string {
	dbOid = NamespaceDBOid(dbOid)
	var out [][]string
	for _, m := range c.ListUserMappings(dbOid) {
		out = append(out, []string{foreignOIDText(m.OID), foreignOIDText(m.UserOID), foreignOIDText(c.ForeignServerOID(m.SrvName, dbOid)),
			optionsArrayLiteral(m.Options)})
	}
	return out
}

// HasForeignServers reports whether any foreign server exists: without one no
// statement can read a foreign table.
func (c *InMemory) HasForeignServers() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.foreignServers) > 0
}
