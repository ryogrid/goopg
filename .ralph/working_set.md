# Working Set — loop end 2026-12-12 (M0146-0162 [x])

- Task: M0146-0162 done (banner item 0, privilege list). Nothing half-finished.
- Files: internal/postmaster/session_role.go (new), executor changeTableOwner /
  Context.ActingRole, initdb relowner reload, scripts/lib/tpch-private-clone.sh.
- Key symbols: Server.setRole / setSessionAuthorization / nonSuperuserRole,
  connTxState.actingRole, Context.ActingRole, ddlOp.changeTableOwner.
- Findings: an empty NonSuperuserRole means superuser; use ActingRole() to stamp
  an owner or grantor. checkCommentObjectOwner is not a safe owner-check model
  (it ignores inherited membership).
- Next step: M0149-0116 (any role can alter or drop any subscription), the next
  item-0 privilege task. M0146-0162a (no DDL owner checks, S2) is filed and waits
  for owner placement.
- Owner action open: M0146-0162c — the TPC-H reference tables need their owner
  set back to tpch before that cluster's pinned binary is upgraded.
- Guard note: a shell heredoc that mentions the attribute name "CREATEDB" and a
  reference port is denied as a client call; write such text with the file tools.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: units PASS; spotcheck PASS (Q12=2, Q13=35); acceptance arm PASS 24/24;
  sf025 PASS, 99/99 plans same; fire set PASS; testport without the regress suite:
  531 pass, 1 fail, fixed in its own commit (PgReceivewal020 compared a bool to "f").
- In-flight: none.
