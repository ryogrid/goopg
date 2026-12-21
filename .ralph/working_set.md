# OWNER UPDATE 2026-12-21 17:40 JST — both escalations below are RESOLVED

- `:65433` HOLD RELEASED: evidence copied to tmp/evidence-65433-20261221-unclean/
  (verified 1344 entries / 7614175203 bytes); dead pid 1770104's postmaster.pid moved
  to data/postmaster.pid.stale-killed-20261220; in-place crash recovery (redo began at
  the 2026-12-20 05:37 checkpoint, the server was idle); `scripts/tpch-spotcheck.sh` PASS
  (Q12=2, Q13=35); all 8 tables sorted-md5 identical to tpch-golden-20261015. The server was killed with no log line at 2026-12-20 08:31:46, ~60 s after a
  manual loop interrupt. No OOM was logged, and the PG clusters started with it survived.
  Cause undetermined.
- M0110-0001a placed at banner item 0 (S2 owner placement 2026-12-21): commit the staged
  M0095-0004n2c first (run spotcheck + acceptance arm with it staged), then M0110-0001a.
- Disk had hit 100% (1.9 GB free): 1702 untracked sf025 plan-channel *.flow.log files (284 GB)
  pruned to the 10 newest; scripts/tpcds-sf025-regression.sh now prunes them every run.

# Working Set — loop end 2026-12-21 (S8 x2, re-verified: HOLD present, no exception row; every task needs internal/ code)

- ESCALATION (S8, owner action needed) — all remaining selectable work needs internal/ code,
  and the commit-msg hook refuses any internal/ commit without tpch-spotcheck +
  tpch-acceptance-arm PASS, both SKIP-BLOCKED by bench/tpch/runtime_goopg/data.HOLD
  (unclean shutdown 2026-12-21T00:17:06, stale pid 1770104). Unblock by EITHER the
  owner-only TPC-H reference recovery (release the HOLD) OR a .ralph/gate-exceptions.md row
  (banner item 0 says that file stays empty, so in practice: release the HOLD).
  Blocked: M0095-0004n2c (implemented+staged), n2d, n2e, n3, n4; M0095-0005c, h;
  M0110-0001a (S2, also needs banner placement) .. l; all 102 open M0150 tasks;
  M0131/M0134/M0135/M0136. Test-only work is exhausted (M0095-0004m..r, 0005a/b/d-g/i/j,
  0006 all landed today).
- ESCALATION (S2, owner placement needed): M0110-0001a — schema `public` is shared by
  every database. DROP SCHEMA public / ALTER SCHEMA public OWNER / COMMENT ON SCHEMA
  public in ONE database removes/changes it in ALL (probe: CREATE DATABASE d1; in d1
  DROP SCHEMA public → postgres and d2 have no `public`; CREATE TABLE public.x fails
  3F000; existing tables keep relnamespace 2200 with the namespace row gone; pg_dump
  fails "schema with OID 2200 does not exist"). Per S2 the owner places it in the banner.
- Task done this loop: none (2nd S8 report). Re-verified: data.HOLD still present, gate-exceptions
  empty, item-0 S2 batches all [x]/archived. Last landed: M0095-0006 7fd485039.
- Task pending: M0095-0004n2c (TOAST index relfilenode) — STAGED, HOLD-blocked. Staged: internal/catalog/catalog.go, internal/executor/operators_reindex.go,
  internal/executor/reindex_toast_index_test.go. Unstaged n2c doc edits: split design
  doc 0095-0004n-*.md ## 0004n2c, README phrase, inventory CSV create_index 607 +
  docs/test-port/*.md, ledger row, fix_plan n2c Progress note. Backup: tmp/m0095-0004n2c.patch.
- Foreign staged files (ci/logs/*, scripts/s9-census-due.sh) are NOT mine — commit by pathspec;
  set aside n2c doc hunks before any other fix_plan/docs commit, restore after.
- Next step: if data.HOLD is gone (or an exception row exists): spotcheck + acceptance arm
  with n2c staged (sf025 stamp PASS), commit n2c, then M0095-0004n2d. Else repeat the S8
  report (NOTHING_SELECTABLE) — do not stack more uncommitted engine code beside n2c.
- Prove recipe: tmp/b8/prove-goopg/bin (goopg + defaults.go temp GUC shim; includes n2c
  code), prove in tmp/b8/prove-* with PATH/LD_LIBRARY_PATH/PERL5LIB/PG_REGRESS/TESTDATADIR/
  TESTLOGDIR, with_icu=no. Throwaway probe servers: `goopg init` (not initdb), port 5533.
- Top-residual: n/a.
- Skip-rationale: items 0-9 open tasks — M0146-0014(channel),
  M0146-0042(below-item-10), M0146-0012b(below-item-10), M0146-0067(below-item-10),
  M0146-0175(below-item-10), M0146-0243(below-item-10), M0146-0007(below-item-10),
  M0146-0010a(owner-held), M0146-0035(owner-held), M0140-0007(owner-held),
  M0142-0005(owner-held), M0142-0008a-3/0008c-*(owner-parked).
- Gates run: none this loop (state verification only).
- In-flight: none.
