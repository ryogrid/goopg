# Working Set — loop end 2026-12-15 (M0149-0001h1a75 [x])

- Task: M0149-0001h1a75 done (first item of the banner's "Wrong results" list).
- Files: executor/at_time_zone.go (new: evalTimezoneFunc, timetzAtZone,
  decodeTruncUnit); executor/expr.go (lookupTimeZoneName(ctx, …),
  decodeTimezoneName, zoneWallClock/zoneInstant, evalDateTrunc,
  evalMakeTimestamp, timestamptz→date cast); executor/copy_text.go (tagged
  timestamptz infinity); optimizer/planner.go (types: timezone, date_trunc,
  make_timestamp[tz], date(), now() family → timestamptz);
  utils/adt/datetime/decode.go (ZoneAbbrev, DecodeTimezone, AbbrevOffsetAt);
  parser: AT TIME ZONE INTERVAL keeps its interval (grammar + goldens).
- Test: testport/at_time_zone_test.go (PG 18.3 arm).
- Findings: timezone() treated every value as timetz; now() was typed
  timestamp, so AT TIME ZONE on it rotated the wrong way; the parser turned
  INTERVAL zones into strings, which reversed their sign.
- Filed: M0150-0050 (localtimestamp(p) ignores p), M0150-0051
  (date_trunc(unknown, unknown) accepted). Next free id: M0150-0052.
- Next step: re-read the banner; next on the "Wrong results" list is P0-E9.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049 (S2); owner action M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Anomaly: the start-of-loop check flagged claude_output_2026-12-15_16-47-09,
  most likely this loop's own log (the previous loop had committed and pushed).
- Flaky regress (seen this loop, same at HEAD): polymorphism 680/683, stats
  I/O counters.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: see the commit message of M0149-0001h1a75.
- In-flight: none.
