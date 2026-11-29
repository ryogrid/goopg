# M0146-0014 — census at c1e7e239e (2026-11-19): exhausted tree=c7749cecaa7615a5a0284db470459678a58e764c

Trigger: `scripts/s9-census-due.sh` returned DUE (base routing-20261127q, reason=plan-relevant-change)
— code commit `c1e7e239e` (M0149-0068b subscriber two-phase).
The census plan A/B measured `fires=none` on all three corpora.
`git diff --quiet -- internal cmd scripts bench go.mod go.sum` held while the capture built its
engines, hence `tree=` above (HEAD's tree). Capture repo head `c1e7e239e`.

Capture: `BASELINE_REV=fff19ea2c CORPORA="tpcds-sf025 tpcds-sf1 tpch" scripts/tpcds-fireset-gate.sh s9ir tmp/census-20261127r`
(BASELINE_REV = the head consumed by routing-20261127q; plan A/B fires=none on all three
corpora; candidate engine `tmp/fireset-bin/s9ir-candidate`
sha256 `83996c4f0a3a6e3c7923227f670540e060dc4b43abe472170e9790edad413e71`).

| corpus | match | CATEGORIES-EXCL-MATCH |
|---|---|---|
| TPC-DS SF0.25 | 99 / 99 | all 0 |
| TPC-DS SF1 | 99 / 99 | all 0 |
| TPC-H | 22 / 22 | all 0 |

`scripts/s9-census-due.sh --compare tmp/census-20261127r/flat` (exit 0):

- `tpch IDENTICAL new=f9e805ed96b8c7078b296b21… base=routing-20261118q/s9hq-tpch.plans.txt`
- `tpcds-sf025 IDENTICAL new=640af11e9e44e812c634e340… base=routing-20261118q/s9hq-tpcds-sf025.plans.txt`
- `tpcds-sf1 IDENTICAL new=126df8d535911999d1d44687… base=routing-20261118q/s9hq-tpcds-sf1.plans.txt`

Unchanged census (S9(4a)): verdict equals routing-20261127q's; only this file is committed and
the captures are deleted from `tmp/`. Item 10 is live: M-NIGHTLY, then the M0149 queue.
