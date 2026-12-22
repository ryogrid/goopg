# Time zone arguments on timestamps (M0149-0001h1a75)

Status: done 2026-12-15.

## Problem

Several functions that take a time zone gave wrong results on timestamps, compared
with PostgreSQL 18.3:

- `timezone()`, which `AT TIME ZONE` and `AT LOCAL` call, treated every input as a
  `timetz`. `'2020-07-01 00:00+00'::timestamptz AT TIME ZONE 'Asia/Tokyo'` returned
  `1970-01-01 09:00:00` because the date was dropped. `AT LOCAL` assumed the
  session zone was UTC.
- `date_trunc(unit, timestamptz, zone)` ignored the zone. The two-argument form
  truncated in UTC, not the session zone, and its result had no type, so psql
  showed it as text.
- `make_timestamptz` ignored both the zone argument and the session zone.
- `timestamptz::date` and `date(timestamptz)` took the date in UTC, not in the
  session zone.
- The planner typed `now()`, `current_timestamp`, `statement_timestamp()` and
  `transaction_timestamp()` as `timestamp`. `now() AT TIME ZONE 'UTC'` therefore
  converted in the wrong direction, and `now()` was sent to clients as a UTC wall
  clock with no offset.
- The parser rewrote `AT TIME ZONE INTERVAL '-03:00'` to the string `'-03:00'`.
  That reverses the sign: a string zone is a POSIX spec, where `-03:00` means
  three hours east.

## PostgreSQL behaviour (the reference)

`postgres/src/backend/utils/adt/timestamp.c`, `date.c`, `datetime.c`:

| function | input → result | what it does |
|---|---|---|
| `timestamptz_zone` / `timestamptz_izone` | timestamptz → timestamp | the wall clock of the instant in the zone |
| `timestamp_zone` / `timestamp_izone` | timestamp → timestamptz | the instant a wall clock in the zone stands for |
| `timetz_zone` / `timetz_izone` | timetz → timetz | the same moment with the zone's offset; the offset of a named zone is the one in force at transaction start |
| `timestamptz_trunc[_zone]` | timestamptz → timestamptz | truncates the wall clock in the session or given zone. Units of a day or more look the offset up again; smaller units keep the offset |
| `make_timestamptz[_at_timezone]` | fields → timestamptz | reads the fields as a wall clock in the session or given zone (`parse_sane_timezone`) |
| `timestamptz_date` | timestamptz → date | the date in the session zone |

`DecodeTimezoneName` tries three things in order:

1. the timezone abbreviation set: a fixed abbreviation gives an offset; a dynamic
   one gives a zone, and its meaning at the time in question is used
   (`DetermineTimeZoneAbbrevOffset[TS]`);
2. a zone name;
3. a POSIX spec.

`parse_sane_timezone` tries a numeric zone (`DecodeTimezone`) first and rejects a
zone that starts with a digit.

Function resolution sends a `date` or an untyped literal to the `timestamptz`
form, and a `time` to the `timetz` form.

## Changes

- `internal/executor/at_time_zone.go` (new): `evalTimezoneFunc` chooses the
  function by the input's subtype (`TimeSub`), as above. The interval forms
  check the zone as the `*_izone` functions do: it must be finite and have no
  months or days.
- `internal/executor/expr.go`:
  - `lookupTimeZoneName` now takes the context. It reads the session's
    `timezone_abbreviations` set through `datetime.ZoneAbbrev`, which covers
    dynamic abbreviations such as `VET` and `MSK`. Before, it used a small
    fixed-offset map.
  - `decodeTimezoneName`, `zoneWallClock` and `zoneInstant` carry a dynamic
    abbreviation's own offset at the probe instant.
  - `evalDateTrunc` uses the session or given zone, sets `redotz` as PG does,
    and validates units with `decodeTruncUnit` (a `DecodeUnits` port over
    `deltatktbl`): 22023 "not recognized" / 0A000 "not supported".
  - `evalMakeTimestamp` validates fields as `make_timestamp_internal` does,
    accepts fractional seconds, and resolves the zone as `parse_sane_timezone`
    does.
  - The `date` cast of a timestamptz uses the session zone.
- `internal/executor/copy_text.go`: `'infinity'::timestamptz` is tagged as a
  timestamptz, so `date_trunc` names the right type in its errors.
- `internal/optimizer/planner.go`: result types for `timezone` (time, date and
  unknown inputs), `date_trunc`, `make_timestamp[tz]` and `date()`; the now()
  family is typed `timestamptz`.
- `internal/utils/adt/datetime/decode.go`: exports `ZoneAbbrev`, `DecodeTimezone`
  and `AbbrevOffsetAt`.
- Parser (`grammar/pg_grammar.y`, `internal/parser/support.go`, `select.go`,
  `adapter.go`): `AT TIME ZONE INTERVAL '…'` keeps its interval literal. The
  string rewrite dated from when the interval parser could not read sub-day
  bodies; it reads them now. One golden line changes (`StringConst` →
  `IntervalLit`).

## Verification

- `internal/testport/at_time_zone_test.go` (`TestPort_AtTimeZoneOnTimestamps`)
  runs 26 queries and 5 error cases on a PG 18.3 arm and a goopg arm; both
  pass. The same queries run against the pre-change binary returned the 1970
  dates and ignored the zones (probe `tmp/tz/q.sql`).
- Regress, measured against a HEAD binary, mismatched lines:

  | case | HEAD | now |
  |---|---|---|
  | timestamptz | 316 | 173 |
  | timestamp | 183 | 164 |
  | date | 52 | 32 |
  | interval | 584 | 570 |

  - horology, time, timetz and expressions are unchanged.
  - No diff line appears that HEAD did not already have.
  - 43 other cases that use these functions were also run on both binaries. The
    only count changes were in stats (I/O counters) and polymorphism; both are
    timing-dependent, and HEAD gives 683 on polymorphism when rerun.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep (99/99 plan shapes the same),
  TPC-H acceptance arm (24 MATCH against `arm-0128`), TPC-DS fire set (no plan
  changed).

## Left open

- `timetz AT TIME ZONE` takes a dynamic abbreviation's offset from its zone, not
  from the abbreviation's meaning at transaction start.
- PG first matches the session zone's own abbreviations
  (`TimeZoneAbbrevIsKnown`); goopg reads only the abbreviation set.
- `date_trunc('day', '…')` with an untyped literal is ambiguous in PG (error).
  goopg resolves it to timestamptz (M0150-0051).
- `localtimestamp(p)` ignores its precision (M0150-0050).
