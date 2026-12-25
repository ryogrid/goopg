package executor

import (
	"reflect"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// explainedProps are the properties of n in EXPLAIN ANALYZE with the given counters.
func explainedProps(n optimizer.Node, opts parser.ExplainOptions, stats nodeStatsTable, trackIOTiming bool) explainGroup {
	opts.Analyze, opts.Format = true, parser.ExplainFormatJSON
	var rows []Row
	walkPlanAnalyzeFiltered(n, 0, &rows, opts, stats, nil, nil, nil, nil, nil, nil, nil, 0,
		&subPlanReg{rel: newExplainNames(n), cte: collectCTEHoist(n)})
	lines := make([]string, len(rows))
	for i, r := range rows {
		lines[i] = r[0].StringValue()
	}
	return explainStructure{opts: opts, timing: true, io: trackIOTiming}.plan(lines)
}

func TestExplainNodeKind(t *testing.T) {
	for label, want := range map[string]string{
		`Seq Scan on t`:                                 `Node Type=Seq Scan;Relation Name=t;Alias=t`,
		`Seq Scan on public."T ""x""." "a b"`:           `Node Type=Seq Scan;Relation Name=T "x".;Schema=public;Alias=a b`,
		`Index Scan Backward using "I x" on t a`:        `Node Type=Index Scan;Scan Direction=Backward;Index Name=I x;Relation Name=t;Alias=a`,
		`Index Only Scan using i on s.t`:                `Node Type=Index Only Scan;Scan Direction=Forward;Index Name=i;Relation Name=t;Schema=s;Alias=t`,
		`Bitmap Index Scan on "I x"`:                    `Node Type=Bitmap Index Scan;Index Name=I x`,
		`Subquery Scan on "*SELECT* 1"`:                 `Node Type=Subquery Scan;Alias=*SELECT* 1`,
		`Function Scan on pg_catalog.generate_series g`: `Node Type=Function Scan;Function Name=generate_series;Schema=pg_catalog;Alias=g`,
		`Nested Loop`:                                   `Node Type=Nested Loop;Join Type=Inner`,
		`Nested Loop Right Semi Join`:                   `Node Type=Nested Loop;Join Type=Right Semi`,
		`Hash Join`:                                     `Node Type=Hash Join;Join Type=Inner`,
		`Merge Full Join`:                               `Node Type=Merge Join;Join Type=Full`,
		`Merge Append`:                                  `Node Type=Merge Append`,
		`Hash`:                                          `Node Type=Hash`,
		`Finalize GroupAggregate`:                       `Node Type=Aggregate;Strategy=Sorted;Partial Mode=Finalize`,
		`HashSetOp Except All`:                          `Node Type=SetOp;Strategy=Hashed;Command=Except All`,
		`Foreign Scan`:                                  `Node Type=Foreign Scan;Operation=Select`,
		`Foreign Delete on ft`:                          `Node Type=Foreign Scan;Operation=Delete;Relation Name=ft;Alias=ft`,
		`Insert on public.t`:                            `Node Type=ModifyTable;Operation=Insert;Relation Name=t;Schema=public;Alias=t`,
	} {
		kind, more := explainNodeKind(label)
		var got []string
		for _, p := range append(kind, more...) {
			got = append(got, p.key+"="+p.val.(string))
		}
		if s := strings.Join(got, ";"); s != want {
			t.Errorf("%s: %s, want %s", label, s, want)
		}
	}
}

func TestExplainSplitList(t *testing.T) {
	got := explainSplitList(`a, f(b, 1), 'x, y''s', "q, r" DESC, ARRAY[1, 2]`)
	if want := []string{"a", "f(b, 1)", "'x, y''s'", `"q, r" DESC`, "ARRAY[1, 2]"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}
