package executor

import (
	"slices"

)

// The names of relations and columns in the text of a query. A name can have
// changed since the query was written, and then clash with another one.

// setNames is set_deparse_for_query.
func (q *viewQuery) setNames() {
	q.setRelationNames()
	q.uniqueUsing = slices.ContainsFunc(q.from, dangerousUsing)
	for _, r := range q.from {
		q.setUsingNames(r, nil)
	}
	for _, r := range q.rtes {
		if r.kind == 'j' {
			q.setJoinColumns(r)
		} else {
			q.setRelationColumns(r)
		}
	}
}

// uniqueName appends a number to name until it is not used.
func uniqueName(name string, used func(string) bool) string {
	if !used(name) {
		return name
	}
	for i := 1; ; i++ {
		suffix := "_" + itoa(i)
		if s := clipToBytes(name, 63-len(suffix)) + suffix; !used(s) {
			return s
		}
	}
}

// setRelationNames is set_rtable_names.
func (q *viewQuery) setRelationNames() {
	used := map[string]bool{}
	for p := q.parent; p != nil; p = p.parent {
		for _, n := range p.names {
			used[n] = true
		}
	}
	for _, r := range q.rtes {
		name := r.alias
		if name == "" {
			switch r.kind {
			case 'r':
				name = r.tbl.Name
			case 'j':
				continue
			default:
				name = r.called
			}
		}
		r.refname = uniqueName(name, func(s string) bool { return used[s] })
		used[r.refname] = true
		q.names = append(q.names, r.refname)
	}
}

// dangerousUsing is has_dangerous_join_using.
func dangerousUsing(r *viewRTE) bool {
	if r.kind != 'j' {
		return false
	}
	return r.alias == "" && slices.ContainsFunc(r.cols[:r.merged], func(c viewRTEColumn) bool { return c.stands == nil }) ||
		dangerousUsing(r.left) || dangerousUsing(r.right)
}

func (r *viewRTE) nameColumn(i int, name string) {
	if r.colnames == nil {
		r.colnames = make([]string, len(r.cols))
	}
	r.colnames[i] = name
}

// setUsingNames is set_using_names.
func (q *viewQuery) setUsingNames(r *viewRTE, parentUsing []string) {
	if r.kind != 'j' {
		return
	}
	pushDown := func(i int) {
		if c := r.cols[i]; r.colnames[i] != "" {
			if c.left > 0 {
				r.left.nameColumn(c.left-1, r.colnames[i])
			}
			if c.right > 0 {
				r.right.nameColumn(c.right-1, r.colnames[i])
			}
		}
	}
	if r.colnames == nil {
		r.colnames = make([]string, len(r.cols))
	}
	if r.alias == "" {
		for i := range r.cols {
			pushDown(i)
		}
	}
	parentUsing = slices.Clone(parentUsing)
	for i, c := range r.cols[:r.merged] {
		if r.colnames[i] == "" {
			name := c.name // the alias, if the user gave one
			r.colnames[i] = uniqueName(name, q.columnUsed(r))
			if q.uniqueUsing {
				q.using = append(q.using, r.colnames[i])
			}
		}
		r.usingNames = append(r.usingNames, r.colnames[i])
		parentUsing = append(parentUsing, r.colnames[i])
		pushDown(i)
	}
	r.left.parentUsing, r.right.parentUsing = parentUsing, parentUsing
	q.setUsingNames(r.left, parentUsing)
	q.setUsingNames(r.right, parentUsing)
}

// columnUsed is the opposite of colname_is_unique.
func (q *viewQuery) columnUsed(r *viewRTE) func(string) bool {
	return func(name string) bool {
		return slices.Contains(r.colnames, name) || slices.Contains(r.parentUsing, name) || slices.Contains(q.using, name)
	}
}

// setRelationColumns is set_relation_column_names.
func (q *viewQuery) setRelationColumns(r *viewRTE) {
	if r.colnames == nil {
		r.colnames = make([]string, len(r.cols))
	}
	changed := false
	for i, c := range r.cols {
		if c.real == "" {
			r.colnames[i] = ""
			continue
		}
		if r.colnames[i] == "" {
			name := c.real
			if len(r.aliases) > 0 {
				name = c.name
			}
			r.colnames[i] = uniqueName(name, q.columnUsed(r))
		}
		changed = changed || r.colnames[i] != c.real
	}
	r.printAliases = changed || r.kind == 'f' || r.kind != 'r' && len(r.aliases) > 0
}

// setJoinColumns is set_join_column_names.
func (q *viewQuery) setJoinColumns(r *viewRTE) {
	changed := false
	for i := r.merged; i < len(r.cols); i++ {
		c := r.cols[i]
		child := ""
		if c.left > 0 {
			child = r.left.colnames[c.left-1]
		} else {
			child = r.right.colnames[c.right-1]
		}
		if r.alias == "" || child == "" {
			r.colnames[i] = child
			continue
		}
		if r.colnames[i] == "" {
			name := child
			if i < len(r.aliases) {
				name = r.aliases[i]
			}
			r.colnames[i] = uniqueName(name, q.columnUsed(r))
		}
		changed = changed || r.colnames[i] != child
	}
	r.printAliases = r.alias != "" && changed
}
