# M0146-0014 — census at 3d50e68a8 (2026-11-19): exhausted tree=2452d02e4dbc6a8651837c90fc3b1cc5ed1f8c4b

Trigger: `scripts/s9-census-due.sh` returned DUE (base routing-20261201p, reason=plan-relevant-change)
— code commit `3d50e68a8` (subsynccommit catalog fix).
The census plan A/B measured `fires=none` on all three corpora.
`git diff --quiet -- internal cmd scripts bench go.mod go.sum` held while the capture built its
engines, hence `tree=` above (HEAD's tree). Capture repo head `3d50e68a8`.

Capture: `BASELINE_REV=fff19ea2c CORPORA="tpcds-sf025 tpcds-sf1 tpch" scripts/tpcds-fireset-gate.sh s9iq tmp/census-20261201q`
(BASELINE_REV = the head consumed by routing-20261201p; plan A/B fires=none on all three
corpora; candidate engine `tmp/fireset-bin/s9iq-candidate`
sha256 `0db7494cf30c6ef7281075f92305e585f8070376c856299bbe96d5ffdc5a3d8a`).

| corpus | match | CATEGORIES-EXCL-MATCH |
|---|---|---|
| TPC-DS SF0.25 | 99 / 99 | all 0 |
| TPC-DS SF1 | 99 / 99 | all 0 |
| TPC-H | 22 / 22 | all 0 |

`scripts/s9-census-due.sh --compare tmp/census-20261201q/flat` (exit 0):

- `tpch IDENTICAL new=f9e805ed96b8c7078b296b21… base=routing-20261118q/s9hq-tpch.plans.txt`
- `tpcds-sf025 IDENTICAL new=640af11e9e44e812c634e340… base=routing-20261118q/s9hq-tpcds-sf025.plans.txt`
- `tpcds-sf1 IDENTICAL new=126df8d535911999d1d44687… base=routing-20261118q/s9hq-tpcds-sf1.plans.txt`

Unchanged census (S9(4a)): verdict equals routing-20261201p's; only this file is committed and
the captures are deleted from `tmp/`. Item 10 is live: M-NIGHTLY, then the M0149 queue.
