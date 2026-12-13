# M0146-0014 — census at a135c52ac (2026-11-19): exhausted tree=ae6839f5be973552c724ec00ba36a5606a9ac0ed

Trigger: `scripts/s9-census-due.sh` returned DUE (base routing-20261201t, reason=plan-relevant-change)
— code commit `a135c52ac` (after a135c52ac (M0148-0001c3a8 slice 1: expression index tuple keys)).
The census plan A/B measured `fires=none` on all three corpora.
`git diff --quiet -- internal cmd scripts bench go.mod go.sum` held while the capture built its
engines, hence `tree=` above (HEAD's tree). Capture repo head `a135c52ac`.

Capture: `BASELINE_REV=fff19ea2c CORPORA="tpcds-sf025 tpcds-sf1 tpch" scripts/tpcds-fireset-gate.sh s9iu tmp/census-20261201u`
(BASELINE_REV = the head consumed by routing-20261201t; plan A/B fires=none on all three
corpora; candidate engine `tmp/fireset-bin/s9iu-candidate`
sha256 `82aa8a861d422c0b81fa2c17c864c9a0e7ece76b1fbb1ec08c5abc77aac0f40d`).

| corpus | match | CATEGORIES-EXCL-MATCH |
|---|---|---|
| TPC-DS SF0.25 | 99 / 99 | all 0 |
| TPC-DS SF1 | 99 / 99 | all 0 |
| TPC-H | 22 / 22 | all 0 |

`scripts/s9-census-due.sh --compare tmp/census-20261201u/flat` (exit 0):

- `tpch IDENTICAL new=f9e805ed96b8c7078b296b21… base=routing-20261118q/s9hq-tpch.plans.txt`
- `tpcds-sf025 IDENTICAL new=640af11e9e44e812c634e340… base=routing-20261118q/s9hq-tpcds-sf025.plans.txt`
- `tpcds-sf1 IDENTICAL new=126df8d535911999d1d44687… base=routing-20261118q/s9hq-tpcds-sf1.plans.txt`

Unchanged census (S9(4a)): verdict equals routing-20261201t's; only this file is committed and
the captures are deleted from `tmp/`. Item 10 is live: M-NIGHTLY, then the M0149 queue.
