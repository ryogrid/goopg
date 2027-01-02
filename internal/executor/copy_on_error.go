package executor

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// copyIgnore is COPY FROM ... ON_ERROR ignore: a row that has a value which
// the input function of its column refuses is skipped.
type copyIgnore struct {
	limit   int64 // REJECT_LIMIT, 0 for none
	skipped int64
	silent  bool
	verbose bool
}

// refuseFreeze has the checks of the relation kind for FREEZE. They come when
// the client already sends the data.
func (c *CopyFromExecutor) refuseFreeze() error {
	if !optimizer.CopyFreeze(c.plan.Options) {
		return nil
	}
	switch {
	case c.plan.Table.PartitionMethod != "":
		return &ExecError{Code: "0A000", Message: "cannot perform COPY FREEZE on a partitioned table"}
	case c.plan.Table.ForeignServerName != "":
		return &ExecError{Code: "0A000", Message: "cannot perform COPY FREEZE on a foreign table"}
	}
	// BeginCopyFrom: frozen rows would be visible to a snapshot or a portal
	// the transaction already holds (ThereAreNoReadyPortals); an open cursor
	// refuses the FREEZE. M0150-0143.
	if c.ctx.CursorRows != nil && len(c.ctx.CursorRows()) > 0 {
		return &ExecError{Code: "25000", Message: "cannot perform COPY FREEZE because of prior transaction activity"}
	}
	// BeginCopyFrom: only a table created or truncated in the current
	// subtransaction can take frozen rows. M0150-0038.
	if sess, ok := c.ctx.Session.(*BasicSession); !ok || !sess.NewInCurrentSubxact(c.plan.Table.OID) {
		return &ExecError{Code: "55000", Message: "cannot perform COPY FREEZE because the table was not created or truncated in the current subtransaction"}
	}
	return nil
}

func copyIgnoreFrom(options []parser.CopyOption) *copyIgnore {
	ignore := false
	c := &copyIgnore{}
	for _, o := range options {
		switch strings.ToLower(o.Name) {
		case "on_error":
			ignore = strings.EqualFold(o.Value, "ignore")
		case "reject_limit":
			c.limit, _ = strconv.ParseInt(strings.TrimSpace(o.Value), 10, 64) // checked by the planner
		case "log_verbosity":
			c.silent, c.verbose = strings.EqualFold(o.Value, "silent"), strings.EqualFold(o.Value, "verbose")
		}
	}
	if !ignore {
		return nil
	}
	return c
}

func (i *copyIgnore) reportSkipped(ctx *Context) {
	switch {
	case i == nil || i.skipped == 0 || i.silent:
	case i.skipped == 1:
		ctx.AddNotice("1 row was skipped due to data type incompatibility")
	default:
		ctx.AddNotice(fmt.Sprintf("%d rows were skipped due to data type incompatibility", i.skipped))
	}
}
