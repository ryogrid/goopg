package executor

import (
	"github.com/goopg/goopg/internal/parser"
)

// Command tags (CreateCommandTag, tcop/utility.c) of DDL and utility
// statements. They name a statement in CommandComplete and in the
// read-only checks (PreventCommandIfReadOnly / PreventCommandDuringRecovery,
// xact_read_only.go). Moved here from internal/postmaster so the executor
// can name the statement it refuses. M0149-0009a.

func DDLCommandTag(stmt parser.Stmt) string {
	switch v := stmt.(type) {
	case *parser.CreateTableStmt:
		// CREATE TABLE AS … WITH NO DATA (the populating form reports
		// SELECT <n> through DDLProcessed before ddlTag is consulted).
		if v.SelectSource != nil {
			return "CREATE TABLE AS"
		}
		if v.ForeignServer != "" {
			return "CREATE FOREIGN TABLE"
		}
		return "CREATE TABLE"
	case *parser.CreateIndexStmt:
		return "CREATE INDEX"
	case *parser.DropTableStmt:
		return "DROP TABLE"
	case *parser.DropIndexStmt:
		return "DROP INDEX"
	case *parser.CreateViewStmt:
		return "CREATE VIEW"
	case *parser.DropViewStmt:
		return "DROP VIEW"
	case *parser.TruncateStmt:
		return "TRUNCATE TABLE"
	case *parser.AlterTableStmt:
		if v.TagOverride != "" {
			return v.TagOverride
		}
		return "ALTER TABLE"
	case *parser.CreateTypeStmt:
		return "CREATE TYPE"
	case *parser.AlterTypeStmt:
		return "ALTER TYPE"
	case *parser.DropTypeStmt:
		return "DROP TYPE"
	case *parser.CreateDomainStmt:
		return "CREATE DOMAIN"
	case *parser.DropDomainStmt:
		return "DROP DOMAIN"
	case *parser.AlterDomainStmt:
		return "ALTER DOMAIN"
	case *parser.CreateExtensionStmt:
		return "CREATE EXTENSION"
	case *parser.AlterExtensionStmt, *parser.AlterExtensionSchemaStmt, *parser.AlterExtensionContentsStmt:
		return "ALTER EXTENSION"
	case *parser.LoadStmt:
		return "LOAD"
	case *parser.CreateCollationStmt:
		return "CREATE COLLATION"
	case *parser.AlterOpClassStmt:
		if stmt.(*parser.AlterOpClassStmt).Kind == "operator class" {
			return "ALTER OPERATOR CLASS"
		}
		return "ALTER OPERATOR FAMILY"
	case *parser.AlterCollationStmt:
		return "ALTER COLLATION"
	case *parser.AlterConversionStmt:
		return "ALTER CONVERSION"
	case *parser.AlterTSConfigStmt:
		return "ALTER TEXT SEARCH CONFIGURATION"
	case *parser.AlterTSDictStmt:
		return "ALTER TEXT SEARCH DICTIONARY"
	case *parser.CreateAggregateStmt:
		return "CREATE AGGREGATE"
	case *parser.AlterAggregateRenameStmt, *parser.AlterAggregateOwnerStmt:
		return "ALTER AGGREGATE"
	case *parser.CreateTablespaceStmt:
		return "CREATE TABLESPACE"
	case *parser.DropTablespaceStmt:
		return "DROP TABLESPACE"
	case *parser.AlterTablespaceStmt:
		return "ALTER TABLESPACE"
	case *parser.CreateStatisticsStmt:
		return "CREATE STATISTICS"
	case *parser.AlterStatisticsStmt:
		return "ALTER STATISTICS"
	case *parser.AlterSchemaStmt:
		return "ALTER SCHEMA"
	case *parser.AlterLargeObjectOwnerStmt:
		return "ALTER LARGE OBJECT"
	case *parser.AlterOpFamilyAddStmt, *parser.AlterOpFamilyDropStmt:
		return "ALTER OPERATOR FAMILY"
	case *parser.CreateOpClassStmt:
		return "CREATE OPERATOR CLASS"
	case *parser.RoleStmt:
		if stmt.(*parser.RoleStmt).Alter {
			return "ALTER ROLE"
		}
		return "CREATE ROLE"
	case *parser.AlterDefaultPrivilegesStmt:
		return "ALTER DEFAULT PRIVILEGES"
	}
	// CompatNoopStmt carries its own tag. M0097-0016.
	if ns, ok := stmt.(*parser.CompatNoopStmt); ok && ns.Tag != "" {
		return ns.Tag
	}
	if _, ok := stmt.(*parser.CommentOnStmt); ok {
		return "COMMENT"
	}
	if dc, ok := stmt.(*parser.DropCompatStmt); ok {
		if tag, ok := dropCompatTags[dc.ObjType]; ok {
			return tag
		}
	}
	if tag, ok := StmtCommandTag(stmt); ok {
		return tag
	}
	return "OK"
}

func UtilityCommandTag(stmt parser.Stmt) string {
	switch stmt.(type) {
	case *parser.VacuumStmt:
		return "VACUUM"
	case *parser.AnalyzeStmt:
		return "ANALYZE"
	case *parser.ShowStmt:
		return "SHOW"
	case *parser.SetStmt:
		return "SET"
	case *parser.SetConstraintsStmt:
		return "SET CONSTRAINTS"
	case *parser.SetTransactionStmt:
		// cmdtaglist.h: SET TRANSACTION completes as SET (a
		// VariableSetStmt of kind VAR_SET_MULTI). M0149-0009a.
		return "SET"
	case *parser.ResetStmt:
		return "RESET"
	case *parser.AlterSystemStmt:
		return "ALTER SYSTEM"
	case *parser.DiscardStmt:
		// cmdtaglist.h tags each target: DISCARD ALL / PLANS / SEQUENCES /
		// TEMP (TEMPORARY is parsed as TEMP).
		if v, ok := stmt.(*parser.DiscardStmt); ok && v.Mode != "" {
			return "DISCARD " + v.Mode
		}
		return "DISCARD"
	}
	if tag, ok := StmtCommandTag(stmt); ok {
		return tag
	}
	return "OK"
}

// StmtCommandTag is the CommandComplete tag of statement kinds that reach the
// generic DDL/utility dispatch without an arm of their own in ddlTag or
// UtilityCommandTag — before it every one of them completed with the placeholder
// "OK", which no PostgreSQL client ever sees. Tags are
// ./postgres/src/include/tcop/cmdtaglist.h's.
func StmtCommandTag(stmt parser.Stmt) (string, bool) {
	switch v := stmt.(type) {
	case *parser.CreateFunctionStmt:
		return "CREATE FUNCTION", true
	case *parser.CreateProcedureStmt:
		return "CREATE PROCEDURE", true
	case *parser.AlterFunctionStmt:
		switch {
		case v.IsRoutine:
			return "ALTER ROUTINE", true
		case v.IsProcedure:
			return "ALTER PROCEDURE", true
		}
		return "ALTER FUNCTION", true
	case *parser.DropFunctionStmt:
		return "DROP FUNCTION", true
	case *parser.DropProcedureStmt:
		if v.ObjKind == "routine" {
			return "DROP ROUTINE", true
		}
		return "DROP PROCEDURE", true
	case *parser.CreateTriggerStmt:
		return "CREATE TRIGGER", true
	case *parser.AlterTriggerRenameStmt:
		return "ALTER TRIGGER", true
	case *parser.DropTriggerStmt:
		return "DROP TRIGGER", true
	case *parser.CreateEventTriggerStmt:
		return "CREATE EVENT TRIGGER", true
	case *parser.AlterEventTriggerStmt:
		return "ALTER EVENT TRIGGER", true
	case *parser.CreateSequenceStmt:
		return "CREATE SEQUENCE", true
	case *parser.AlterSequenceStmt:
		return "ALTER SEQUENCE", true
	case *parser.CreateRuleStmt:
		return "CREATE RULE", true
	case *parser.AlterRuleRenameStmt:
		return "ALTER RULE", true
	case *parser.DropRuleStmt:
		return "DROP RULE", true
	case *parser.CreatePolicyStmt:
		return "CREATE POLICY", true
	case *parser.DropPolicyStmt:
		return "DROP POLICY", true
	case *parser.DropOwnedStmt:
		return "DROP OWNED", true
	case *parser.CreateMatViewStmt:
		// WITH NO DATA; a populating one reports SELECT <n> via
		// DDLProcessed before ddlTag is consulted.
		return "CREATE MATERIALIZED VIEW", true
	case *parser.RefreshMatViewStmt:
		return "REFRESH MATERIALIZED VIEW", true
	case *parser.CreatePublicationStmt:
		return "CREATE PUBLICATION", true
	case *parser.AlterPublicationOwnerStmt, *parser.AlterPublicationRenameStmt, *parser.AlterPublicationTablesStmt, *parser.AlterPublicationOptionsStmt:
		return "ALTER PUBLICATION", true
	case *parser.DropPublicationStmt:
		return "DROP PUBLICATION", true
	case *parser.CreateSubscriptionStmt:
		return "CREATE SUBSCRIPTION", true
	case *parser.AlterSubscriptionOwnerStmt, *parser.AlterSubscriptionEnableStmt, *parser.AlterSubscriptionConnectionStmt, *parser.AlterSubscriptionRenameStmt, *parser.AlterSubscriptionSkipStmt, *parser.AlterSubscriptionSetStmt, *parser.AlterSubscriptionPublicationsStmt:
		return "ALTER SUBSCRIPTION", true
	case *parser.DropSubscriptionStmt:
		return "DROP SUBSCRIPTION", true
	case *parser.CreateAccessMethodStmt:
		return "CREATE ACCESS METHOD", true
	case *parser.CreateLanguageStmt:
		return "CREATE LANGUAGE", true
	case *parser.AlterOperatorSetStmt:
		return "ALTER OPERATOR", true
	case *parser.DoStmt:
		return "DO", true
	case *parser.ReindexStmt:
		return "REINDEX", true
	case *parser.ClusterStmt:
		return "CLUSTER", true
	case *parser.LockTableStmt:
		return "LOCK TABLE", true
	case *parser.CreateFdwStmt:
		return "CREATE FOREIGN DATA WRAPPER", true
	case *parser.AlterFdwStmt:
		return "ALTER FOREIGN DATA WRAPPER", true
	case *parser.CreateForeignServerStmt:
		return "CREATE SERVER", true
	case *parser.AlterForeignServerStmt:
		return "ALTER SERVER", true
	case *parser.CreateUserMappingStmt:
		return "CREATE USER MAPPING", true
	case *parser.AlterUserMappingStmt:
		return "ALTER USER MAPPING", true
	case *parser.DropUserMappingStmt:
		return "DROP USER MAPPING", true
	case *parser.ImportForeignSchemaStmt:
		return "IMPORT FOREIGN SCHEMA", true
	}
	return "", false
}

// dropCompatTags maps a DropCompatStmt's ObjType (see parser.DropCompatStmt)
// to PostgreSQL's real CommandComplete tag
// (postgres/src/include/tcop/cmdtaglist.h). DROP ROLE/USER/GROUP all parse
// into the same DropRoleStmt node in real PG and share the CMDTAG_DROP_ROLE
// tag regardless of the surface keyword used (utility.c CreateCommandTag),
// so "group"/"role"/"user" all map to "DROP ROLE" here too.
var dropCompatTags = map[string]string{
	"database":                  "DROP DATABASE",
	"foreign table":             "DROP FOREIGN TABLE",
	"foreign-data wrapper":      "DROP FOREIGN DATA WRAPPER",
	"user mapping":              "DROP USER MAPPING",
	"aggregate":                 "DROP AGGREGATE",
	"operator class":            "DROP OPERATOR CLASS",
	"operator family":           "DROP OPERATOR FAMILY",
	"operator":                  "DROP OPERATOR",
	"text search dictionary":    "DROP TEXT SEARCH DICTIONARY",
	"text search parser":        "DROP TEXT SEARCH PARSER",
	"text search template":      "DROP TEXT SEARCH TEMPLATE",
	"text search configuration": "DROP TEXT SEARCH CONFIGURATION",
	"cast":                      "DROP CAST",
	"transform":                 "DROP TRANSFORM",
	"sequence":                  "DROP SEQUENCE",
	"schema":                    "DROP SCHEMA",
	"collation":                 "DROP COLLATION",
	"materialized view":         "DROP MATERIALIZED VIEW",
	"extension":                 "DROP EXTENSION",
	"server":                    "DROP SERVER",
	"language":                  "DROP LANGUAGE",
	"access method":             "DROP ACCESS METHOD",
	"event trigger":             "DROP EVENT TRIGGER",
	"group":                     "DROP ROLE",
	"role":                      "DROP ROLE",
	"user":                      "DROP ROLE",
	"conversion":                "DROP CONVERSION",
}
