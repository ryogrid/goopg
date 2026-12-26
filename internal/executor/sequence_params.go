package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// seqParams is Form_pg_sequence with the counter of the sequence.
type seqParams struct {
	dataType                          string
	increment, min, max, start, cache int64
	cycle                             bool
	last                              int64
	called                            bool
	counterUnknown                    bool // see seqState.fromColumn
}

func seqParamError(format string, args ...any) error {
	return &ExecError{Code: "22023", Message: fmt.Sprintf(format, args...)}
}

// newSeqParams returns the parameters of a new sequence with the options s.
func newSeqParams(s *parser.AlterSequenceStmt) (seqParams, error) {
	p := seqParams{dataType: "bigint", increment: 1, cache: 1}
	return p, p.apply(s, true)
}

// apply is init_params: it changes p by the options of CREATE SEQUENCE (init)
// or ALTER SEQUENCE.
func (p *seqParams) apply(s *parser.AlterSequenceStmt, init bool) error {
	resetMin, resetMax := false, false
	if s.DataType != "" {
		if !init {
			// Limits that are those of the old type become those of the new.
			lowest, highest := seqTypeBounds(p.dataType)
			resetMin, resetMax = p.min == lowest, p.max == highest
		}
		p.dataType = canonSeqType(s.DataType)
	}
	lowest, highest := seqTypeBounds(p.dataType)
	if s.Increment != nil {
		if p.increment = *s.Increment; p.increment == 0 {
			return seqParamError("INCREMENT must not be zero")
		}
	}
	if s.Cycle || s.NoCycle {
		p.cycle = s.Cycle
	}
	switch {
	case s.MaxValue != nil:
		p.max = *s.MaxValue
	case init || s.NoMaxValue || resetMax:
		p.max = highest
		if p.increment < 0 && !resetMax {
			p.max = -1
		}
	}
	if p.max < lowest || p.max > highest {
		return seqParamError("MAXVALUE (%d) is out of range for sequence data type %s", p.max, p.dataType)
	}
	switch {
	case s.MinValue != nil:
		p.min = *s.MinValue
	case init || s.NoMinValue || resetMin:
		p.min = lowest
		if p.increment > 0 && !resetMin {
			p.min = 1
		}
	}
	if p.min < lowest || p.min > highest {
		return seqParamError("MINVALUE (%d) is out of range for sequence data type %s", p.min, p.dataType)
	}
	if p.min >= p.max {
		return seqParamError("MINVALUE (%d) must be less than MAXVALUE (%d)", p.min, p.max)
	}
	if s.StartWith != nil {
		p.start = *s.StartWith
	} else if init {
		if p.start = p.min; p.increment < 0 {
			p.start = p.max
		}
	}
	if p.start < p.min {
		return seqParamError("START value (%d) cannot be less than MINVALUE (%d)", p.start, p.min)
	}
	if p.start > p.max {
		return seqParamError("START value (%d) cannot be greater than MAXVALUE (%d)", p.start, p.max)
	}
	if s.RestartWith != nil {
		p.last, p.called, p.counterUnknown = *s.RestartWith, false, false
	} else if s.Restart || init {
		p.last, p.called, p.counterUnknown = p.start, false, false
	}
	if !p.counterUnknown && p.last < p.min {
		return seqParamError("RESTART value (%d) cannot be less than MINVALUE (%d)", p.last, p.min)
	}
	if !p.counterUnknown && p.last > p.max {
		return seqParamError("RESTART value (%d) cannot be greater than MAXVALUE (%d)", p.last, p.max)
	}
	if s.Cache != nil {
		if p.cache = *s.Cache; p.cache <= 0 {
			return seqParamError("CACHE (%d) must be greater than zero", p.cache)
		}
	}
	return nil
}

func (s *seqState) params() seqParams {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := seqParams{dataType: canonSeqType(s.dataType), increment: s.increment, min: s.min, max: s.max, start: s.start,
		cache: max(s.cache, 1), cycle: s.cycle, last: s.current.Load(), called: s.called.Load(), counterUnknown: s.fromColumn.Load()}
	return p
}

// setParams stores the result of apply. The counter is written only if the
// statement restarts it: nextval may have moved on.
func (s *seqState) setParams(p seqParams, restart bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataType, s.increment, s.min, s.max, s.start, s.cache, s.cycle = p.dataType, p.increment, p.min, p.max, p.start, p.cache, p.cycle
	if restart {
		s.current.Store(p.last)
		s.called.Store(p.called)
		s.fromColumn.Store(false)
	}
}

func registerSequence(name string, p seqParams, dbOid uint32) {
	RegisterSequence(name, p.start, p.increment, p.min, p.max, p.cycle, dbOid)
	SetSequenceCache(name, p.cache, dbOid)
	SetSequenceDataType(name, p.dataType, dbOid)
}

// createSequenceOptions are the options of CREATE SEQUENCE.
func createSequenceOptions(s *parser.CreateSequenceStmt) *parser.AlterSequenceStmt {
	return &parser.AlterSequenceStmt{DataType: s.DataType, Increment: s.Increment, MinValue: s.MinValue, MaxValue: s.MaxValue,
		StartWith: s.Start, Cache: s.Cache, Cycle: s.Cycle}
}

// identityOptions are the options in the definition of an identity column.
func identityOptions(c *parser.ColumnDef) *parser.AlterSequenceStmt {
	s := &parser.AlterSequenceStmt{Name: c.IdentitySequence, SetLogged: c.IdentityLogged, Increment: c.IdentityIncrement,
		MinValue: c.IdentityMin, MaxValue: c.IdentityMax, Cache: c.IdentityCache, Cycle: c.IdentityCycle}
	if c.IdentityHasStart {
		start := c.IdentityStart
		s.StartWith = &start
	}
	return s
}

// optionsOfSequence is sequence_options, for LIKE ... INCLUDING IDENTITY.
func optionsOfSequence(s *seqState) *parser.AlterSequenceStmt {
	p := s.params()
	return &parser.AlterSequenceStmt{Increment: &p.increment, MinValue: &p.min, MaxValue: &p.max, StartWith: &p.start,
		Cache: &p.cache, Cycle: p.cycle}
}

// columnSequenceType is the type of the sequence of a serial or identity column.
func columnSequenceType(column string) string {
	switch strings.ToLower(column) {
	case "bigserial", "serial8", "int8", "bigint":
		return "bigint"
	case "smallserial", "serial2", "int2", "smallint":
		return "smallint"
	}
	return "integer"
}
