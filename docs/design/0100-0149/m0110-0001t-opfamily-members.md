# M0110-0001t — operator family members as PG files them

Status: done 2027-01-03. Found by `002_pg_dump.pl` ("should dump ALTER
OPERATOR FAMILY dump\_test.op\_family USING btree", "should dump CREATE
OPERATOR CLASS dump\_test.op\_class\_custom").

## What PostgreSQL does

- `CREATE OPERATOR CLASS` / `ALTER OPERATOR FAMILY ... ADD` look a support
  function up like any function (`LookupFuncWithArgs`), built-ins included.
- `assignProcTypes` (opclasscmds.c) gives a member its types: a btree
  comparison (1) or in\_range (3) function and a hash function (1, 2) take
  them from the function's arguments; every other one takes the class's
  input type ("the default rule"), and ALTER OPERATOR FAMILY without types
  fails with "associated data types must be specified for index support
  function".
- `btadjustmembers` / `hashadjustmembers` decide whether a member is tied to
  an operator class (INTERNAL dependency) or is a loose family member (AUTO
  dependency on the family): optional support functions and cross-type
  members are always loose; another member goes to the family's class for
  its type, or is loose when there is none. pg\_dump lists a class's own
  members under `CREATE OPERATOR CLASS` and the loose ones in the family's
  `ALTER OPERATOR FAMILY ... ADD`.
- `get_opfamily_proc(opcfamily, opcintype, opcintype, n)` finds a support
  function by family and type, whichever way it is attached.
- `RangeCreate` records a range type's dependencies on its subtype operator
  class and collation; pg\_dump orders the class first.

## What goopg did

- Only a hand-curated set of built-in functions resolved; `btint8sortsupport`
  and `btequalimage` were silently skipped.
- Every member of a CREATE OPERATOR CLASS was tied to the class.
- A support function's default types were the function's first argument.
- The range type had no dependency on its operator class.

## What goopg does now

- `builtinOpClassFunction` finds any pg\_catalog function by name and,
  when given, argument types (`catalog.BuiltinProcOIDsByName`,
  `BuiltinProcArgTypeNames`); the curated set remains a fallback.
- `resolveOpClassFunction` follows assignProcTypes' type rules for btree and
  hash; `adjustMemberClass` is btadjustmembers / hashadjustmembers, applied
  when a member is registered, so the in-memory class, the heap INTERNAL
  row and the reload (which takes the class from that row) agree.
- `LookupOpClassSupportProcOID` is get\_opfamily\_proc (family and type), so
  hash partitioning and amcheck find loose support functions.
- `typeDependRows` adds the range's opclass and collation dependencies.

## Still different

- goopg does not check support-function numbers and signatures
  (assignProcTypes' errors), nor "appears more than once".
- ALTER OPERATOR FAMILY on a built-in family cannot find its built-in
  classes (opclass\_for\_family\_datatype only sees user classes).
- pg\_depend shows member dependencies on pinned built-in functions and
  operators, which PG does not record.

Tests: `TestPort_OpFamilyDump`, `TestCreateOperatorClassMembersResolveBuiltinOperators`.
