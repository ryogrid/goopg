package optimizer

import (
	"fmt"
	"sort"
	"strings"
)

// Flag provenance — the table the benchmark gates stamp their artefacts with,
// derived from the live Go defaults rather than restated by hand.
//
// WHY THIS FILE EXISTS (M0127-P5.9-q, 2026-08-06). Both benchmark gates print a
// `planner-flags:` line into every report they write, so that a diff between
// two captures is attributable to a known arm instead of to the operator's
// memory of what was exported. For a variable that IS exported the line is
// trivially true; the interesting case is the UNSET one, where the line has to
// state what the binary does by default — and that half was a hand-written
// string sitting in a shell `printf`, checked by nothing.
//
// It has now shipped wrong twice, the same way both times:
//
//   - M0125-0005 flipped `GOOPG_RELSIZE_FALLBACK`'s default from off to stage 2
//     and the `unset(off)` label survived the flip. Every artefact captured
//     afterwards stated the OPPOSITE of the regime it measured. Fixed by hand,
//     and the fix's own comment predicted the recurrence.
//   - M0127-P5.9 flipped `GOOPG_PGSHAPED_DP` on and `unset(off)` survived
//     again, mis-stamping `sweep-20260806-022814.txt` and
//     `plans-20260806-022814.txt` — the acceptance run of the flip itself.
//
// A mis-stamped artefact is worse than an unstamped one: it is the record a
// later loop reads to decide what an A/B measured, and P5.9-n lost a turn to
// exactly that. So the labels move out of the shell and become a value computed
// from the same functions that resolve the defaults at process start
// (`pgShapedDPFromEnv`, `parseRelSizeFallbackStage`, …). Flipping a default now
// changes the rendered table, which no longer matches the checked-in
// `scripts/planner-flags.env`, which fails `TestFlagProvenanceEnvIsGenerated`.
// The label cannot survive a flip it does not agree with.

// FlagProvenance is one row of the table: an env var whose value shapes plans,
// and the label an artefact carries when that var is UNSET.
type FlagProvenance struct {
	// Env is the environment variable name, e.g. "GOOPG_PGSHAPED_DP".
	Env string
	// Unset is what the gate stamps when the variable is not exported. It
	// spells the RESOLVED default — `unset(on)`, `unset(off)`, `unset(2)` —
	// so the line is a positive statement about the binary rather than a
	// note that the operator typed nothing.
	Unset string
	// Retired marks a variable no code reads any more. The gate stamps the
	// retirement instead of the environment, so a later loop cannot A/B a
	// variable the binary cannot see. The row is kept rather than deleted
	// because dropping it would make older artefacts that DO carry the
	// variable look like this version of the gate produced them.
	Retired bool
}

// onOff spells a boolean flag's resolved state. It describes the VARIABLE, never
// the feature — so an inverted switch such as GOOPG_MHJ_PACKING_OFF resolves
// to `off` ("the off-switch is not engaged"). Reading it the other way would
// make one row of the stamp mean the opposite of its neighbours. (Both that
// exemplar and GOOPG_PGSHAPED_COLLAPSE have since been retired, by M0127-P6.2
// and take3 C-06.)
func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// flagResolvedState renders what the binary DOES for a given value of a given
// flag, using the same function that resolves it at process start. It is what
// makes the label round-trippable: the token inside `unset(…)` can be exported
// verbatim to reproduce the unset arm, which `TestFlagLabelsRoundTrip` asserts
// for every row.
//
// Nothing here may be a literal that restates a default declared elsewhere —
// that duplication IS the defect this file exists to make impossible.
var flagResolvedState = map[string]func(string) string{
	"GOOPG_EXISTS_TO_ANY": func(v string) string { return onOff(existsToAnyFromEnv(v)) },
}

// flagProvenanceOrder is the order the flags are stamped in. The first six are
// the ones the SF0.5 gate already named, kept in place so a new capture diffs
// cleanly against the corpus of older ones; the rest joined at M0127-P5.9-q,
// when the table made naming them free.
var flagProvenanceOrder = []string{
	"GOOPG_RELSIZE_FALLBACK",
	"GOOPG_COST_DRIVEN_JOINORDER",
	// Retired at M0147-0044 — see flagProvenanceRetired.
	"GOOPG_MEMOIZE",
	// Retired at M0147-0045 — see flagProvenanceRetired.
	"GOOPG_PARALLEL",
	// Retired at M0145-0008 — see flagProvenanceRetired.
	"GOOPG_PGSHAPED_DP",
	"GOOPG_PGSHAPED_COLLAPSE",
	"GOOPG_EXISTS_TO_ANY",
	"GOOPG_UNNEST_PREDP",
	// Retired at M0147-0049 — see flagProvenanceRetired.
	"GOOPG_INDEXKEY_HARVEST",
	// Retired at M0147-0051 — see flagProvenanceRetired.
	"GOOPG_NLI_COSTGATE",
	// Retired at M0147-0014 — see flagProvenanceRetired.
	"GOOPG_HASH_OUTER_JOIN",
	// Joined at planner-refactor-take2 P0-04c. It multiplies NL-index probe
	// cost, so it moves the hash-vs-NL crossover on every join — and it had
	// been readable, and absent from every artefact, since M0126. It escaped
	// the completeness guard because it was read through envFloatDefault rather
	// than a literal os.Getenv, which the old regex detector could not see.
	// Retired at M0146-0159 — see flagProvenanceRetired.
	"GOOPG_INDEX_PROBE_MULT",
	"GOOPG_MHJ_PACKING_OFF",
	"GOOPG_GS_SHARE_SOURCE",
	// Joined at M0125-0040: grouping-sets source sharing changes the plan of
	// every ROLLUP/CUBE/GROUPING SETS query, so a TPC-DS artefact that does
	// not name it cannot say which arm it measured.
	// Joined at take2 P4-01 rev 10 step 3: narrows hash-join build sides,
	// default ON since step 5 (P4-A §18 steps 3-5).
	// Retired at M0147-0040 — see flagProvenanceRetired.
	"GOOPG_NARROW_BUILD",
	// Joined at take3 B-01c applying half, slice (b): narrows an upper
	// Aggregate site's input row and sinks the cut past the Sort beneath a
	// sorted aggregation, so an artefact that does not name it cannot say
	// which sort payload it measured. Default ON.
	// Retired at M0147-0039 — see flagProvenanceRetired.
	"GOOPG_NARROW_UPPER",
	// Joined at take3 B-01c applying half, slice (c): narrows the general
	// ORDER BY sort's input row and re-bases the ancestor chain above it, so an
	// artefact that does not name it cannot say which sort payload it measured.
	// Default ON.
	// Retired at M0147-0038 — see flagProvenanceRetired.
	"GOOPG_NARROW_UPPER_SORT",
	// Joined at M0139-S1: the join-leg hook (joinleghook.go). A pure
	// decline that only counts eligible legs; no artefact captured before
	// M0139-S2 lands can differ by this flag's value. Default ON.
	// Retired at M0147-0031 — see flagProvenanceRetired.
	"GOOPG_NARROW_LEG_HOOK",
	// Joined at R121 (r121-narrow-cost-inputs/SCOPE.md). Default `off`.
	// Retired at M0147-0041 — see flagProvenanceRetired.
	"GOOPG_NARROW_COST_INPUTS",
	// Joined at take3 C-19d (P5-04): admits `PathGather` / `PathGatherMerge`
	// into the search. Default `all` since M0140-0003 landed the TPC-H/
	// TPC-DS A/B that decided it (docs/design/planner-c19d-gather-paths/
	// DESIGN.md §5; docs/design/0100-0149/
	// m0140-0003-gather-paths-flip-lands-default-on.md). `off` still
	// reproduces the pre-M0140-0003 arm.
	// Retired at M0147-0046 — see flagProvenanceRetired.
	"GOOPG_GATHER_PATHS",
	// Retired at M0147-0047 — see flagProvenanceRetired.
	"GOOPG_PARTIAL_AGG_PATHS",
	// Joined at take3 E-21 Cut 1: admits a one-FROM-item statement to the path
	// search, as PG's set_base_rel_pathlists does unconditionally
	// (allpaths.c:221). Retired at M0145-0008 — see flagProvenanceRetired.
	"GOOPG_ONEREL_SEARCH",
	// Joined at take3 C-19e (P5-05). Default `off` pending the measurement in
	// docs/design/planner-c19e-partial-sort/DESIGN.md §5.
	// Retired at M0147-0020 (promoted) — see flagProvenanceRetired.
	"GOOPG_PARTIAL_SORT_PATHS",
	// Retired at M0147-0021 (promoted) — see flagProvenanceRetired.
	"GOOPG_PG_HASH_TUPLE_SPILL_COST",
	// Retired at M0147-0042 — see flagProvenanceRetired.
	"GOOPG_PG_SORT_RELATION_BYTES_COST",
	// Joined at M0139-0007b: gives cost_memoize_rescan's cache-entry byte
	// estimate PG's relation_byte_size/ExecEstimateCacheEntryOverheadBytes
	// currency instead of goopg's kvcache entry size. Default `off`, R108/
	// R113-shaped.
	// Retired at M0147-0022 (promoted) — see flagProvenanceRetired.
	"GOOPG_PG_MEMOIZE_ENTRY_BYTES_COST",
	// Joined at R120 (r120-hashagg-width-currency/SCOPE.md), default `off`.
	// Retired at M0137-0009 — see flagProvenanceRetired below.
	"GOOPG_HASHAGG_WIDTH_CURRENCY",
	// Joined at M0141-S2b-2c / S7: gates addOrderedPaths' third arm
	// (incrementalsortpaths.go). Default `off` — createPlanNode has no arm
	// for PathIncrementalSort until the executor operator lands.
	// Retired at M0147-0043 — see flagProvenanceRetired.
	"GOOPG_INCREMENTAL_SORT",
	// Joined at M0145-0011: bypassed the `outer-over-derived` firewall
	// (relfromjoinlist.go). Retired at M0145-0018 — see
	// flagProvenanceRetired below.
	"GOOPG_DERIVED_FIREWALL",
	// Joined at M0145-0011 scope (c): admitted `*CTEScan` leaves into the
	// pulled-body splice (jointreepullup.go). Retired at M0145-0008ac — see
	// flagProvenanceRetired below.
	"GOOPG_PULLUP_CTE_LEAF",
	// Joined at M0145-0012: gates the goopg-only `rows<=1` CTE fallback in
	// `initialRelRows` (joinsearch.go). Retired at M0145-0012 — see
	// flagProvenanceRetired.
	"GOOPG_CTE_ROWS_FALLBACK",
	// Joined at M0145-0002: selected the jointree-first pipeline (AGENT.md
	// §"Plan-parity harness" G8). Retired at M0145-0008 — see
	// flagProvenanceRetired below.
	"GOOPG_JOINTREE_PIPELINE",
	// Joined at M0145-0008y: scalar-sublink decorrelation, default OFF.
	// Retired at M0147-0013 — see flagProvenanceRetired below.
	"GOOPG_SCALAR_UNNEST",
}

// flagProvenanceRetired names variables no code reads any more, and the
// milestone that retired them. `GOOPG_COST_DRIVEN_JOINORDER` was the M0126
// cost-driven join-order switch; M0127-P5.9 made the PG-shaped search the
// default enumerator and nothing reads the old variable
// (internal/planner/bushy.go:13). The row survives its retirement because
// dropping it would make older artefacts that DO carry it look like they came
// from this version of the gate.
var flagProvenanceRetired = map[string]string{
	// take2 P1-05. The staging existed to sequence three consumers while the
	// block-derived relation-size fallback was being introduced; it shipped at
	// stage 2 — every consumer on — from M0125-0005, so the only states it
	// still selected were "a planner production does not run". The fallback is
	// now unconditional and nothing reads the variable.
	"GOOPG_RELSIZE_FALLBACK": "take2-P1-05",

	"GOOPG_COST_DRIVEN_JOINORDER": "M0127-P5.9",
	// M0126-0005's measurement-only switch for forcing MultiHashJoin packing
	// off independently of join-order. M0127-P6.2 deleted the packer, so the
	// off-switch has nothing left to turn off.
	"GOOPG_MHJ_PACKING_OFF": "M0127-P6.2",
	// take3 C-06. The switch selected explicit-INNER-JOIN flattening, default
	// ON since take2 P0-13; flattening is now unconditional and the `=0`
	// branch is deleted. Retiring it was a DECISION, not a gate pass: the flip
	// is not byte-identical (TPC-H Q13 moves), but after C-06s taught the
	// search JOIN_RIGHT the flattened arm became both the PG-parity plan and
	// the faster one, so the `=0` arm held a plan that was neither
	// (analysis/planner-refactor-take3/c06-flip-remeasure-20260907/README.md).
	"GOOPG_PGSHAPED_COLLAPSE": "take3-C-06",
	// M0125-0040's grouping-sets source-sharing knob. M0125-0048 replaced the
	// UNION-ALL expansion the knob existed to make cheaper with a single-pass
	// grouping-sets aggregate, so there is no source to share and nothing
	// reads the variable.
	"GOOPG_GS_SHARE_SOURCE": "M0125-0048",
	// R120's HashAggregate spill-arm byte currency. R124 §7 ran it paired
	// with ncols narrowing (the pairing it shipped waiting for) and measured
	// it identical to R120's arm alone — the pairing hypothesis was refuted,
	// so R124 resolved the flag's promote-or-delete to DELETE rather than
	// carry it another round (r124-nontable-leaf-widths/REPORT.md §7).
	// cost_funcs.go's spill arm is now permanently the flag's former OFF arm.
	"GOOPG_HASHAGG_WIDTH_CURRENCY": "M0137-0009",
	// M0145-0011's bypass for the `outer-over-derived` decline in
	// relfromjoinlist.go. M0145-0018 removed the decline itself — M0145-0019's
	// derived-inner NL costing fix retired the epsilon-NL shape the firewall
	// existed to suppress, and the owner-authorised re-verification showed no
	// non-degenerate NL election remained — so nothing reads the variable.
	"GOOPG_DERIVED_FIREWALL": "M0145-0018",
	// The M0145-0002 dual-pipeline knob. M0145-0008 flipped its default to
	// the jointree pipeline, and its legacy-deletion slice 2 deleted the
	// legacy pipeline the `=0` value selected, so nothing reads the variable.
	"GOOPG_JOINTREE_PIPELINE": "M0145-0008",
	// take2's S5a pre-DP sublink pull-up position (default on). The jointree
	// pipeline pulls sublinks up into the one search problem instead, and
	// M0145-0008's legacy deletion removed the route, so nothing reads it.
	"GOOPG_UNNEST_PREDP": "M0145-0008",
	// E-21's one-relation search floor for the legacy pipeline. The jointree
	// pipeline searches every one-relation scope unconditionally
	// (M0145-0005 slice 4); with the legacy pipeline deleted (M0145-0008)
	// nothing reads the variable.
	"GOOPG_ONEREL_SEARCH": "M0145-0008",
	// The PG-shaped join search's kill-switch. `=0` meant "no join-order search
	// at all" since M0127-P6.3 deleted the bushy enumerator; the search is
	// unconditional since M0145-0008, so nothing reads the variable.
	"GOOPG_PGSHAPED_DP": "M0145-0008",
	// The M0129-S1 `rows<=1` CTE fallback's A/B knob. M0145-0012 retired the
	// arm itself for plan parity (PG's set_cte_size_estimates keeps the
	// collapsed estimate), so nothing reads the variable.
	"GOOPG_CTE_ROWS_FALLBACK": "M0145-0012",
	// M0145-0011 scope (c)'s `*CTEScan` pulled-leaf admission, default off
	// while the seam could not price the leaf (M0145-0013 built that arm)
	// and while the pulled shape had no parameterised inner through a join
	// (M0146-0049d built it). M0145-0008ac promoted it — PG pulls a CTE
	// reference in a sublink body up like any other base rel — so the
	// admission is unconditional and nothing reads the variable.
	"GOOPG_PULLUP_CTE_LEAF": "M0145-0008ac",
	// The x2 NL-index probe-cost calibration (C-20d). M0146-0068's corpus A/B
	// measured it electing non-PG shapes, and the owner retired it (Option A,
	// 2026-10-12): every random-page term is PG's random_page_cost again, so
	// nothing reads the variable. `unset(2)` in an older artefact is the
	// multiplied arm; `1` there reproduces this one.
	"GOOPG_INDEX_PROBE_MULT": "M0146-0159",
	// M0145-0008y's correlated scalar-sublink decorrelation into a grouped
	// join, default OFF since then (PG never decorrelates an EXPR_SUBLINK;
	// it stays a SubPlan). M0147-0013 deleted the arm, so nothing reads the
	// variable. `on` in an older artefact is the decorrelating arm.
	"GOOPG_SCALAR_UNNEST": "M0147-0013",
	// M0127-P4.2's hash-or-merge choice for a RIGHT/FULL join the post-search
	// algorithm assignment reaches, default OFF (merge) since then. Neither arm
	// is PG's add_paths_to_joinrel; M0147-0014 deleted the hash arm, so nothing
	// reads the variable. `on` in an older artefact is the hash-choosing arm.
	"GOOPG_HASH_OUTER_JOIN": "M0147-0014",
	// C-19e's authority switch for `Gather Merge -> Sort -> partial`: the
	// retired type switch (`off`, the default) or the priced cost_sort /
	// cost_gather_merge tournament (`on`). M0147-0020 promoted the tournament —
	// plan-neutral on both TPC-DS corpora — so nothing reads the variable.
	// `off` in an older artefact is the type-switch arm; this binary always
	// runs the tournament.
	"GOOPG_PARTIAL_SORT_PATHS": "M0147-0020",
	// R108's PG hash-join spill price (packed HashJoinTuple batch geometry +
	// page_size batch I/O), default off since then. M0147-0021 promoted it —
	// plan-neutral on both TPC-DS corpora — so nothing reads the variable.
	// `off` in an older artefact is the executor-map pricing arm.
	"GOOPG_PG_HASH_TUPLE_SPILL_COST": "M0147-0021",
	// M0139-0007b's PG cost_memoize_rescan tuple-byte currency
	// (relation_byte_size + ExecEstimateCacheEntryOverheadBytes + the per-key
	// get_expr_width term), default off since then. M0147-0022 promoted it —
	// plan-neutral on both TPC-DS corpora — so nothing reads the variable.
	// `off` in an older artefact is goopg's kvcache-entry currency.
	"GOOPG_PG_MEMOIZE_ENTRY_BYTES_COST": "M0147-0022",
	// M0139-S1/S2's join-leg narrowing hook switch (default on, `=0` opted
	// out). M0147-0031 made the hook unconditional, so nothing reads the
	// variable. `off` in an older artefact is the un-narrowed-leg arm.
	"GOOPG_NARROW_LEG_HOOK": "M0147-0031",
	// B-01c slice (c)'s upper-Sort narrowing site switch (default on, `=0`
	// opted out). M0147-0038 made the site unconditional under
	// GOOPG_NARROW_UPPER, so nothing reads the variable. `off` in an older
	// artefact is the un-narrowed-Sort arm.
	"GOOPG_NARROW_UPPER_SORT": "M0147-0038",
	// B-01c slice (b)'s upper-narrowing pass switch (default on, `=0` opted
	// out of both the Aggregate and the Sort site). M0147-0039 made the pass
	// unconditional, so nothing reads the variable. `off` in an older artefact
	// is the un-narrowed-upper arm.
	"GOOPG_NARROW_UPPER": "M0147-0039",
	// P4-01 rev 10's build-side narrowing switch (default on, `=0` opted out
	// of both the hash-build and the merge-input site). M0147-0040 made both
	// sites unconditional, so nothing reads the variable. `off` in an older
	// artefact is the un-narrowed-build arm.
	"GOOPG_NARROW_BUILD": "M0147-0040",
	// R121's cost-input narrowing switch (default on since R128, `=0` opted
	// out to full-relation widths in the planner's cost inputs). M0147-0041
	// made the narrowing unconditional, so nothing reads the variable. `off`
	// in an older artefact is the un-narrowed-cost arm.
	"GOOPG_NARROW_COST_INPUTS": "M0147-0041",
	// R113's Sort planner byte price (PG cost_sort's relation_byte_size
	// input; default on since M0146-0234, `=0` kept goopg's entry-byte
	// currency). M0147-0042 made the PG currency unconditional whenever the
	// planner width is valid, so nothing reads the variable. `off` in an
	// older artefact is the goopg-currency Sort arm.
	"GOOPG_PG_SORT_RELATION_BYTES_COST": "M0147-0042",
	// addOrderedPaths' third arm (Incremental Sort over a losing search
	// candidate; default on since M0146-0006, `off` dropped the arm).
	// M0147-0043 left the arm gated only by PG's enable_incremental_sort, so
	// nothing reads the variable. `off` in an older artefact is the
	// seed-only ORDERED tournament.
	"GOOPG_INCREMENTAL_SORT": "M0147-0043",
	// The process-wide Memoize kill switch (default on, `off` disabled both
	// the legacy NLI insertion rule and get_memoize_path). M0147-0044 left
	// both arms answering only to the statement's enable_memoize, so nothing
	// reads the variable. `off` in an older artefact is the no-Memoize arm.
	"GOOPG_MEMOIZE": "M0147-0044",
	// The process-wide parallel kill switch (default on, `off` refused every
	// partial path and stripped Gathers). M0147-0045 left parallelism answering
	// only to max_parallel_workers_per_gather, which already did both, so
	// nothing reads the variable. `off` in an older artefact is the serial arm.
	"GOOPG_PARALLEL": "M0147-0045",
	// C-19d's admission MODE (off / top / all; default all since M0140-0003).
	// M0147-0046 kept only `all` — every rel with partial paths is offered its
	// Gathers, as generate_useful_gather_paths does — so nothing reads the
	// variable. `off` in an older artefact is the serial-search arm; `top`
	// admitted only the search's final rel.
	"GOOPG_GATHER_PATHS": "M0147-0046",
	// C-19g's split verdict mode (default on since 2026-09-07; `off` kept the
	// retired size rule, splitAggregateIsProfitable, as the serial control
	// arm). M0147-0047 made the priced tournament unconditional and deleted
	// the size rule, so nothing reads the variable. `off` in an older artefact
	// is the size-rule arm (TPC-H 10/22 vs PG when measured at retirement).
	"GOOPG_PARTIAL_AGG_PATHS": "M0147-0047",
	// The unnest index-key harvest switch (default on; `off` kept an
	// index-absorbed correlation unaccounted, so the IN/EXISTS sublink stayed
	// a per-row SubPlan). M0147-0049 made the harvest unconditional — the
	// `off` arm's TPC-H/TPC-DS plans were byte-identical at retirement — so
	// nothing reads the variable.
	"GOOPG_INDEXKEY_HARVEST": "M0147-0049",
	// D6.3a's escape hatch for the legacy NLI post-pass's semi/anti cost gate
	// (`legacy` restored the stats-blind heuristic). M0147-0051 deleted the
	// post-pass, so nothing reads the variable. `legacy` in an older artefact
	// is that gate's old arm.
	"GOOPG_NLI_COSTGATE": "M0147-0051",
}

// FlagProvenanceTable is the authoritative list of planner env flags that a
// benchmark artefact must name, in the order they are stamped.
func FlagProvenanceTable() []FlagProvenance {
	out := make([]FlagProvenance, 0, len(flagProvenanceOrder))
	for _, env := range flagProvenanceOrder {
		if ms, ok := flagProvenanceRetired[env]; ok {
			out = append(out, FlagProvenance{Env: env, Unset: "retired(" + ms + ")", Retired: true})
			continue
		}
		resolve, ok := flagResolvedState[env]
		if !ok {
			// Unreachable in a built binary — TestFlagProvenanceTableIsResolvable
			// fails first — but a table row with no resolver would otherwise
			// stamp an empty label, which is the silent half of this defect.
			out = append(out, FlagProvenance{Env: env, Unset: "unset(?)"})
			continue
		}
		out = append(out, FlagProvenance{Env: env, Unset: "unset(" + resolve("") + ")"})
	}
	return out
}

// flagProvenanceExempt lists `GOOPG_*` variables read by this package that a
// plan-provenance line deliberately omits, with the reason. The completeness
// test (`TestFlagProvenanceTableCoversPlannerEnv`) fails on any planner env var
// that is in neither the table nor this map, so a new plan-shaping flag cannot
// be added without a decision about whether artefacts must name it.
var flagProvenanceExempt = map[string]string{
	"GOOPG_ROUTINE_LOG":        "diagnostic only: logs calls whose function the planner and the executor choose differently",
	"GOOPG_PGSHAPED_DP_TRACE":  "diagnostic only: emits the enumeration trace, never changes a chosen plan",
	"GOOPG_NLI_COSTGATE_DEBUG": "diagnostic only: logs the NLI cost-gate decision, never changes it",
	"GOOPG_NLI_CENSUS":         "diagnostic only: counts which route built each NestedLoopIndexJoin, never changes which one is built",
	"GOOPG_GEQO_TRACE":         "diagnostic only: prints each GEQO tour and its worth (M0146-0214), never changes a draw or a worth",
	"GOOPG_GEQO_TRACE_EVAL":    "diagnostic only: selects which GEQO evaluation's join rels GOOPG_GEQO_TRACE prints, never changes a plan",
}

// shellSingleQuote quotes s for POSIX sh. The labels are ASCII today, but a
// generated file that a gate SOURCES must not be able to execute anything.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RenderFlagProvenanceEnv renders the table as the shell fragment the gates
// source (`scripts/planner-flags.env`). It is the single writer: both
// `cmd/gen-planner-flag-labels` and the test that guards the checked-in file
// call this, so the file on disk can never drift from the Go defaults without
// the test noticing.
//
// The format is deliberately dumb — flat assignments plus an ordered name list
// — because the consumers are bash gate scripts that must keep working when Go
// is not installed on the host that reruns an old capture.
func RenderFlagProvenanceEnv() string {
	var b strings.Builder
	b.WriteString("# GENERATED by cmd/gen-planner-flag-labels — DO NOT EDIT.\n")
	b.WriteString("#\n")
	b.WriteString("# Regenerate with:  go run ./cmd/gen-planner-flag-labels > scripts/planner-flags.env\n")
	b.WriteString("#\n")
	b.WriteString("# The unset-labels below are computed from the planner's own default\n")
	b.WriteString("# resolvers (internal/planner/flaglabels.go), so a flipped default that is\n")
	b.WriteString("# not regenerated here fails TestFlagProvenanceEnvIsGenerated. Two mis-stamped\n")
	b.WriteString("# artefact generations (M0125-0005, M0127-P5.9) are why this is not a printf.\n")
	b.WriteString("\n")

	tbl := FlagProvenanceTable()
	names := make([]string, 0, len(tbl))
	for _, f := range tbl {
		names = append(names, f.Env)
	}
	fmt.Fprintf(&b, "GOOPG_PLANNER_FLAG_VARS=%s\n", shellSingleQuote(strings.Join(names, " ")))
	for _, f := range tbl {
		fmt.Fprintf(&b, "GOOPG_PLANNER_FLAG_LABEL_%s=%s\n", f.Env, shellSingleQuote(f.Unset))
		if f.Retired {
			fmt.Fprintf(&b, "GOOPG_PLANNER_FLAG_RETIRED_%s=1\n", f.Env)
		}
	}
	return b.String()
}

// FlagProvenanceExemptNames returns the exempt variable names, sorted. Test
// helper kept next to the map so the two cannot drift.
func FlagProvenanceExemptNames() []string {
	out := make([]string, 0, len(flagProvenanceExempt))
	for k := range flagProvenanceExempt {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
