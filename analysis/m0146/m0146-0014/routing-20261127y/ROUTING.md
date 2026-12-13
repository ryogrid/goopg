# M0146-0014 — census at 3f70952ea (2026-11-19): exhausted tree=c91aa61f15c427e6db3f295e76fce9b63998b920

Trigger: `scripts/s9-census-due.sh` returned DUE (base routing-20261127x, reason=plan-relevant-change)
— code commit `3f70952ea` (M0149-0080g log_statement_stats).
The census plan A/B measured `fires=none` on all three corpora.
`git diff --quiet -- internal cmd scripts bench go.mod go.sum` held while the capture built its
engines, hence `tree=` above (HEAD's tree). Capture repo head `3f70952ea`.

Capture: `BASELINE_REV=fff19ea2c CORPORA="tpcds-sf025 tpcds-sf1 tpch" scripts/tpcds-fireset-gate.sh s9iy tmp/census-20261127y`
(BASELINE_REV = the head consumed by routing-20261127x; plan A/B fires=none on all three
corpora; candidate engine `tmp/fireset-bin/s9iy-candidate`
sha256 `2ce80bb236eb573cf18dec16c5828b0cc6e5ac33730907cffc0dea00cbca4d4d`).

| corpus | match | CATEGORIES-EXCL-MATCH |
|---|---|---|
| TPC-DS SF0.25 | 99 / 99 | all 0 |
| TPC-DS SF1 | 99 / 99 | all 0 |
| TPC-H | 22 / 22 | all 0 |

`scripts/s9-census-due.sh --compare tmp/census-20261127y/flat` (exit 0):

- `tpch IDENTICAL new=f9e805ed96b8c7078b296b21… base=routing-20261118q/s9hq-tpch.plans.txt`
- `tpcds-sf025 IDENTICAL new=640af11e9e44e812c634e340… base=routing-20261118q/s9hq-tpcds-sf025.plans.txt`
- `tpcds-sf1 IDENTICAL new=126df8d535911999d1d44687… base=routing-20261118q/s9hq-tpcds-sf1.plans.txt`

Unchanged census (S9(4a)): verdict equals routing-20261127x's; only this file is committed and
the captures are deleted from `tmp/`. Item 10 is live: M-NIGHTLY, then the M0149 queue.
