# M0149-0127 — SQL decoding keeps an open transaction

Status: done (2026-12-15). Logical decoding lost data (S2), not plan-parity work. No planner change.

## The defect

`pg_logical_slot_get_changes` and its family moved both `confirmed_flush_lsn` and `restart_lsn` to the end of what they read
(`Slots.AdvanceConfirmedFlushLSN`). Decoding restarts at `restart_lsn`. A transaction that was open during the call had its first records before that
point, so no later call saw it: once it committed, the next call returned nothing. Every other reader of the slot lost it too. PG 18.3 returns it.

## What goopg does now

`runSQLDecoding` tells the decoder where each record starts (`Decoder.SetRecordStart`) and advances the slot with
`Slots.AdvanceLogicalFeedback(slot, end, Decoder.SafeRestartLSN(end))`: `confirmed_flush_lsn` moves to the end, `restart_lsn` only to the first record
of the oldest transaction still open there (PG's `LogicalConfirmReceivedLocation` with the candidate from running transactions). The logical walsender
and `pg_replication_slot_advance` already did this. The open transaction is decoded again on the next call, and returned once it has committed;
what was already returned stays skipped (`confirmed_flush_lsn`).

## Test

`TestPort_SQLDecodingKeepsOpenTransaction`, with a PG 18.3 arm: a transaction stays open while another commits; the first call returns one insert,
the call after the commit returns the other, and nothing comes twice, also after a restart.
