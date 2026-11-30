# M0146-0014 — census at 076eb4c13 (2026-11-19): exhausted tree=ecfd8d6afdd45b928d0f5f35f83438bef99e6300

Trigger: `scripts/s9-census-due.sh` returned DUE (base routing-20261127w, reason=plan-relevant-change)
— code commit `076eb4c13` (M0149-0080f TOAST values in logical decoding).
The census plan A/B measured `fires=none` on all three corpora.
`git diff --quiet -- internal cmd scripts bench go.mod go.sum` held while the capture built its
engines, hence `tree=` above (HEAD's tree). Capture repo head `076eb4c13`.

Capture: `BASELINE_REV=fff19ea2c CORPORA="tpcds-sf025 tpcds-sf1 tpch" scripts/tpcds-fireset-gate.sh s9ix tmp/census-20261127x`
(BASELINE_REV = the head consumed by routing-20261127w; plan A/B fires=none on all three
corpora; candidate engine `tmp/fireset-bin/s9ix-candidate`
sha256 `3e1ea5aa40e7d679453f98ff6ab3829b4bf26bf7d8364d0e4889a37685311341`).

| corpus | match | CATEGORIES-EXCL-MATCH |
|---|---|---|
| TPC-DS SF0.25 | 99 / 99 | all 0 |
| TPC-DS SF1 | 99 / 99 | all 0 |
| TPC-H | 22 / 22 | all 0 |

`scripts/s9-census-due.sh --compare tmp/census-20261127x/flat` (exit 0):

- `tpch IDENTICAL new=f9e805ed96b8c7078b296b21… base=routing-20261118q/s9hq-tpch.plans.txt`
- `tpcds-sf025 IDENTICAL new=640af11e9e44e812c634e340… base=routing-20261118q/s9hq-tpcds-sf025.plans.txt`
- `tpcds-sf1 IDENTICAL new=126df8d535911999d1d44687… base=routing-20261118q/s9hq-tpcds-sf1.plans.txt`

Unchanged census (S9(4a)): verdict equals routing-20261127w's; only this file is committed and
the captures are deleted from `tmp/`. Item 10 is live: M-NIGHTLY, then the M0149 queue.
