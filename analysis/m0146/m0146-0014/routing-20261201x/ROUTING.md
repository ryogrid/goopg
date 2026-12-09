# M0146-0014 — census at e64651d63 (2026-11-19): exhausted tree=1c68900f2f750e14b8c0b5fb1570400970dcdca7

Trigger: `scripts/s9-census-due.sh` returned DUE (base routing-20261201w, reason=plan-relevant-change)
— code commit `e64651d63` (after e64651d63 (M0148-0001c3a8c slice 1)).
The census plan A/B measured `fires=none` on all three corpora.
`git diff --quiet -- internal cmd scripts bench go.mod go.sum` held while the capture built its
engines, hence `tree=` above (HEAD's tree). Capture repo head `e64651d63`.

Capture: `BASELINE_REV=fff19ea2c CORPORA="tpcds-sf025 tpcds-sf1 tpch" scripts/tpcds-fireset-gate.sh s9ix tmp/census-20261201x`
(BASELINE_REV = the head consumed by routing-20261201w; plan A/B fires=none on all three
corpora; candidate engine `tmp/fireset-bin/s9ix-candidate`
sha256 `dc569f7998943dcd7a50e331e6313f656297ece92749368e9f26245fbdc6ceed`).

| corpus | match | CATEGORIES-EXCL-MATCH |
|---|---|---|
| TPC-DS SF0.25 | 99 / 99 | all 0 |
| TPC-DS SF1 | 99 / 99 | all 0 |
| TPC-H | 22 / 22 | all 0 |

`scripts/s9-census-due.sh --compare tmp/census-20261201x/flat` (exit 0):

- `tpch IDENTICAL new=f9e805ed96b8c7078b296b21… base=routing-20261118q/s9hq-tpch.plans.txt`
- `tpcds-sf025 IDENTICAL new=640af11e9e44e812c634e340… base=routing-20261118q/s9hq-tpcds-sf025.plans.txt`
- `tpcds-sf1 IDENTICAL new=126df8d535911999d1d44687… base=routing-20261118q/s9hq-tpcds-sf1.plans.txt`

Unchanged census (S9(4a)): verdict equals routing-20261201w's; only this file is committed and
the captures are deleted from `tmp/`. Item 10 is live: M-NIGHTLY, then the M0149 queue.
