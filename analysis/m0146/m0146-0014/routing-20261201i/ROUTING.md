# M0146-0014 — census at e25b7ab8a (2026-11-19): exhausted tree=8c618c08b6033b137e88fbdc2d5473906ecddf35

Trigger: `scripts/s9-census-due.sh` returned DUE (base routing-20261201h, reason=plan-relevant-change)
— code commit `e25b7ab8a` (after e25b7ab8a (M0149-0078b)).
The census plan A/B measured `fires=none` on all three corpora.
`git diff --quiet -- internal cmd scripts bench go.mod go.sum` held while the capture built its
engines, hence `tree=` above (HEAD's tree). Capture repo head `e25b7ab8a`.

Capture: `BASELINE_REV=fff19ea2c CORPORA="tpcds-sf025 tpcds-sf1 tpch" scripts/tpcds-fireset-gate.sh s9ii tmp/census-20261201i`
(BASELINE_REV = the head consumed by routing-20261201h; plan A/B fires=none on all three
corpora; candidate engine `tmp/fireset-bin/s9ii-candidate`
sha256 `4936baa0e32b476248ef7ed92a98ad186d6d792bb90aa1dff2c933b50a53550f`).

| corpus | match | CATEGORIES-EXCL-MATCH |
|---|---|---|
| TPC-DS SF0.25 | 99 / 99 | all 0 |
| TPC-DS SF1 | 99 / 99 | all 0 |
| TPC-H | 22 / 22 | all 0 |

`scripts/s9-census-due.sh --compare tmp/census-20261201i/flat` (exit 0):

- `tpch IDENTICAL new=f9e805ed96b8c7078b296b21… base=routing-20261118q/s9hq-tpch.plans.txt`
- `tpcds-sf025 IDENTICAL new=640af11e9e44e812c634e340… base=routing-20261118q/s9hq-tpcds-sf025.plans.txt`
- `tpcds-sf1 IDENTICAL new=126df8d535911999d1d44687… base=routing-20261118q/s9hq-tpcds-sf1.plans.txt`

Unchanged census (S9(4a)): verdict equals routing-20261201h's; only this file is committed and
the captures are deleted from `tmp/`. Item 10 is live: M-NIGHTLY, then the M0149 queue.
