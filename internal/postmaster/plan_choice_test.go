package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// TestPlanChoice: the first five plans are custom, then the generic one is taken unless
// it costs more than the average custom one with its planning (choose_custom_plan).
func TestPlanChoice(t *testing.T) {
	settings := optimizer.DefaultPlannerSettings()
	run := func(c *planChoice, mode string, matter bool, n optimizer.Node, times int) (generic, custom int) {
		for range times {
			_, err := c.plan(mode, settings, func() bool { return matter },
				func() (optimizer.Node, error) { return n, nil },
				func() (optimizer.Node, error) { return n, nil })
			if err != nil {
				t.Fatal(err)
			}
		}
		g, cu := c.counts()
		return int(g), int(cu)
	}
	for _, tc := range []struct {
		name            string
		params          int
		mode            string
		matter          bool
		node            optimizer.Node
		generic, custom int
	}{
		{"same cost", 1, "auto", true, &optimizer.Result{}, 2, 5},
		{"no parameters", 0, "auto", true, &optimizer.Result{}, 7, 0},
		{"forced generic", 1, "force_generic_plan", true, &optimizer.Result{}, 7, 0},
		{"forced custom", 1, "force_custom_plan", true, &optimizer.Result{}, 0, 7},
		{"an UPDATE has no cost", 1, "auto", true, &optimizer.Update{Child: &optimizer.Result{}}, 0, 7},
		{"an UPDATE with one possible plan", 1, "auto", false, &optimizer.Update{Child: &optimizer.Result{}}, 2, 5},
	} {
		if g, c := run(newPlanChoice(tc.params), tc.mode, tc.matter, tc.node, 7); g != tc.generic || c != tc.custom {
			t.Errorf("%s: %d generic, %d custom, want %d and %d", tc.name, g, c, tc.generic, tc.custom)
		}
	}
	c := newPlanChoice(1)
	for range 7 {
		c.noteShared("auto")
	}
	if g, cu := c.counts(); g != 2 || cu != 5 {
		t.Errorf("shared: %d generic, %d custom", g, cu)
	}
}

func TestCountParamRefs(t *testing.T) {
	for query, want := range map[string]int{
		`SELECT $1, $2, $1`: 3, `SELECT '$1', "$2", $$ $3 $$, a$4 -- $5`: 0,
		`UPDATE t SET a = $1 /* $2 */ WHERE b = $10`: 2,
	} {
		if got := countParamRefs(query); got != want {
			t.Errorf("%s: %d, want %d", query, got, want)
		}
	}
}
