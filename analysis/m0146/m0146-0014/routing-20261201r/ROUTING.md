# M0146-0014 — census at 4b24e25e5 (2026-11-19): exhausted tree=25ef3c875ddfa8663de8c3dbcfcfe032650f89c6

Trigger: `scripts/s9-census-due.sh` returned DUE (base routing-20261201q, reason=plan-relevant-change)
— code commit `4b24e25e5` (routine signature + pg_proc name index fix).
The census plan A/B measured `fires=none` on all three corpora.
`git diff --quiet -- internal cmd scripts bench go.mod go.sum` held while the capture built its
engines, hence `tree=` above (HEAD's tree). Capture repo head `4b24e25e5`.

Capture: `BASELINE_REV=fff19ea2c CORPORA="tpcds-sf025 tpcds-sf1 tpch" scripts/tpcds-fireset-gate.sh s9ir tmp/census-20261201r`
(BASELINE_REV = the head consumed by routing-20261201q; plan A/B fires=none on all three
corpora; candidate engine `tmp/fireset-bin/s9ir-candidate`
sha256 `2dd3b796e7fde1ac8e4067319d3f3fec478ec718b70e30bff6bb852171fbc3d5`).

| corpus | match | CATEGORIES-EXCL-MATCH |
|---|---|---|
| TPC-DS SF0.25 | 99 / 99 | all 0 |
| TPC-DS SF1 | 99 / 99 | all 0 |
| TPC-H | 22 / 22 | all 0 |

`scripts/s9-census-due.sh --compare tmp/census-20261201r/flat` (exit 0):

- `tpch IDENTICAL new=f9e805ed96b8c7078b296b21… base=routing-20261118q/s9hq-tpch.plans.txt`
- `tpcds-sf025 IDENTICAL new=640af11e9e44e812c634e340… base=routing-20261118q/s9hq-tpcds-sf025.plans.txt`
- `tpcds-sf1 IDENTICAL new=126df8d535911999d1d44687… base=routing-20261118q/s9hq-tpcds-sf1.plans.txt`

Unchanged census (S9(4a)): verdict equals routing-20261201q's; only this file is committed and
the captures are deleted from `tmp/`. Item 10 is live: M-NIGHTLY, then the M0149 queue.
