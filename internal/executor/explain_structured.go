package executor

// EXPLAIN (FORMAT JSON, XML and YAML). The plan is walked once, by the text renderer;
// here its lines become the properties that ExplainNode (explain.c) writes in the
// structured formats, where a count that the text leaves out as zero is shown too.

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// explainGroup is a labeled group: its properties in the order of the output. A value is
// a string, an explainNumber (written without quotes, booleans too), a []string, a
// [][]string (ExplainPropertyListNested), an explainGroup or an explainList.
type explainGroup []explainProp

type explainProp struct {
	key string
	val any
}

type explainNumber string

// explainList is an unlabeled group of groups; element is the XML tag of one.
type explainList struct {
	element string
	groups  []explainGroup
}

func (g explainGroup) index(key string) int {
	return slices.IndexFunc(g, func(p explainProp) bool { return p.key == key })
}

func (g explainGroup) get(key string) any {
	if i := g.index(key); i >= 0 {
		return g[i].val
	}
	return nil
}

func (g explainGroup) text(key string) string {
	s, _ := g.get(key).(string)
	return s
}

func (g *explainGroup) add(key string, val any) {
	*g = append(*g, explainProp{key, val})
}

// addAfter adds a property behind the last one of the keys, unless it is there.
func (g *explainGroup) addAfter(key string, val any, behind ...string) {
	if g.index(key) >= 0 {
		return
	}
	at := -1
	for _, k := range behind {
		at = max(at, g.index(k))
	}
	if at < 0 {
		g.add(key, val)
		return
	}
	*g = slices.Insert(*g, at+1, explainProp{key, val})
}

// conflictExplainLines is the part of show_modifytable_info for ON CONFLICT; stats is nil
// without ANALYZE.
func conflictExplainLines(n optimizer.Node, indent string, stats nodeStatsTable, rows *[]Row, reg *subPlanReg) {
	ins, ok := n.(*optimizer.Insert)
	if !ok || ins.OnConflict == nil {
		return
	}
	line := func(key, value string) { *rows = append(*rows, Row{NewStringDatum(indent + key + ": " + value)}) }
	oc := ins.OnConflict
	if oc.Action == optimizer.OnConflictActionNothing {
		line("Conflict Resolution", "NOTHING")
	} else {
		line("Conflict Resolution", "UPDATE")
	}
	if !oc.AllArbiters {
		for _, idx := range []*catalog.Index{oc.ArbiterIndex, oc.ExclusionArbiter} {
			if idx != nil {
				line("Conflict Arbiter Indexes", idx.Name)
				break
			}
		}
	}
	s := stats[n]
	if oc.UpdateWhere != nil {
		alias := ins.Alias
		if alias == "" {
			alias = ins.Table.Name
		}
		if reg.boundaryKeyName == nil {
			reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
		}
		where, ok := optimizer.CloneExprReplacingColumnRefs(oc.UpdateWhere, func(c *optimizer.ColumnRef) optimizer.Expr {
			named, rel := *c, alias
			if c.Index >= len(ins.Table.Columns) {
				rel = "excluded"
			}
			reg.boundaryKeyName[&named] = pgQuoteIdent(rel) + "." + pgQuoteIdent(c.Name)
			return &named
		})
		if ok {
			line("Conflict Filter", qualText(where, reg, true))
		}
		if s != nil && s.conflicts.filtered > 0 {
			line("Rows Removed by Conflict Filter", strconv.FormatInt(s.conflicts.filtered, 10))
		}
	}
	if s == nil {
		return
	}
	source := int64(0)
	if in := hashInputStats(ins.Source, stats); in != nil {
		source = in.rowsOut
	}
	line("Tuples Inserted", strconv.FormatInt(source-s.conflicts.rows, 10))
	line("Conflicting Tuples", strconv.FormatInt(s.conflicts.rows, 10))
}

func explainStructuredFormat(f parser.ExplainFormat) bool {
	return f == parser.ExplainFormatJSON || f == parser.ExplainFormatXML || f == parser.ExplainFormatYAML
}

// explainPlanNode is a node while its lines are read.
type explainPlanNode struct {
	props    explainGroup
	column   int // of its detail lines
	children []explainGroup
	open     []*explainPlanNode
	buffers  explainBuffers
	workers  []explainGroup
	used     []explainBuffers // by the workers
	target   *explainGroup // the "Target Table" the next lines belong to
	targets  []*explainGroup
	sets     []explainGroup // Grouping Sets
	setsAt   int
}

type explainBuffers struct {
	counts, times map[string]string
	wal           map[string]string
	memory        explainGroup
}

type explainStructure struct {
	opts   parser.ExplainOptions
	timing bool // TIMING
	io     bool // track_io_timing
}

var (
	explainSubplanLine = regexp.MustCompile(`^(?:(InitPlan|SubPlan) \d+|CTE )`)
	explainTargetLine  = regexp.MustCompile(`^(?:Foreign )?(?:Insert|Update|Delete|Merge) on `)
	explainNodeCosts   = regexp.MustCompile(`  \(cost=([\d.]+)\.\.([\d.]+) rows=(\d+) width=(\d+)\)`)
	explainNodeActual  = regexp.MustCompile(`actual (?:time=([\d.]+)\.\.([\d.]+) )?rows=([\d.]+) loops=(\d+)`)
	explainWorkerLine  = regexp.MustCompile(`^Worker (\d+):  `)
	explainNumeric     = regexp.MustCompile(`^\d+(?:\.\d+)?$`)
)

// plan makes the "Plan" group of the lines of the text format.
func (s explainStructure) plan(lines []string) explainGroup {
	if len(lines) == 0 {
		return nil
	}
	root := &explainPlanNode{column: 2}
	s.nodeLine(root, lines[0], "", "")
	stack := []*explainPlanNode{root}
	pop := func(column int) *explainPlanNode {
		for len(stack) > 1 && stack[len(stack)-1].column > column {
			s.finish(stack[len(stack)-2], stack[len(stack)-1])
			stack = stack[:len(stack)-1]
		}
		return stack[len(stack)-1]
	}
	subplan := ""
	for _, line := range lines[1:] {
		text := strings.TrimLeft(line, " ")
		column := len(line) - len(text)
		if label, ok := strings.CutPrefix(text, "->  "); ok {
			if subplan != "" {
				column -= 2
			}
			parent := pop(column)
			n := &explainPlanNode{column: len(line) - len(text) + 6}
			s.nodeLine(n, label, explainRelationship(parent, subplan), subplan)
			parent.open = append(parent.open, n)
			subplan = ""
			stack = append(stack, n)
			continue
		}
		if m := explainSubplanLine.FindStringSubmatch(text); m != nil {
			pop(column)
			subplan = text
			continue
		}
		s.detail(stack[len(stack)-1], text, column)
	}
	pop(0)
	s.finish(nil, root)
	return root.props
}

// explainRelationship is the "Parent Relationship" of the next child of n.
func explainRelationship(n *explainPlanNode, subplan string) string {
	switch {
	case strings.HasPrefix(subplan, "SubPlan"):
		return "SubPlan"
	case subplan != "":
		return "InitPlan"
	}
	switch n.props.text("Node Type") {
	case "Append", "Merge Append", "BitmapAnd", "BitmapOr":
		return "Member"
	case "Subquery Scan":
		return "Subquery"
	}
	for _, c := range n.open {
		if c.props.text("Parent Relationship") == "Outer" {
			return "Inner"
		}
	}
	return "Outer"
}

// nodeLine reads the line that opens a node.
func (s explainStructure) nodeLine(n *explainPlanNode, line, relationship, subplan string) {
	label := line
	costs := explainNodeCosts.FindStringSubmatchIndex(line)
	actual := []string(nil)
	never := strings.HasSuffix(line, " (never executed)")
	if i := strings.LastIndex(line, " (actual "); i >= 0 {
		if actual = explainNodeActual.FindStringSubmatch(line[i:]); actual != nil {
			label = line[:i]
		}
	} else if never {
		label = strings.TrimSuffix(line, " (never executed)")
	}
	if costs != nil {
		label = line[:costs[0]]
	}
	label, parallel := strings.CutPrefix(label, "Parallel ")
	label, async := strings.CutPrefix(label, "Async ")
	kind, more := explainNodeKind(label)
	n.props = kind
	if relationship != "" {
		n.props.add("Parent Relationship", relationship)
	}
	if subplan != "" {
		n.props.add("Subplan Name", subplan)
	}
	n.props.add("Parallel Aware", explainBool(parallel))
	n.props.add("Async Capable", explainBool(async))
	n.props = append(n.props, more...)
	if costs != nil {
		for i, key := range []string{"Startup Cost", "Total Cost", "Plan Rows", "Plan Width"} {
			n.props.add(key, explainNumber(line[costs[2*i+2]:costs[2*i+3]]))
		}
	}
	if never {
		if s.timing {
			n.props.add("Actual Startup Time", explainNumber("0.000"))
			n.props.add("Actual Total Time", explainNumber("0.000"))
		}
		n.props.add("Actual Rows", explainNumber("0"))
		n.props.add("Actual Loops", explainNumber("0"))
	} else if actual != nil {
		n.props = append(n.props, explainActual(actual)...)
	}
	n.props.add("Disabled", explainBool(false))
}

func explainActual(m []string) (g explainGroup) {
	for i, key := range []string{"Actual Startup Time", "Actual Total Time", "Actual Rows", "Actual Loops"} {
		if m[i+1] != "" {
			g.add(key, explainNumber(m[i+1]))
		}
	}
	return g
}

func explainBool(b bool) explainNumber { return explainNumber(strconv.FormatBool(b)) }

var explainJoinTypes = []string{"Left", "Full", "Right Semi", "Right Anti", "Right", "Semi", "Anti"}

// explainNodeKind splits the label of a node: what precedes "Parent Relationship", and the
// properties of the relation, index or join, which follow it.
func explainNodeKind(label string) (kind, more explainGroup) {
	for _, op := range []string{"Insert", "Update", "Delete", "Merge"} {
		if target, ok := strings.CutPrefix(label, op+" on "); ok {
			return explainGroup{{"Node Type", "ModifyTable"}, {"Operation", op}}, explainScanTarget("Relation Name", target)
		}
		if target, ok := strings.CutPrefix(label, "Foreign "+op+" on "); ok {
			return explainGroup{{"Node Type", "Foreign Scan"}, {"Operation", op}}, explainScanTarget("Relation Name", target)
		}
	}
	if rest, ok := strings.CutPrefix(label, "Foreign Scan"); ok {
		target, _ := strings.CutPrefix(rest, " on ")
		return explainGroup{{"Node Type", "Foreign Scan"}, {"Operation", "Select"}}, explainScanTarget("Relation Name", target)
	}
	partial, agg := "Simple", label
	for _, mode := range []string{"Partial", "Finalize"} {
		if rest, ok := strings.CutPrefix(label, mode+" "); ok {
			partial, agg = mode, rest
		}
	}
	for name, strategy := range map[string]string{"Aggregate": "Plain", "GroupAggregate": "Sorted", "HashAggregate": "Hashed", "MixedAggregate": "Mixed"} {
		if agg == name {
			return explainGroup{{"Node Type", "Aggregate"}, {"Strategy", strategy}, {"Partial Mode", partial}}, nil
		}
	}
	for name, strategy := range map[string]string{"SetOp ": "Sorted", "HashSetOp ": "Hashed"} {
		if command, ok := strings.CutPrefix(label, name); ok {
			return explainGroup{{"Node Type", "SetOp"}, {"Strategy", strategy}}, explainGroup{{"Command", command}}
		}
	}
	for _, method := range []string{"Nested Loop", "Hash", "Merge"} {
		rest, ok := strings.CutPrefix(label, method+" ")
		if label == "Nested Loop" && method == label {
			rest, ok = "", true
		}
		if !ok || method == "Merge" && rest == "Append" {
			continue
		}
		name := strings.TrimSuffix(method+" Join", "Loop Join")
		if method == "Nested Loop" {
			name = method
		}
		if rest == "Join" || rest == "" {
			return explainGroup{{"Node Type", name}}, explainGroup{{"Join Type", "Inner"}}
		}
		for _, t := range explainJoinTypes {
			if rest == t+" Join" {
				return explainGroup{{"Node Type", name}}, explainGroup{{"Join Type", t}}
			}
		}
	}
	for _, scan := range []string{"Index Only Scan", "Index Scan"} {
		rest, ok := strings.CutPrefix(label, scan)
		if !ok {
			continue
		}
		rest, backward := strings.CutPrefix(rest, " Backward")
		direction := "Forward"
		if backward {
			direction = "Backward"
		}
		more = explainGroup{{"Scan Direction", direction}}
		if rest, ok := strings.CutPrefix(rest, " using "); ok {
			index, target := explainCutIdent(rest)
			more.add("Index Name", index)
			more = append(more, explainScanTarget("Relation Name", strings.TrimPrefix(target, " on "))...)
		}
		return explainGroup{{"Node Type", scan}}, more
	}
	if index, ok := strings.CutPrefix(label, "Bitmap Index Scan on "); ok {
		index, _ = explainCutIdent(index)
		return explainGroup{{"Node Type", "Bitmap Index Scan"}}, explainGroup{{"Index Name", index}}
	}
	for scan, tag := range explainScanTags {
		if target, ok := strings.CutPrefix(label, scan+" on "); ok {
			return explainGroup{{"Node Type", scan}}, explainScanTarget(tag, target)
		}
	}
	return explainGroup{{"Node Type", label}}, nil
}

// explainScanTags are the other scans and the name of their target (ExplainTargetRel);
// a subquery and VALUES have an alias only.
var explainScanTags = map[string]string{
	"Seq Scan": "Relation Name", "Sample Scan": "Relation Name", "Bitmap Heap Scan": "Relation Name",
	"Tid Scan": "Relation Name", "Tid Range Scan": "Relation Name", "Function Scan": "Function Name",
	"Table Function Scan": "Table Function Name", "CTE Scan": "CTE Name", "WorkTable Scan": "CTE Name",
	"Named Tuplestore Scan": "Tuplestore Name", "Subquery Scan": "", "Values Scan": "",
}

// explainScanTarget reads `schema.name alias`, where schema and alias can be missing.
func explainScanTarget(tag, target string) (g explainGroup) {
	if target == "" {
		return nil
	}
	name, rest := explainCutIdent(target)
	schema := ""
	if after, ok := strings.CutPrefix(rest, "."); ok {
		schema = name
		name, rest = explainCutIdent(after)
	}
	alias := name
	if after, ok := strings.CutPrefix(rest, " "); ok {
		alias, _ = explainCutIdent(after)
	}
	if tag != "" {
		g.add(tag, name)
		if schema != "" {
			g.add("Schema", schema)
		}
	}
	g.add("Alias", alias)
	return g
}

// explainCutIdent reads an identifier, quoted if necessary, off s.
func explainCutIdent(s string) (ident, rest string) {
	if !strings.HasPrefix(s, `"`) {
		if i := strings.IndexAny(s, ". "); i >= 0 {
			return s[:i], s[i:]
		}
		return s, ""
	}
	for i := 1; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}
		if i+1 < len(s) && s[i+1] == '"' {
			i++
			continue
		}
		return strings.ReplaceAll(s[1:i], `""`, `"`), s[i+1:]
	}
	return s, ""
}

// detail reads a line below that of the node.
func (s explainStructure) detail(n *explainPlanNode, line string, column int) {
	if explainTargetLine.MatchString(line) {
		_, target, _ := strings.Cut(line, " on ")
		g := explainScanTarget("Relation Name", target)
		n.target = &g
		n.targets = append(n.targets, n.target)
		return
	}
	if m := explainWorkerLine.FindStringSubmatch(line); m != nil {
		n.workers = append(n.workers, explainGroup{{"Worker Number", explainNumber(m[1])}})
		n.used = append(n.used, explainBuffers{})
		line = line[len(m[0]):]
	} else if len(n.workers) == 0 || column <= n.column {
		key, value, _ := strings.Cut(line, ": ")
		if n.target != nil && column > n.column {
			n.target.add(key, explainValue(value))
			return
		}
		s.property(n, key, value, column)
		return
	}
	w := &n.workers[len(n.workers)-1]
	if m := explainNodeActual.FindStringSubmatch(line); m != nil {
		*w = append(*w, explainActual(m)...)
		return
	}
	key, value, _ := strings.Cut(line, ": ")
	switch key {
	case "Buffers":
		n.used[len(n.used)-1].counts = explainPairs(value)
	case "I/O Timings":
		n.used[len(n.used)-1].times = explainPairs(value)
	default:
		*w = append(*w, explainInfo(key, value)...)
	}
}

func (s explainStructure) property(n *explainPlanNode, key, value string, column int) {
	switch key {
	case "Disabled":
		n.props[n.props.index("Disabled")].val = explainBool(true)
	case "Group Key", "Hash Key", "Sort Key":
		aggregate := n.props.text("Node Type") == "Aggregate"
		if !aggregate {
			n.props.add(key, explainSplitList(value))
			return
		}
		n.groupingSet(key, value, column)
	case "Output", "Presorted Key", "Conflict Arbiter Indexes":
		n.props.add(key, explainSplitList(value))
	case "Buffers":
		n.buffers.counts = explainPairs(value)
	case "I/O Timings":
		n.buffers.times = explainPairs(value)
	case "WAL":
		n.buffers.wal = explainPairs(value)
	case "Memory":
		pairs := explainPairs("memory " + strings.ReplaceAll(value, "kB", ""))
		n.buffers.memory = explainGroup{{"Memory Used", explainNumber(pairs["memory used"])}, {"Memory Allocated", explainNumber(pairs["memory allocated"])}}
	default:
		n.props = append(n.props, explainInfo(key, value)...)
	}
}

// groupingSet collects the key lines of an aggregate: without grouping sets there is
// one "Group Key" (finish).
func (n *explainPlanNode) groupingSet(key, value string, column int) {
	if len(n.sets) == 0 {
		n.setsAt = len(n.props)
	}
	if key == "Sort Key" {
		n.sets = append(n.sets, explainGroup{{key, explainSplitList(value)}})
		return
	}
	keys := []string{}
	if value != "()" {
		keys = explainSplitList(value)
	}
	if k := len(n.sets); k > 0 && key == "Group Key" {
		last := &n.sets[k-1]
		if i := last.index("Group Keys"); i >= 0 {
			(*last)[i].val = append((*last)[i].val.([][]string), keys)
			return
		} else if column > n.column {
			last.add("Group Keys", [][]string{keys})
			return
		}
	}
	n.sets = append(n.sets, explainGroup{{key + "s", [][]string{keys}}})
}

// explainInfo is the properties that stand for one line of the text format.
func explainInfo(key, value string) (g explainGroup) {
	fields := explainFields(key + ": " + value)
	number := func(name, field string) {
		v, _, _ := strings.Cut(strings.TrimSuffix(fields[field], "kB"), " ")
		if v == "" {
			v = "0"
		}
		g.add(name, explainNumber(v))
	}
	switch key {
	case "Sort Method":
		g.add("Sort Method", fields["Sort Method"])
		for _, space := range []string{"Memory", "Disk"} {
			if fields[space] != "" {
				number("Sort Space Used", space)
				g.add("Sort Space Type", space)
			}
		}
	case "Buckets":
		original := func(name, field string) {
			_, v, ok := strings.Cut(fields[field], "(originally ")
			if !ok {
				v = fields[field]
			}
			g.add(name, explainNumber(strings.TrimSuffix(v, ")")))
		}
		number("Hash Buckets", "Buckets")
		original("Original Hash Buckets", "Buckets")
		number("Hash Batches", "Batches")
		original("Original Hash Batches", "Batches")
		number("Peak Memory Usage", "Memory Usage")
	case "Planned Partitions", "Batches":
		if fields["Planned Partitions"] != "" {
			number("Planned Partitions", "Planned Partitions")
		}
		if fields["Batches"] != "" {
			number("HashAgg Batches", "Batches")
			number("Peak Memory Usage", "Memory Usage")
			number("Disk Usage", "Disk Usage")
		}
	case "Hits":
		for _, k := range []string{"Hits", "Misses", "Evictions", "Overflows"} {
			number("Cache "+k, k)
		}
		number("Peak Memory Usage", "Memory Usage")
	case "Storage":
		g.add("Storage", fields["Storage"])
		number("Maximum Storage", "Maximum Storage")
	case "Heap Blocks":
		pairs := explainPairs("heap " + value)
		for name, k := range map[string]string{"Exact Heap Blocks": "heap exact", "Lossy Heap Blocks": "heap lossy"} {
			if pairs[k] == "" {
				pairs[k] = "0"
			}
			g.add(name, explainNumber(pairs[k]))
		}
		slices.SortFunc(g, func(a, b explainProp) int { return strings.Compare(a.key, b.key) })
	case "Sampling":
		value, seed, repeatable := strings.Cut(value, " REPEATABLE (")
		method, args, _ := strings.Cut(value, " (")
		g.add("Sampling Method", method)
		g.add("Sampling Parameters", explainSplitList(strings.TrimSuffix(args, ")")))
		if repeatable {
			g.add("Repeatable Seed", strings.TrimSuffix(seed, ")"))
		}
	case "Tuples":
		pairs := explainPairs("tuples " + value)
		for _, k := range []string{"inserted", "updated", "deleted", "skipped"} {
			v := pairs["tuples "+k]
			if v == "" {
				v = "0"
			}
			g.add("Tuples "+strings.ToUpper(k[:1])+k[1:], explainNumber(v))
		}
	default:
		if strings.HasSuffix(key, "Cond") || strings.HasSuffix(key, "Key") || strings.HasSuffix(key, "Filter") && !strings.HasPrefix(key, "Rows") {
			g.add(key, value)
		} else {
			g.add(key, explainValue(value))
		}
	}
	return g
}

func explainValue(v string) any {
	if v == "true" || v == "false" || explainNumeric.MatchString(v) {
		return explainNumber(v)
	}
	return v
}

// explainFields splits `A: 1  B: 2`.
func explainFields(line string) map[string]string {
	fields := map[string]string{}
	for _, f := range strings.Split(line, "  ") {
		k, v, _ := strings.Cut(f, ": ")
		fields[k] = v
	}
	return fields
}

// explainPairs reads `shared hit=1 read=2, temp read=3`.
func explainPairs(line string) map[string]string {
	pairs, group := map[string]string{}, ""
	for _, f := range strings.Fields(strings.ReplaceAll(line, ",", " ")) {
		if k, v, ok := strings.Cut(f, "="); ok {
			pairs[group+" "+k] = v
		} else {
			group = f
		}
	}
	return pairs
}

// explainSplitList splits at the commas outside of quotes and brackets.
func explainSplitList(s string) []string {
	var out []string
	depth, start := 0, 0
	quote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '(' || c == '[':
			depth++
		case c == ')' || c == ']':
			depth--
		case c == ',' && depth == 0:
			out = append(out, s[start:i])
			start = i + 1
			if start < len(s) && s[start] == ' ' {
				start++
			}
		}
	}
	return append(out, s[start:])
}

// finish adds what the text format leaves out and hands the node to its parent.
func (s explainStructure) finish(parent, n *explainPlanNode) {
	if len(n.sets) > 0 {
		keys := explainProp{"Grouping Sets", explainList{"Grouping Set", n.sets}}
		if one, ok := n.sets[0].get("Group Keys").([][]string); ok && len(n.sets) == 1 && len(one) == 1 && len(one[0]) > 0 && len(n.sets[0]) == 1 {
			keys = explainProp{"Group Key", one[0]}
		}
		n.props = slices.Insert(n.props, n.setsAt, keys)
	}
	zero := explainNumber("0")
	node := n.props.text("Node Type")
	switch node {
	case "Gather":
		n.props.addAfter("Single Copy", explainBool(false), "Workers Launched", "Workers Planned")
	case "Aggregate":
		if strategy := n.props.text("Strategy"); s.costs() && (strategy == "Hashed" || strategy == "Mixed") {
			n.props.addAfter("Planned Partitions", zero, "Disabled", "Output", "Group Key", "Grouping Sets", "Filter")
		}
	}
	if s.opts.Analyze {
		s.counts(n, node)
	}
	n.props = append(n.props, s.usage(n.buffers)...)
	if len(n.workers) > 0 {
		blocks := s
		blocks.opts.Wal, blocks.opts.Memory = false, false
		for i, w := range n.workers {
			if s.opts.Verbose && w.index("Actual Loops") >= 0 {
				n.workers[i] = append(w, blocks.usage(n.used[i])...)
			}
		}
		n.props.add("Workers", explainList{"Worker", n.workers})
	}
	if len(n.targets) > 0 {
		list := explainList{element: "Target Table"}
		for _, t := range n.targets {
			list.groups = append(list.groups, *t)
		}
		n.props.addAfter("Target Tables", list, "Disabled", "Output")
	}
	if node == "Append" || node == "Merge Append" {
		removed := n.props.get("Subplans Removed")
		if i := n.props.index("Subplans Removed"); i >= 0 {
			n.props = slices.Delete(n.props, i, i+1)
		} else {
			removed = zero
		}
		n.props.add("Subplans Removed", removed)
	}
	for _, c := range n.open {
		n.children = append(n.children, c.props)
	}
	if len(n.children) > 0 {
		n.props.add("Plans", explainList{"Plan", n.children})
	}
}

func (s explainStructure) costs() bool { return explainShowsCosts(s.opts) }

// counts adds the counters of EXPLAIN ANALYZE that are zero.
func (s explainStructure) counts(n *explainPlanNode, node string) {
	zero := explainNumber("0")
	recheck := "Index Cond"
	switch node {
	case "Bitmap Heap Scan":
		recheck = "Recheck Cond"
	case "Index Scan", "Index Only Scan":
	default:
		recheck = ""
	}
	if recheck != "" && n.props.index(recheck) >= 0 {
		n.props.addAfter("Rows Removed by Index Recheck", zero, recheck)
	}
	if n.props.index("Conflict Filter") >= 0 {
		n.props.addAfter("Rows Removed by Conflict Filter", zero, "Conflict Filter")
	}
	if n.props.index("Join Filter") >= 0 {
		n.props.addAfter("Rows Removed by Join Filter", zero, "Join Filter")
	}
	if n.props.index("Filter") >= 0 {
		n.props.addAfter("Rows Removed by Filter", zero, "Filter", "Planned Partitions", "Disk Usage")
	}
	if node == "Bitmap Heap Scan" {
		n.props.addAfter("Exact Heap Blocks", zero)
		n.props.addAfter("Lossy Heap Blocks", zero, "Exact Heap Blocks")
	}
}

// usage is show_buffer_usage and show_wal_usage.
func (s explainStructure) usage(b explainBuffers) (g explainGroup) {
	number := func(name string, from map[string]string, key, zero string) {
		v := from[key]
		if v == "" {
			v = zero
		}
		g.add(name, explainNumber(v))
	}
	if s.opts.Buffers && (s.opts.Analyze || b.counts != nil) {
		for _, kind := range []string{"Shared", "Local"} {
			for _, k := range []string{"Hit", "Read", "Dirtied", "Written"} {
				number(kind+" "+k+" Blocks", b.counts, strings.ToLower(kind+" "+k), "0")
			}
		}
		number("Temp Read Blocks", b.counts, "temp read", "0")
		number("Temp Written Blocks", b.counts, "temp written", "0")
		if s.io {
			for _, kind := range []string{"Shared", "Local", "Temp"} {
				for _, k := range []string{"Read", "Write"} {
					number(kind+" I/O "+k+" Time", b.times, strings.ToLower(kind+" "+k), "0.000")
				}
			}
		}
	}
	if s.opts.Wal && s.opts.Analyze {
		number("WAL Records", b.wal, " records", "0")
		number("WAL FPI", b.wal, " fpi", "0")
		number("WAL Bytes", b.wal, " bytes", "0")
		number("WAL Buffers Full", b.wal, " full", "0")
	}
	if s.opts.Memory && s.opts.Analyze && b.memory == nil {
		b.memory = explainGroup{{"Memory Used", explainNumber("0")}, {"Memory Allocated", explainNumber("0")}}
	}
	return append(g, b.memory...)
}

// structure replaces the lines of the text format by the output in opts.Format
// (ExplainOnePlan).
func (o *explainOp) structure(ctx *Context, opts parser.ExplainOptions, summary bool, planNs, execNs int64) {
	lines := make([]string, len(o.rows))
	for i, r := range o.rows {
		lines[i] = r[0].StringValue()
	}
	s := explainStructure{opts: opts, timing: !opts.Set.Timing || opts.Timing}
	s.io = ctx.Activity != nil && ctx.Activity.TrackIOTiming(ctx.ProcNum)
	query := explainGroup{{"Plan", s.plan(lines)}}
	if opts.Settings {
		settings := explainGroup{}
		if ctx.ExplainSettings != nil {
			for _, v := range ctx.ExplainSettings() {
				settings.add(v.Name, v.Value)
			}
		}
		query.add("Settings", settings)
	}
	if opts.Buffers {
		// The planner reads no blocks.
		query.add("Planning", s.usage(explainBuffers{counts: map[string]string{}, memory: explainGroup{}}))
	}
	ms := func(ns int64) explainNumber { return explainNumber(strconv.FormatFloat(nsToMs(ns), 'f', 3, 64)) }
	if summary {
		query.add("Planning Time", ms(planNs))
	}
	if opts.Analyze {
		query.add("Triggers", explainList{element: "Trigger"})
	}
	if s.costs() {
		if g := explainJITGroup(ctx.jit, opts.Analyze && s.timing); g != nil {
			query.add("JIT", g)
		}
	}
	if opts.Analyze && summary {
		query.add("Execution Time", ms(execNs))
	}
	o.rows = []Row{{NewStringDatum(renderExplainGroup(opts.Format, query))}}
}

// explainInnerUnique is the inner_unique of a join node: explain.c prints it in
// text only with VERBOSE and if it is true.
func explainInnerUnique(n optimizer.Node) (unique, isJoin bool) {
	switch j := n.(type) {
	case *optimizer.Join:
		return j.InnerUnique, true
	case *optimizer.NestedLoopIndexJoin:
		return j.InnerUnique, true
	}
	return false, false
}
