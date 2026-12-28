package parser

import "fmt"

// Statement nodes of foreign data DDL (parsenodes.h CreateFdwStmt ..
// ImportForeignSchemaStmt). CREATE FOREIGN TABLE is a CreateTableStmt whose
// ForeignServer is set, and ALTER FOREIGN TABLE an AlterTableStmt with Foreign.

// RoleSpecKind is parsenodes.h RoleSpecType.
type RoleSpecKind int

const (
	RoleSpecName RoleSpecKind = iota // Name holds the role
	RoleSpecCurrentRole
	RoleSpecCurrentUser
	RoleSpecSessionUser
	RoleSpecPublic
)

// RoleSpec names a role, or one of the keywords that stand for one.
type RoleSpec struct {
	Kind RoleSpecKind
	Name string
}

// FDWFuncOption is one HANDLER / VALIDATOR clause; Func is nil for its NO form.
type FDWFuncOption struct {
	Name string // "handler" or "validator"
	Func *ObjectName
	Pos  int
}

type CreateFdwStmt struct {
	pos         int
	Name        string
	FuncOptions []FDWFuncOption
	Options     []FDWOptionChange
}

// AlterFdwStmt is AlterFdwStmt, or the RenameStmt / AlterOwnerStmt of a
// wrapper when RenameTo / OwnerTo is set.
type AlterFdwStmt struct {
	pos         int
	Name        string
	FuncOptions []FDWFuncOption
	Options     []FDWOptionChange
	RenameTo    string
	OwnerTo     *RoleSpec
}

type CreateForeignServerStmt struct {
	pos         int
	IfNotExists bool
	Name        string
	Type        *string // nil: not given
	Version     *string
	FdwName     string
	Options     []FDWOptionChange
}

// AlterForeignServerStmt is AlterForeignServerStmt, or the RenameStmt /
// AlterOwnerStmt of a server when RenameTo / OwnerTo is set.
type AlterForeignServerStmt struct {
	pos        int
	Name       string
	HasVersion bool
	Version    *string // nil with HasVersion: VERSION NULL
	Options    []FDWOptionChange
	RenameTo   string
	OwnerTo    *RoleSpec
}

type CreateUserMappingStmt struct {
	pos         int
	IfNotExists bool
	User        RoleSpec
	Server      string
	Options     []FDWOptionChange
}

type AlterUserMappingStmt struct {
	pos     int
	User    RoleSpec
	Server  string
	Options []FDWOptionChange
}

type DropUserMappingStmt struct {
	pos      int
	IfExists bool
	User     RoleSpec
	Server   string
}

// ImportForeignSchemaType is parsenodes.h ImportForeignSchemaType.
type ImportForeignSchemaType int

const (
	ImportAll ImportForeignSchemaType = iota
	ImportLimitTo
	ImportExcept
)

type ImportForeignSchemaStmt struct {
	pos          int
	Server       string
	RemoteSchema string
	LocalSchema  string
	ListType     ImportForeignSchemaType
	Tables       []ObjectName // of LIMIT TO or EXCEPT
	Options      []FDWOptionChange
}

func (s *CreateFdwStmt) Pos() int           { return s.pos }
func (s *AlterFdwStmt) Pos() int            { return s.pos }
func (s *CreateForeignServerStmt) Pos() int { return s.pos }
func (s *AlterForeignServerStmt) Pos() int  { return s.pos }
func (s *CreateUserMappingStmt) Pos() int   { return s.pos }
func (s *AlterUserMappingStmt) Pos() int    { return s.pos }
func (s *DropUserMappingStmt) Pos() int     { return s.pos }
func (s *ImportForeignSchemaStmt) Pos() int { return s.pos }

func (s *CreateFdwStmt) stmtNode()           {}
func (s *AlterFdwStmt) stmtNode()            {}
func (s *CreateForeignServerStmt) stmtNode() {}
func (s *AlterForeignServerStmt) stmtNode()  {}
func (s *CreateUserMappingStmt) stmtNode()   {}
func (s *AlterUserMappingStmt) stmtNode()    {}
func (s *DropUserMappingStmt) stmtNode()     {}
func (s *ImportForeignSchemaStmt) stmtNode() {}

type importQual struct {
	listType ImportForeignSchemaType
	tables   []ObjectName
}

// roleSpecFromName is gram.y's RoleSpec: NonReservedWord.
func roleSpecFromName(yylex yyLexer, name string, pos int) RoleSpec {
	switch name {
	case "public":
		return RoleSpec{Kind: RoleSpecPublic}
	case "none":
		raiseErr(yylex, &SyntaxError{Pos: pos, Raw: true, Code: "42939",
			Message: fmt.Sprintf("role name \"%s\" is reserved", name)})
	}
	return RoleSpec{Name: name}
}

// newAlterTable starts an ALTER [FOREIGN] TABLE statement.
func newAlterTable(foreign bool, name ObjectName) *AlterTableStmt {
	st := NewAlterTableStmt(0, name)
	if foreign {
		st.Foreign, st.TagOverride = true, "ALTER FOREIGN TABLE"
	}
	return st
}

// partitionOfTail is the ct_tail_item of `PARTITION OF parent [(elems)] bound`.
func partitionOfTail(parent ObjectName, b *partBound, elems []*tableElem) *ctTail {
	return &ctTail{
		partOf: parent, partOfElems: elems,
		fromVals: b.from, toVals: b.to, inVals: b.inVals, bDefault: b.isDefault,
		modulus: b.modulus, remainder: b.remainder, isHash: b.isHash, boundPos: b.boundPos,
	}
}

func (ct *CreateTableStmt) setPartitionOf(yylex yyLexer, t *ctTail) {
	ct.PartitionOf = NewPartitionOfClause(t.partOf, t.fromVals, t.toVals, t.inVals, t.bDefault)
	SetPartitionOfHashBound(ct.PartitionOf, t.modulus, t.remainder, t.isHash, t.boundPos)
	ct.applyPartitionElements(yylex, t.partOfElems)
}
