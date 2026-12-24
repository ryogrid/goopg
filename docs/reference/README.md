# goopg Reference Documentation

This directory contains reference documents explaining how goopg
components work and how PostgreSQL implements equivalent logic.
Each document follows a consistent template (Overview → goopg
Implementation → PostgreSQL Implementation → Key Differences →
Potential Optimisations).

| Doc ID | Title | Status |
|--------|-------|--------|
| REF-001 | AIO Subsystem | ✅ Done |
| REF-002 | B-Tree Index | ✅ Done |
| REF-003 | Buffer Pool | ✅ Done |
| REF-006 | EXPLAIN / ANALYZE | ✅ Done |
| REF-007 | Heap Storage & MVCC | ✅ Done |
| REF-008 | Lock Manager | ✅ Done |
| REF-009 | Logical Replication | ✅ Done |
| REF-010 | Parser & AST | ✅ Done |
| REF-011 | Planner & Optimiser | ✅ Done |
| REF-012 | PL/pgSQL Runtime | ✅ Done |
| REF-013 | Tuple Format & Codec | ✅ Done |
| REF-014 | UPSERT (ON CONFLICT) | ✅ Done |
| REF-015 | WAL Format & I/O | ✅ Done |
| REF-016 | WAL Buffer & Eviction | ✅ Done |
| REF-017 | WAL Redo / Crash Recovery | ✅ Done |
| REF-018 | Window Functions | ✅ Done |
| REF-021 | Protocol & Wire Format | ✅ Done |
| REF-022 | Session & Transaction Management | ✅ Done |
| REF-023 | Autovacuum | ✅ Done |

User guides:

- [Using `postgres_fdw`](postgres-fdw.md): access tables of another PostgreSQL or goopg server
- [Sharding with `postgres_fdw`](postgres-fdw-sharding.md): divide a table over several servers
- [Partitioned tables of older versions](partition-upgrade.md) and [tables, indexes and triggers of older versions](upgrade-notes-part-two.md): what to check and repair after an upgrade

Total: 23 planned, 23 completed (as of 2026-05-01).
