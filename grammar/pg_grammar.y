/* grammar/pg_grammar.y — goyacc port of postgres/src/backend/parser/gram.y */
/* (PostgreSQL 18.3, READ-ONLY oracle). Conventions: */
/* docs/design/not_ralph/02-grammar-porting-guide.md. Every rule block cites */
/* its upstream line range. */
/*  */
/* Keyword tokens come from grammar/tokens_gen.y and the five keyword-list */
/* nonterminals from grammar/kwlists_gen.y (both generated from kwlist.h; */
/* replaces gram.y :700-795 and :17685-18330). */
/*  */
/* WAVE STATE (TODO.md): statement surface = SELECT core subset (P1.1). */
/* Everything not yet ported raises a clean syntax error here while the */
/* dispatch router keeps those classes on the legacy parser. */

%start root

/* Non-keyword terminals (gram.y :692-699 base set; named operator terminals */
/* per scan.l :968-977 — the adapter splits them by string value, */
/* 05-risks #11). */
%token <str> IDENT UIDENT FCONST SCONST USCONST BCONST XCONST Op
%token <ival> ICONST PARAM
%token TYPECAST DOT_DOT COLON_EQUALS EQUALS_GREATER
%token <str> LESS_EQUALS GREATER_EQUALS NOT_EQUALS
%token NOT_LA NULLS_LA WITH_LA WITHOUT_LA FORMAT_LA

/* Precedence: lowest to highest — port of gram.y :824-903 WITH ONE DEVIATION:
   the %left UNION/INTERSECT/EXCEPT entries are REMOVED because goopg's AST
   is right-recursive single-slot (legacy parity) and set-op chaining is
   expressed structurally (setop_tail), not via precedence. Everything else
   is verbatim. */

%left		OR
%left		AND
%right		NOT
%nonassoc	IS ISNULL NOTNULL	/* IS sets precedence for IS NULL, etc */
%nonassoc	'<' '>' '=' LESS_EQUALS GREATER_EQUALS NOT_EQUALS
%nonassoc	BETWEEN IN_P LIKE ILIKE SIMILAR NOT_LA
%nonassoc	ESCAPE			/* ESCAPE must be just above LIKE/ILIKE/SIMILAR */
%nonassoc	UNBOUNDED NESTED /* ideally would have same precedence as IDENT */
%nonassoc	IDENT PARTITION RANGE ROWS GROUPS PRECEDING FOLLOWING CUBE ROLLUP
			SET KEYS OBJECT_P SCALAR VALUE_P WITH WITHOUT PATH OVER
%left		Op OPERATOR		/* multi-character ops and user-defined operators */
%left		'+' '-'
%left		'*' '/' '%'
%left		'^'
/* Unary Operators */
%left		AT				/* sets precedence for AT TIME ZONE, AT LOCAL */
%left		COLLATE
%right		UMINUS
%left		'[' ']'
%left		'(' ')'
%left		TYPECAST
%left		'.'
/* JOIN operators get high precedence so they may also serve as function
 * names (gram.y :886-895). */
%left		JOIN CROSS LEFT FULL RIGHT INNER_P NATURAL

%type <stmts>	root stmt_list
%type <stmt>	stmt SelectStmt simple_select base_select select_with_parens select_no_parens select_bare
%type <node>	setop_tail setop_op
%type <ctes>	cte_list
%type <node>	cte_item opt_search_clause opt_cycle_clause pk_cols uq_cols
%type <stmt>	cte_dml_body
%type <str>	opt_materialized
%type <str>	opt_cons_tablespace
%type <withc>	with_clause
%type <node>	opt_with_clause
%type <b>	set_quantifier opt_if_exists_drop opt_restart opt_if_not_exists opt_unique opt_drop_if_exists
%type <p>	select_pos begin_pos
%type <node>	idx_tail_list idx_tail_item
%type <str>	opt_existing_window_name
%type <exprs>	opt_partition_clause
%type <sortbys>	opt_window_sort
%type <node>	select_head
%type <targets>	opt_target_list target_list
%type <rt>	target_el
%type <fexprs>	from_list opt_from_clause
%type <fexpr>	table_ref
%type <rvar>	base_table_ref
%type <node>	tablesample_clause opt_repeatable_clause
%type <jspec>	join_outer join_no_qual
%type <node>	join_qual opt_derived_alias group_clause opt_with_ordinality
%type <node>	func_table_expr
%type <rfes>	row_from_list
%type <rfe>	row_from_entry_one
%type <node>	opt_func_alias
%type <cdef>	column_definition
%type <cdefs>	column_definitions

%type <strs>	col_alias_list cte_col_list opt_name_list_p
%type <onames>	drop_name_list
%type <nodes>	trig_transitions opt_trig_referencing
%type <node>	trig_event opt_constr_defer constr_defer_words trig_transition opt_trig_foreach comment_target alter_fn_action
%type <nodes>	trig_events alter_fn_actions
%type <ival>	trig_timing
%type <b>	opt_initially
%type <expr>	opt_trig_when
%type <strs>	opt_trig_args trig_arg_list drop_arg_types oper_argtypes opt_policy_to policy_role_list
%type <str>	ext_name opt_policy_as opt_policy_for
%type <strs>	trigger_toggle trigger_target
%type <str>	opt_trigger_mode
%type <strs>	fn_body_list
%type <nodes>	ext_opts alter_ext_opts alter_seq_opts identity_changes
%type <stmt>	copy_inner
%type <strs>	opt_copy_cols
%type <ival>	copy_dir
%type <node>	copy_endpoint
%type <copts>	opt_copy_opts copy_opt_list copy_trail_list copy_trail_item
%type <copt>	copy_opt
%type <str>	copy_opt_name copy_opt_value copy_trail_flag copy_trail_str alter_idx_col
%type <node>	alter_view_action
%type <node>	alter_seq_opt seq_change identity_change alter_type_action alter_domain_action opt_enum_pos attr_cmd
%type <nodes>	attr_cmd_list
%type <strs>	type_set_list type_set_elem
%type <topts>	type_opt_list type_opt type_opt_value
%type <str>	type_opt_name
%type <str>	type_set_arg
%type <node>	ext_opt
%type <expr>	opt_policy_using opt_policy_check
%type <str>	ext_member_kind drop_compat_kind opclass_or_family drop_arg_type op_char
%type <qn>	any_operator_name qual_op
%type <str>	trig_arg comment_text alter_routine_kind alter_fn_owner
%type <fargs>	opt_comment_args
%type <qn>	trig_func
%type <strs>	enum_val_list column_type_ref
%type <tflds>	type_field_list
%type <tfld>	type_field
%type <str>	typmod_list type_zone words_type_name opt_typmod_p
%type <node>	range_opt range_opt_value seq_opt domain_constraint domain_constraint_elem
%type <nodes>	range_opt_list domain_constraints seq_opts
%type <str>	seq_owner
%type <mwc>	merge_when_clause merge_match
%type <mwcs>	merge_when_list
%type <node>	merge_action
%type <tgts>	merge_ins_cols insert_columns set_target_list
%type <tgt>	set_target
%type <path>	opt_indirection indirection_el
%type <expr>	opt_merge_and
%type <node>	fetch_arg opt_vacuum_opts vacuum_kw_opts vacuum_kw_opt vacuum_opt_list vacuum_opt opt_vacuum_targets vacuum_target_list vacuum_target vacuum_relation
%type <str>	vacuum_opt_name opt_opt_value reindex_opt_name
%type <strs>	opt_prep_types prep_type_list lock_mode_words column_type_ref
%type <str>	cursor_ref reindex_kind reindex_all_kind opt_reindex_db_name opt_cluster_using lock_mode_word opt_lock_mode
%type <i64>	fetch_count cursor_options opt_cursor_hold
%type <node>	opt_reindex_opts reindex_opt_list reindex_opt
%type <b>	opt_verbose_kw opt_nowait
%type <lrels>	lock_rel_list
%type <lrel>	lock_rel
%type <node>	at_constraint at_constr_tail fn_type fn_return fn_attrs fn_attrs1 fn_attr func_arg func_arg_plain fn_drop_item
%type <fargs>	opt_func_args func_arg_list_p aggr_args
%type <fitems>	fn_drop_extras aggr_drop_list
%type <str>	fn_param_name fn_number fn_lang_name fn_set_values fn_config_name
%type <node>	fn_config_value
%type <ival>	fn_arg_mode
%type <expr>	opt_arg_default
%type <expr>	opt_at_using
%type <b>	opt_detach_tail
%type <ival>	rule_state
%type <exprs>	arbiter_elem_list
%type <expr>	arbiter_elem
%type <node>	explain_opt_list explain_opt
%type <str>	explain_opt_name explain_opt_value
%type <node>	group_by_item group_by_list gs_list gs_elem grouping_set fk_set_act opt_check_option tbl_check_tail
%type <strs>	opt_fk_set_cols
%type <b>	opt_fk_match opt_enforced opt_gen_storage
%type <strs>	opt_view_with
%type <ctt>	ct_tail_list ct_tail_item
%type <str>	opt_tablespace opt_idx_tablespace check_body opt_ins_alias opt_table_am
%type <node>	func_arg_expr func_arg_list opt_func_arg_list
%type <exprs>	array_expr array_expr_list substr_list overlay_list position_list
%type <exprs>	trim_list
%type <str>	sort_using_op func_name_keyword opt_part_opclass
%type <node>	part_elem part_elem_list opt_subpartition_by ctas_source into_clause paren_tail paren_limit opt_identity_seq_opts identity_seq_opt_list identity_seq_opt
%type <i64>	signed_iconst
%type <exprs>	opt_execute_params

%type <strs>	pub_name_list
%type <b>	constraints_set_mode opt_no_inherit opt_ctas_with_data
%type <node>	trunc_name_list trunc_name
%type <exprs>	opt_func_call_args
%type <node>	opt_call_args call_arg_list call_arg
%type <rvar>	relation_expr_opt_alias
%type <qn>	qualified_name collation_name opt_index_collate opt_field_collate
%type <expr>	a_expr c_expr where_clause having_clause b_expr name_or_call field_select_expr
%type <expr>	func_expr_common_subexpr
%type <str>	sql_value_func_name unicode_normal_form
%type <str>	json_predicate_type_constraint json_key_uniqueness_constraint_opt
%type <node>	cse_wl when_then filter_clause within_group_clause
%type <exprs>	opt_func_call_args
%type <str>	subq_op extract_field
%type <str>	opt_tzmark double_tail cast_ident character_word opt_upd_alias
%type <vrows>	values_rows
%type <node>	opt_create_modifier opt_TRUNCATE_kw alter_table_action alter_action_list part_bound_spec2
%type <b>	opt_ONLY_kw opt_or_replace opt_with_data
%type <node>	opt_COLUMN
%type <node>	index_col_list index_col opt_index_nulls
%type <node>	opt_index_opclass
%type <ival>	opclass_opt_list opclass_opt
%type <b>	opt_index_dir
%type <node>	opt_index_with
%type <str>	opt_drop_behavior
%type <b>	opt_if_not_exists
%type <str>	opt_index_name
%type <str>	opt_like_options like_option
%type <node>	exclude_elem_list exclude_elem opt_exclude_where
%type <str>	exclude_op
%type <node>	opt_table_element_list opt_index_where
%type <node>	opt_constr_attrs
%type <str>	constr_attr
%type <strs>	opt_include
%type <b>	opt_unique_nnd
%type <node>	opt_for_locking for_locking_clause for_locking_item for_locking_strength opt_lock_wait_policy
%type <node>	opt_locked_rels locked_rel_list
%type <exprs>	values_item_list default_list
%type <expr>	values_item
%type <ival>	like_op
%type <str>	attr_name
%type <str>	set_guc_name set_value_list set_value_atom
%type <b>	opt_transaction opt_savepoint_kw
%type <stmt>	set_transaction_stmt
%type <stmt>	refresh_matview_stmt drop_matview_stmt
%type <b>	opt_concurrently
%type <stmt>	create_event_trigger_stmt alter_event_trigger_stmt create_access_method_stmt
%type <stmt>	create_language_stmt foreign_stmt
%type <b>	opt_trusted opt_procedural
%type <node>	opt_inline_handler opt_plang_validator
%type <str>	am_type
%type <strs>	evtrig_when evtrig_filter_list evtrig_sconst_list
%type <stmt>	explainable_stmt merge_stmt copy_stmt alter_system_stmt alter_index_stmt alter_view_stmt listen_stmt notify_stmt unlisten_stmt alter_matview_stmt alter_sequence_stmt alter_type_stmt alter_domain_stmt drop_misc_stmt drop_database_stmt create_extension_stmt alter_extension_stmt ext_member load_stmt alter_schema_stmt alter_large_object_stmt create_policy_stmt create_trigger_stmt drop_trigger_stmt alter_trigger_stmt comment_stmt alter_function_stmt create_type_stmt drop_type_stmt create_domain_stmt drop_domain_stmt create_sequence_stmt do_stmt create_function_stmt drop_function_stmt call_stmt savepoint_stmt checkpoint_stmt discard_stmt deallocate_stmt prepare_stmt execute_stmt close_stmt declare_stmt fetch_stmt analyze_stmt vacuum_stmt reindex_stmt cluster_stmt lock_stmt tx_begin tx_commit tx_rollback alter_table_stmt create_index_stmt drop_index_stmt create_table_stmt_as drop_table_stmt truncate_stmt create_table_stmt delete_stmt delete_core update_stmt update_core insert_stmt insert_core set_stmt show_stmt reset_stmt create_view_stmt drop_view_stmt create_matview_stmt

%type <telems>	opt_of_elements of_element_list
%type <b>	alter_table_kind
%type <fopts>	create_generic_options generic_option_list alter_generic_options alter_generic_option_list
%type <fopt>	generic_option_elem alter_generic_option_elem
%type <ffuncs>	opt_fdw_options fdw_options
%type <ffunc>	fdw_option
%type <strp>	opt_server_type server_version opt_server_version
%type <rspec>	role_spec auth_ident
%type <onames>	opt_ft_inherit
%type <ctt>	ft_partition_of
%type <node>	import_qualification
%type <node>	of_element
%type <node>	table_element_list table_element table_constraint col_type_name col_constraints col_constraint
%type <strs>	str_pair_list
%type <str>	str_pair
%type <isrc>	insert_source insert_select
%type <ival>	override_kind
%type <oct>	opt_arbiter
%type <ualist> update_set_list
%type <ua>	update_assign
%type <strs>	opt_ref_cols
%type <node>	opt_fk_actions fk_actions fk_action fk_kw
%type <expr>	opt_update_where
%type <ctt>
%type <strs>	str_pair_list
%type <str>	str_pair with_value opt_using_method
%type <node>	upd_where del_where
%type <b>	set_scope opt_transaction_chain
%type <str>	set_eq_to
%type <strs>
%type <rvars>	opt_upd_from opt_using_list
%type <rvars>	upd_from_list
%type <oc>	opt_on_conflict
%type <returning>	opt_returning
%type <retopts>	returning_with_clause returning_options
%type <b>	returning_option_kind
%type <strs>	colid_list
%type <node>	insert_rest
%type <ct>	cast_target cast_typename
%type <ivq>	interval_qual
%type <str>	iv_field
%type <ival>	opt_array_tail opt_array_bounds
%type <exprs>	expr_list
%type <expr>
%type <node>	opt_select_limit select_limit limit_clause offset_clause
%type <sortbys>	opt_sort_clause sort_by_list sort_clause
%type <sortby>	SortBy
%type <expr>	select_limit_value select_offset_value select_fetch_first_value
%type <str>		first_or_next
%type <str>	ColId ColLabel BareColLabel as_col_label first_or_next opt_alias_ident
%type <wd>	opt_window_spec
%type <fr>	opt_frame_tail
%type <node>	part_frame_extent part_frame_bound part_frame_excl
%type <nwd>	window_definition
%type <nwds>	opt_window_clause window_definition_list
%type <node>	row_or_rows_opt row_or_rows opt_tx_modes tx_mode_list tx_mode iso_level

%%

/* root / stmt_list — gram.y :961 stmtmulti (statement-per-';' batch), */
/* adapted: the start production hands the finished []Stmt to the */
/* lexer state instead of returning a node list. */
root:
		/* empty */
		{
			yylex.(*lexerState).out = nil
		}
	| stmt_list
		{
			yylex.(*lexerState).out = val($1)
		}

/* stmt = explainable_stmt + ANALYZE. The split exists because EXPLAIN's
   ANALYZE is CONSUMED AS THE OPTION whenever it follows EXPLAIN — legacy
   rejects `EXPLAIN ANALYZE ANALYZE t` and reads `EXPLAIN ANALYZE t` as the
   option plus an inner `t` — so an inner statement can never BE an ANALYZE.
   Sharing one `stmt` between EXPLAIN's inner and the top level made that
   ambiguity real: 30 shift/reduce conflicts, one per statement keyword.
   Upstream draws the same line (gram.y ExplainableStmt). The parenthesised
   option form has no such ambiguity and keeps the full `stmt`. */
stmt:
		explainable_stmt
			{
				$$ = $1
			}
	| analyze_stmt
			{
				$$ = $1
			}

stmt_list:
		stmt
			{
				$$ = box([]Stmt{topLevelSelect($1)})
			}
	| stmt_list ';' stmt
			{
				$$ = box(append(val($1), topLevelSelect($3)))
			}
	| stmt_list ';'
			{
				$$ = $1 // trailing semicolon(s), gram.y stmtmulti ';' alt
			}

explainable_stmt:
	/* EXPLAIN — gram.y ExplainStmt. The inner statement is any routed `stmt`;
	   the dispatcher only routes an EXPLAIN whose inner statement it would
	   route on its own (explainInnerRouted), so an unported inner class falls
	   to legacy instead of surfacing a 42601. Bare ANALYZE / VERBOSE words and
	   the parenthesised option list are both legacy-accepted; the list's
	   names and values are validated by applyExplainOpts exactly as legacy's
	   parseExplainOneOption does. */
		EXPLAIN explainable_stmt
			{
				$$ = NewExplainStmt($<p>1, ExplainOptions{}, $2)
			}
	| EXPLAIN ANALYZE explainable_stmt
			{
				o := ExplainOptions{Analyze: true}
				o.Set.Analyze = true
				$$ = NewExplainStmt($<p>1, o, $3)
			}
	| EXPLAIN VERBOSE explainable_stmt
			{
				o := ExplainOptions{Verbose: true}
				o.Set.Verbose = true
				$$ = NewExplainStmt($<p>1, o, $3)
			}
	| EXPLAIN ANALYZE VERBOSE explainable_stmt
			{
				o := ExplainOptions{Analyze: true, Verbose: true}
				o.Set.Analyze, o.Set.Verbose = true, true
				$$ = NewExplainStmt($<p>1, o, $4)
			}	| EXPLAIN VERBOSE ANALYZE explainable_stmt
			{
				o := ExplainOptions{Analyze: true, Verbose: true}
				o.Set.Analyze, o.Set.Verbose = true, true
				$$ = NewExplainStmt($<p>1, o, $4)
			}
	| EXPLAIN '(' explain_opt_list ')' stmt
			{
				$$ = NewExplainStmt($<p>1, applyExplainOpts(yylex, $<p>1, $3.([]*explainOpt)), $5)
			}
	| SelectStmt
			{
				// `SELECT ... INTO name` becomes a CreateTableStmt. The wrap
				// happens HERE and not at the SelectStmt rule, because every
				// consumer of SelectStmt — CREATE VIEW's body, a derived
				// table, a CTE — asserts the concrete *SelectStmt, and
				// handing one of them a CreateTableStmt panics. INTO is only
				// legal on a top-level statement anyway.
				$$ = intoWrap(yylex, $1)
			}	| insert_stmt
			{
				$$ = $1
			}
	| update_stmt
			{
				$$ = $1
			}
	| delete_stmt
			{
				$$ = $1
			}
	| create_table_stmt_as
			{
				$$ = $1
			}
	| create_matview_stmt
			{
				$$ = $1
			}
	| refresh_matview_stmt
			{
				$$ = $1
			}
	| declare_stmt
			{
				$$ = $1
			}
	| execute_stmt
			{
				$$ = $1
			}
	| merge_stmt
			{
				$$ = $1
			}
	| create_table_stmt
	| drop_table_stmt
			{
				$$ = $1
			}
	| truncate_stmt
			{
				$$ = $1
			}
	| create_index_stmt
			{
				$$ = $1
			}
	| drop_index_stmt
			{
				$$ = $1
			}
	| tx_begin
			{
				$$ = $1
			}
	| tx_commit
			{
				$$ = $1
			}
	| tx_rollback
			{
				$$ = $1
			}
	| set_stmt
			{
				$$ = $1
			}
	| show_stmt
			{
				$$ = $1
			}
	| reset_stmt
			{
				$$ = $1
			}
	| set_transaction_stmt
			{
				$$ = $1
			}
	| alter_table_stmt
			{
				$$ = $1
			}
	| alter_system_stmt
			{
				$$ = $1
			}
	| create_view_stmt
			{
				$$ = $1
			}
	| create_function_stmt
			{
				$$ = $1
			}
	| drop_function_stmt
			{
				$$ = $1
			}
	| call_stmt
			{
				$$ = $1
			}
	| listen_stmt
			{
				$$ = $1
			}
	| notify_stmt
			{
				$$ = $1
			}
	| unlisten_stmt
			{
				$$ = $1
			}
	| alter_matview_stmt
			{
				$$ = $1
			}
	| alter_view_stmt
			{
				$$ = $1
			}
	| alter_index_stmt
			{
				$$ = $1
			}
	| copy_stmt
			{
				$$ = $1
			}
	| alter_sequence_stmt
			{
				$$ = $1
			}
	| alter_type_stmt
			{
				$$ = $1
			}
	| alter_domain_stmt
			{
				$$ = $1
			}
	| drop_database_stmt
			{
				$$ = $1
			}
	| create_extension_stmt
	| alter_extension_stmt
	| load_stmt
			{
				$$ = $1
			}
	| alter_schema_stmt
	| alter_large_object_stmt
			{
				$$ = $1
			}
	| create_policy_stmt
	| create_event_trigger_stmt
	| create_access_method_stmt
	| create_language_stmt
	| foreign_stmt
	| alter_event_trigger_stmt
			{
				$$ = $1
			}
	| drop_misc_stmt
			{
				$$ = $1
			}
	| create_trigger_stmt
			{
				$$ = $1
			}
	| drop_trigger_stmt
	| alter_trigger_stmt
			{
				$$ = $1
			}
	| comment_stmt
			{
				$$ = $1
			}
	| alter_function_stmt
			{
				$$ = $1
			}
	| create_type_stmt
			{
				$$ = $1
			}
	| drop_type_stmt
			{
				$$ = $1
			}
	| create_domain_stmt
			{
				$$ = $1
			}
	| drop_domain_stmt
			{
				$$ = $1
			}
	| create_sequence_stmt
			{
				$$ = $1
			}
	| do_stmt
			{
				$$ = $1
			}
	| savepoint_stmt
			{
				$$ = $1
			}
	| checkpoint_stmt
			{
				$$ = $1
			}
	| discard_stmt
			{
				$$ = $1
			}
	| deallocate_stmt
			{
				$$ = $1
			}
	| prepare_stmt
			{
				$$ = $1
			}
	| close_stmt
			{
				$$ = $1
			}
	| fetch_stmt
			{
				$$ = $1
			}
	| vacuum_stmt
			{
				$$ = $1
			}
	| reindex_stmt
			{
				$$ = $1
			}
	| cluster_stmt
			{
				$$ = $1
			}
	| lock_stmt
			{
				$$ = $1
			}
	| drop_view_stmt
			{
				$$ = $1
			}
	| drop_matview_stmt
			{
				$$ = $1
			}

/* SelectStmt — gram.y :12823 (P1.1 routes the parenthesised-select wrapper */
/* through the same path later; TODO P1.6). */
// SelectStmt — legacy recursive-descent shape: a base SELECT (with its own
// optional sort/limit), then an optional right-recursive set-op tail whose
// RHS is a FULL SelectStmt. Trailing ORDER BY/LIMIT/OFFSET therefore land
// on the innermost RHS first; foldSetOps lifts them outward when that RHS
// is not explicitly parenthesized (M0097-0024/M0097-0042).
/* The three tiers mirror gram.y :12823-12900 (SelectStmt / select_with_parens
   / select_no_parens) and exist for ONE reason: a parenthesised select must
   not be reducible to a complete statement while the parser still sits inside
   the parentheses. When it was (`simple_select: paren_select`, measured
   2026-08-27), `( (SELECT 1) . )` could reduce EITHER to a statement (for the
   outer select-parens) OR to c_expr (for the outer `'(' a_expr ')'`) — two
   reduce/reduce conflicts on ')' that rule order breaks the wrong way,
   killing `f((SELECT 1))`. In this layering the nested-paren case is a SHIFT
   (`'(' select_with_parens ')'`) against the c_expr reduce, and
   `%prec UMINUS` on the c_expr alternative lets ')' win it.

   Legacy shapes reproduced (parseParenthesisedSelectStmt, select.go:1007):
     (S)                 -> S, Parenthesized=true, no wrapper
     ((S))               -> same (stamping is idempotent)
     (S) UNION T / (S) ORDER BY / LIMIT / OFFSET
                         -> a fresh WRAPPER stmt {SetOpOperand: S(paren)} that
                            carries the set-op and the trailing clauses, with
                            ORDER BY / LIMIT / OFFSET lifted off a BARE right
                            branch exactly as foldSetOps lifts them.
   select_bare is legacy's parseSelect: NO leading '('. It is the right choice
   only where upstream ALSO refuses a parenthesised query. CREATE VIEW's body
   and CTAS's source are NOT such places — gram.y:11287 and gram.y:4807 both
   take `SelectStmt`, so `CREATE TABLE t AS (SELECT 1)` and
   `CREATE VIEW v AS (SELECT 1)` are legal PostgreSQL. They used select_bare
   here purely because the legacy hand parser could not take a leading '(',
   and that was corrected in M0134-0169. */
SelectStmt:
		select_no_parens %prec UMINUS
			{
				$$ = $1
			}
	| select_with_parens %prec UMINUS
			{
				s := $1.(*SelectStmt)
				s.Parenthesized = true
				$$ = s
			}

select_with_parens:
		'(' select_no_parens ')'
			{
				$$ = $2
			}
	| '(' select_with_parens ')'
			{
				s := $2.(*SelectStmt)
				s.Parenthesized = true
				$$ = s
			}

select_no_parens:
		select_bare
			{
				$$ = $1
			}
	| select_with_parens paren_tail
			{
				$$ = parenGroup(yylex.(*lexerState), $<p>1, $1.(*SelectStmt), $2.(*parenTail))
			}

/* What may follow a parenthesised left operand: legacy's
   trailingClauseFollowsParens (select.go:982) admits exactly UNION /
   INTERSECT / EXCEPT / ORDER, select_limit and the locking clauses. */
paren_tail:
		setop_op SelectStmt
			{
				rt, _ := $2.(*SelectStmt)
				$$ = &parenTail{op: $1.(*opSpec), right: rt}
			}
	| ORDER BY sort_by_list
			{
				$$ = &parenTail{orderBy: val($3)}
			}
	| ORDER BY sort_by_list paren_limit
			{
				t := $4.(*parenTail)
				t.orderBy = val($3)
				$$ = t
			}
	| paren_limit
			{
				$$ = $1
			}

paren_limit:
		select_limit opt_for_locking
			{
				$$ = &parenTail{limit: $1.(*selectLimit), locking: $2}
			}
	| for_locking_clause opt_select_limit
			{
				sl, _ := $2.(*selectLimit)
				$$ = &parenTail{limit: sl, locking: $1}
			}

select_bare:
		/* TERMINAL-ESCAPE RULE: this alternative must exist so the
		   cte_item -> SelectStmt -> with_clause cycle has a terminal-only
		   derivation; without it goyacc reports never-derives for the whole
		   chain. */
		base_select setop_tail
			{
				base, ok := $1.(*SelectStmt)
				if !ok || base == nil {
					base = NewSelectStmt(0)
				}
				tail := $2.(*setopChain)
				$$ = foldSetOps(base, tail.pairs)
			}
	| with_clause base_select setop_tail
			{
				base, ok := $2.(*SelectStmt)
				if !ok || base == nil {
					base = NewSelectStmt(0)
				}
				if wc := $1; wc != nil {
					// Legacy: With attaches to the OUTERMOST select only.
					base.With = wc
				}
				tail := $3.(*setopChain)
				$$ = foldSetOps(base, tail.pairs)
			}

// base_select — simple_select plus its trailing sort/limit (gram.y
// select_clause sort_clause / select_limit combinations, subset).
base_select:
		simple_select opt_sort_clause
			{
				m := $1.(*SelectStmt)
				m.OrderBy = val($2)
				if err := rewriteIndirectionStars(yylex, m); err != nil {
					return 1
				}
				$$ = m
			}
	/* gram.y select_no_parens splits the limit/locking tail into two
	   alternatives whose LEADING part is non-optional, so the decision after
	   opt_sort_clause is on distinct terminals (FOR vs LIMIT/OFFSET/FETCH).
	   Writing it as `opt_select_limit opt_for_locking` plus a second
	   `for_locking_clause select_limit` instead costs one S/R on FOR, which
	   goyacc silently resolves by shifting — i.e. it would demand a LIMIT after
	   every FOR UPDATE. */
	| simple_select opt_sort_clause select_limit opt_for_locking
			{
				m := $1.(*SelectStmt)
				m.OrderBy = val($2)
				m.Locking, _ = $4.([]*LockingClause)
				$3.(*selectLimit).apply(yylex.(*lexerState), m)
				$$ = m
			}
	| simple_select opt_sort_clause for_locking_clause opt_select_limit
			{
				m := $1.(*SelectStmt)
				m.OrderBy = val($2)
				m.Locking, _ = $3.([]*LockingClause)
				if sl, ok := $4.(*selectLimit); ok {
					sl.apply(yylex.(*lexerState), m)
				}
				$$ = m
			}

/* Table-level constraint trailers — gram.y ConstraintAttributeSpec,
   opt_unique_null_treatment and opt_c_include. The AST has carried every
   field since DU-002 (TableUniqueDeferrable, TableUniqueIncludes,
   PrimaryKeyInclude, TableConstraintDef.NullsNotDistinct, ...); only the
   grammar was missing, so `UNIQUE (a) INCLUDE (b)` and
   `... DEFERRABLE INITIALLY DEFERRED` were syntax errors on a routed
   CREATE TABLE. */
opt_constr_attrs:
		/* empty */                    { $$ = (*constrAttrs)(nil) }
	| opt_constr_attrs constr_attr     { a, _ := $1.(*constrAttrs); $$ = mergeConstrAttr(a, $2) }

/* NOT VALID and [NOT] ENFORCED ride the same trailer as the deferrability
   words — a table-level FOREIGN KEY takes them, and so does a column-level
   REFERENCES. Legacy parses and DROPS all three, so they carry no marker. */
constr_attr:
		NOT VALID           { $$ = "not_valid" }
	| NOT ENFORCED          { $$ = "not_enforced" }
	| ENFORCED              { $$ = "enforced" }
	| DEFERRABLE          { $$ = "deferrable" }
	| NOT DEFERRABLE        { $$ = "not_deferrable" }
	| INITIALLY DEFERRED    { $$ = "initially_deferred" }
	| INITIALLY IMMEDIATE   { $$ = "initially_immediate" }

/* gram.y OptConsTableSpace: the tablespace of a PRIMARY KEY / UNIQUE
   constraint's index. M0095-0004i7. */
opt_cons_tablespace:
		/* empty */                    { $$ = "" }
	| USING INDEX TABLESPACE ColId     { $$ = $4 }

opt_include:
		/* empty */                   { $$ = nil }
	| INCLUDE '(' colid_list ')'      { $$ = $3 }

opt_unique_nnd:
		/* empty */                   { $$ = false }
	/* NULLS DISTINCT is the affirmative spelling of the default, and legal
	   wherever NULLS NOT DISTINCT is. */
	| NULLS_P DISTINCT                { $$ = false }
	| NULLS_P NOT DISTINCT            { $$ = true }

/* for_locking_clause — gram.y :13300ff. `FOR UPDATE` and friends were absent
   from this grammar entirely (SelectStmt.Locking existed on the AST but no
   production ever built one), so every row-locking SELECT was a syntax error
   on the routed path: 23 upstream isolation specs. */
opt_for_locking:
		/* empty */          { $$ = nil }
	| for_locking_clause     { $$ = $1 }

for_locking_clause:
		for_locking_item
			{
				$$ = []*LockingClause{$1.(*LockingClause)}
			}
	| for_locking_clause for_locking_item
			{
				$$ = append($1.([]*LockingClause), $2.(*LockingClause))
			}

for_locking_item:
		for_locking_strength opt_locked_rels opt_lock_wait_policy
			{
				/* $<p>1 — the FOR keyword, which propagates through
				   for_locking_strength's first terminal. */
				$$ = NewLockingClause($<p>1,
					$1.(LockStrength), asRangeVars($2), $3.(LockWaitPolicy))
			}

for_locking_strength:
		FOR UPDATE            { $$ = LockStrengthForUpdate }
	| FOR SHARE               { $$ = LockStrengthForShare }
	| FOR NO KEY UPDATE       { $$ = LockStrengthForNoKeyUpdate }
	| FOR KEY SHARE           { $$ = LockStrengthForKeyShare }

opt_locked_rels:
		/* empty */           { $$ = nil }
	| OF locked_rel_list      { $$ = $2 }

/* qualified_name_list; a schema is refused by the analysis. */
locked_rel_list:
		qualified_name                        { $$ = []RangeVar{lockedRel($1)} }
	| locked_rel_list ',' qualified_name      { $$ = append($1.([]RangeVar), lockedRel($3)) }

opt_lock_wait_policy:
		/* empty */           { $$ = LockWaitBlock }
	| NOWAIT                  { $$ = LockWaitNoWait }
	| SKIP LOCKED             { $$ = LockWaitSkipLocked }
setop_tail:
		/* empty */
			{
				$$ = &setopChain{}
			}
	| setop_op SelectStmt
			{
				op := $1.(*opSpec)
				rt, _ := $2.(*SelectStmt)
				$$ = &setopChain{pairs: []setopPair{{op: op, right: rt}}}
			}

setop_op:
		UNION
			{
				$$ = &opSpec{typ: SetOpUnion, pos: yylex.(*lexerState).lastConsumedPos()}
			}
	| UNION ALL
			{
				$$ = &opSpec{typ: SetOpUnion, all: true, pos: yylex.(*lexerState).lastConsumedPos()}
			}
	| UNION DISTINCT
			{
				$$ = &opSpec{typ: SetOpUnion, pos: yylex.(*lexerState).lastConsumedPos()}
			}
	| INTERSECT
			{
				$$ = &opSpec{typ: SetOpIntersect, pos: yylex.(*lexerState).lastConsumedPos()}
			}
	| INTERSECT ALL
			{
				$$ = &opSpec{typ: SetOpIntersect, all: true, pos: yylex.(*lexerState).lastConsumedPos()}
			}
	| EXCEPT
			{
				$$ = &opSpec{typ: SetOpExcept, pos: yylex.(*lexerState).lastConsumedPos()}
			}
	| EXCEPT ALL
			{
				$$ = &opSpec{typ: SetOpExcept, all: true, pos: yylex.(*lexerState).lastConsumedPos()}
			}

// select_with_parens — gram.y :12828-12831. goopg addition: mark
// Parenthesized=true (legacy parseParenthesisedSelectStmt stamps it;
// planner stops flattening there, M0097-0042).
//
// NOT PORTED: a parenthesised SET-OP OPERAND, `(SELECT ...) UNION ALL
// (SELECT ...)`. 14 must-pass regress fragments need it (select_distinct,
// union). Measured 2026-08-27, and the diagnosis is now exact:
//
//   Adding `simple_select: paren_select` — with ONE shared `'(' SelectStmt ')'`
//   rule feeding all three consumers, which is the least-conflict spelling —
//   leaves exactly TWO reduce/reduce conflicts, both on ')' :
//     state 1131  simple_select: paren_select.  vs  c_expr: paren_select.
//     state 1916  simple_select: paren_select.  vs  base_table_ref: paren_select.opt_derived_alias
//   Every OTHER lookahead resolves correctly on its own: UNION / INTERSECT /
//   EXCEPT / ORDER / LIMIT / OFFSET / FETCH / FOR all reduce to simple_select,
//   which is what the 14 fragments need.
//
//   ')' cannot be resolved by precedence — %prec steers shift/reduce, not
//   reduce/reduce, and upstream's `c_expr: select_with_parens %prec UMINUS`
//   (which was tried) changes nothing here. yacc resolves reduce/reduce by RULE
//   ORDER, and simple_select is declared far earlier than c_expr, so
//   simple_select wins ')' — which BREAKS `SELECT f((SELECT 1))` and every
//   other doubly-parenthesised subquery. That is why this stays unported rather
//   than shipping with the conflicts allowlisted.
//
//   The real fix is upstream's layering — select_no_parens / select_clause /
//   select_with_parens, with the set-op alternatives taking select_clause — so
//   the parenthesised operand never enters simple_select at all. That is a
//   structural rewrite of the SELECT core, tracked in
//   docs/design/not_ralph/TODO.md rather than attempted piecemeal.
// select_clause — gram.y :12922-12926.
// select_no_parens — gram.y :12837-12920 subset (locking clauses arrive
// with P6; with_clause with P1.7). Set-op alternatives resolve via the
// UNION/INTERSECT/EXCEPT %left declarations exactly like upstream, and
// makeSetOp builds legacy's single-SetOp-slot shape.
// set_quantifier — gram.y :13459ff companion (empty = DISTINCT default).
set_quantifier:
		/* empty */ { $$ = false }
	| ALL             { $$ = true }
	| DISTINCT        { $$ = false }

/* select_pos captures the SELECT token's byte position via the adapter's */
/* prev-token tracking (goyacc has no @$; see 02 §5). */
select_pos:
		/* empty */
			{
				$$ = yylex.(*lexerState).lastConsumedPos()
			}


/* simple_select — gram.y :12935, P1.1 subset: SELECT [ALL|DISTINCT] */
/* targets [FROM ...] [WHERE ...]. into/group/having/window clauses arrive */
/* with later P1 sub-phases (TODO P1.3); their absence here is what keeps */
/* unrouted inputs failing cleanly toward the legacy parser. */
simple_select:
		SELECT select_pos select_head into_clause opt_from_clause where_clause group_clause having_clause opt_window_clause
			{
				/* The SELECT keyword's own offset. select.go stamps a
				   SelectStmt everywhere it parses one as a NESTED query —
				   a CTE body, a set-operation arm, a scalar subquery, a
				   derived table, CTAS's source, EXPLAIN's inner statement —
				   and leaves ONLY the plain top-level statement at zero.
				   stmt_list does that zeroing (topLevelSelect), because a
				   grammar has one rule for all of them. */
				s := NewSelectStmt($<p>1)
				head := $3.(*selectHead)
				s.Distinct = head.distinct
				s.DistinctOn = head.on
				s.Targets = head.targets
				// Flatten each comma-item into legacy's dual representation:
				// s.From carries Base plus every JoinExpr.Right; s.FromExprs
				// preserves the JOIN chains (planner reads structure here).
				for _, fe := range val($5) {
					s.FromExprs = append(s.FromExprs, fe)
					s.From = append(s.From, fe.Base)
					for _, jn := range fe.Joins {
						s.From = append(s.From, jn.Right)
					}
				}
				s.Where = $6
				if gc, ok := $7.(*groupClause); ok && gc != nil {
					s.GroupBy = gc.list
					s.GroupingSets = gc.sets
				}
				s.Having = $8
				if len(val($9)) > 0 {
					s.WindowClause = val($9)
				}
				// SELECT ... INTO is CREATE TABLE ... AS in disguise; the
				// wrap happens at the SelectStmt rule, once ORDER BY / LIMIT
				// have been attached, so only the target is recorded here.
				if tgt, ok := $4.(*intoTarget); ok && tgt != nil {
					l := yylex.(*lexerState)
					if l.intoFor == nil {
						l.intoFor = map[*SelectStmt]*intoTarget{}
					}
					l.intoFor[s] = tgt
				}
				$$ = s
				// NOTE: ORDER BY / LIMIT / OFFSET live one level up, in
				// select_no_parens (gram.y :12916 comment) — a set-op RHS
				// must not swallow them.
			}
	| VALUES_LA values_rows
			{
				// The VALUES keyword, same convention as the SELECT arm.
				s := NewSelectStmt($<p>1)
				s.ValuesRows = val($2)
				$$ = s
			}
	| TABLE qualified_name
			{
				// gram.y :12968 desugars TABLE <rel> to SELECT * FROM <rel>.
				// The synthesised RangeVar takes the TABLE keyword's offset,
				// which is what select.go records for the desugar.
				s := NewSelectStmt($<p>1)
				rv := rangeVarFromName(qname{parts: $2.parts, pos: $<p>1}, "")
				/* select.go's TABLE desugar stamps the STAR with the TABLE
				   keyword but leaves the ResTarget wrapper at zero. */
				s.Targets = []ResTarget{NewResTarget(0, "", NewStarExpr($<p>1, "", ""))}
				s.From = []RangeVar{rv}
				s.FromExprs = []FromExpr{{pos: $<p>1, Base: rv}}
				$$ = s
			}
// opt_sort_clause / sort_by_list / SortBy — gram.y :13196-13220.
opt_sort_clause:
		/* empty */
			{
				$$ = nil
			}
	| ORDER BY sort_by_list
			{
				$$ = $3
			}

sort_by_list:
		SortBy
			{
				$$ = box([]SortBy{*$1})
			}
	| sort_by_list ',' SortBy
			{
				$$ = box(append(val($1), *$3))
			}

/* The operator after USING: gram.y's qual_all_Op, plus the plain or
   schema-qualified identifier older goopg versions took. */
func_name_keyword:
		AUTHORIZATION  { $$ = "authorization" }
	| BINARY           { $$ = "binary" }
	| COLLATION        { $$ = "collation" }
	| CONCURRENTLY     { $$ = "concurrently" }
	| CROSS            { $$ = "cross" }
	| FREEZE           { $$ = "freeze" }
	| FULL             { $$ = "full" }
	| ILIKE            { $$ = "ilike" }
	| INNER_P          { $$ = "inner" }
	| IS               { $$ = "is" }
	| ISNULL           { $$ = "isnull" }
	| JOIN             { $$ = "join" }
	| LEFT             { $$ = "left" }
	| LIKE             { $$ = "like" }
	| NATURAL          { $$ = "natural" }
	| NOTNULL          { $$ = "notnull" }
	| OUTER_P          { $$ = "outer" }
	| OVERLAPS         { $$ = "overlaps" }
	| RIGHT            { $$ = "right" }
	| SIMILAR          { $$ = "similar" }
	| TABLESAMPLE      { $$ = "tablesample" }
	| VERBOSE          { $$ = "verbose" }

/* into_clause — gram.y into_clause / OptTempTableName: `INTO [TEMP |
   TEMPORARY | {LOCAL|GLOBAL} {TEMP|TEMPORARY} | UNLOGGED] [TABLE] name`, the
   persistence riding on to the CREATE TABLE ... AS it becomes (M0146-0039b).
   PG also raises a "GLOBAL is deprecated" WARNING for the GLOBAL forms; this
   parser has no channel for one, so GLOBAL is taken silently — as the
   CREATE GLOBAL TEMP TABLE path (ddl.go) already does. */
/* The INTO token's own position rides along: an INTO in a context that
   forbids it is reported AT the INTO (select.go:223), and the check happens
   long after this rule has reduced. */
into_clause:
		/* empty */                      { $$ = (*intoTarget)(nil) }
	/* `TABLE name | name` spelled out, as gram.y does: an empty optional
	   TABLE before the name would have to reduce on a TEMP / UNLOGGED /
	   LOCAL lookahead that may still be the name itself. */
	| INTO qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($2), pos: $<p>1}
			}
	| INTO TABLE qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($3), pos: $<p>1}
			}
	| INTO TEMP opt_into_table qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($4), pos: $<p>1, temporary: true}
			}
	| INTO TEMPORARY opt_into_table qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($4), pos: $<p>1, temporary: true}
			}
	| INTO LOCAL TEMP opt_into_table qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($5), pos: $<p>1, temporary: true}
			}
	| INTO LOCAL TEMPORARY opt_into_table qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($5), pos: $<p>1, temporary: true}
			}
	| INTO GLOBAL TEMP opt_into_table qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($5), pos: $<p>1, temporary: true}
			}
	| INTO GLOBAL TEMPORARY opt_into_table qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($5), pos: $<p>1, temporary: true}
			}
	| INTO UNLOGGED opt_into_table qualified_name
			{
				$$ = &intoTarget{name: objectNameFromQn($4), pos: $<p>1, unlogged: true}
			}

opt_into_table:
		/* empty */   { _ = 0 }
	| TABLE           { _ = 0 }

/* Identity sequence options — gram.y OptParenthesizedSeqOptList / SeqOptElem,
   restricted to what legacy's identity parser takes (ddl.go:4715-4755):
   START [WITH] n, INCREMENT [BY] n, MINVALUE n, MAXVALUE n, CACHE n, CYCLE,
   and NO MINVALUE / NO MAXVALUE / NO CYCLE, in any order, signed integers
   only. (Legacy also swallows a bare NO; not reproduced — it is a typo.) */
opt_identity_seq_opts:
		/* empty */                  { $$ = (*identityOpts)(nil) }
	| '(' identity_seq_opt_list ')'  { $$ = $2 }

identity_seq_opt_list:
		identity_seq_opt
			{
				o := &identityOpts{}
				$1.(func(*identityOpts))(o)
				$$ = o
			}
	| identity_seq_opt_list identity_seq_opt
			{
				o := $1.(*identityOpts)
				$2.(func(*identityOpts))(o)
				$$ = o
			}

identity_seq_opt:
		START opt_with_kw signed_iconst   { n := $3; $$ = func(o *identityOpts) { o.start, o.hasStart = n, true } }
	| SEQUENCE NAME_P qualified_name      { n := objectNameFromQn($3); $$ = func(o *identityOpts) { o.name = n } }
	| LOGGED                              { $$ = func(o *identityOpts) { o.logged = "logged" } }
	| UNLOGGED                            { $$ = func(o *identityOpts) { o.logged = "unlogged" } }
	| INCREMENT opt_by_kw signed_iconst   { n := $3; $$ = func(o *identityOpts) { o.inc = &n } }
	| MINVALUE signed_iconst              { n := $2; $$ = func(o *identityOpts) { o.min = &n } }
	| MAXVALUE signed_iconst              { n := $2; $$ = func(o *identityOpts) { o.max = &n } }
	| CACHE signed_iconst                 { n := $2; $$ = func(o *identityOpts) { o.cache = &n } }
	| CYCLE                               { $$ = func(o *identityOpts) { o.cycle = true } }
	| NO MINVALUE                         { $$ = func(o *identityOpts) {} }
	| NO MAXVALUE                         { $$ = func(o *identityOpts) {} }
	| NO CYCLE                            { $$ = func(o *identityOpts) { o.cycle = false } }

opt_with_kw:
		/* empty */   { _ = 0 }
	| WITH            { _ = 0 }

opt_by_kw:
		/* empty */   { _ = 0 }
	| BY              { _ = 0 }

signed_iconst:
		ICONST          { $$ = int64($1) }
	| '-' ICONST        { $$ = -int64($2) }
	| '+' ICONST        { $$ = int64($2) }

/* check_body — `CHECK ( a_expr )` with its raw source span captured at the
   reduce, before any trailer (NO INHERIT) is consumed. */
check_body:
		CHECKBODY
			{ $$ = joinCheckTokens(yylex, $<p>1, $1) }

array_expr:
		'[' expr_list ']'          { $$ = $2 }
	| '[' array_expr_list ']'      { $$ = $2 }
	| '[' ']'                      { $$ = nil }

array_expr_list:
		array_expr
			{ $$ = []Expr{NewArrayConstructorExpr($<p>1, $1)} }
	| array_expr_list ',' array_expr
			{ $$ = append($1, NewArrayConstructorExpr($<p>3, $3)) }

/* SQL-standard argument spellings of SUBSTRING / OVERLAY / POSITION —
   gram.y substr_list / overlay_list / position_list. Legacy rewrites each into
   an ordinary call (position's operands REVERSED: position(hay, needle)) built
   as a special form, so Variadic stays nil — hence specialFormCall. The
   comma-spelled calls `substring(x, 1, 2)` are the SAME special form there,
   so the keyword rules take them too (the keyword shifts '(' ahead of the
   ColId call path, which would otherwise carry Variadic flags). */
substr_list:
		a_expr FROM a_expr                 { $$ = []Expr{$1, $3} }
	| a_expr FROM a_expr FOR a_expr        { $$ = []Expr{$1, $3, $5} }
	| a_expr FOR a_expr FROM a_expr        { $$ = []Expr{$1, $5, $3} }
	/* gram.y: the start is 1, and the cast rules out the other functions
	   with three arguments. */
	| a_expr FOR a_expr
			{
				$$ = []Expr{$1, NewIntegerConst($<p>1, 1), NewCastExpr($<p>3, $3, ObjectName{Name: "int4"}, nil)}
			}

overlay_list:
		a_expr PLACING a_expr FROM a_expr              { $$ = []Expr{$1, $3, $5} }
	| a_expr PLACING a_expr FROM a_expr FOR a_expr     { $$ = []Expr{$1, $3, $5, $7} }

position_list:
		b_expr IN_P b_expr                 { $$ = []Expr{$3, $1} }

explain_opt_list:
		explain_opt                        { $$ = []*explainOpt{$1.(*explainOpt)} }
	| explain_opt_list ',' explain_opt     { $$ = append($1.([]*explainOpt), $3.(*explainOpt)) }

/* An option is a NAME with an optional VALUE; ANALYZE / VERBOSE are keyword
   tokens, the rest are identifiers. Values: identifiers (on, off, json, ...),
   TRUE / FALSE, or a number. */
explain_opt:
		explain_opt_name                     { $$ = &explainOpt{name: $1} }
	| explain_opt_name explain_opt_value   { $$ = &explainOpt{name: $1, value: $2, has: true} }

explain_opt_name:
		ColId         { $$ = $1 }
	| ANALYZE         { $$ = "analyze" }
	| ANALYSE         { $$ = "analyse" }
	| VERBOSE         { $$ = "verbose" }
	/* FORMAT itself is a ColId; only the adapter's FORMAT-before-JSON
	   substitution (FORMAT_LA) needs its own alternative. json / text / xml
	   values are ColIds too. */
	| FORMAT_LA       { $$ = "format" }

explain_opt_value:
		ColId         { $$ = $1 }
	| TRUE_P          { $$ = "true" }
	| FALSE_P         { $$ = "false" }
	| ON              { $$ = "on" }
	| ICONST          { $$ = yylex.(*lexerState).lastText }
	| SCONST          { $$ = $1 }

/* Arbiter elements — gram.y index_elem again: an expression with an optional
   COLLATE and operator class. Legacy DROPS both (the opclass here, the
   COLLATE in arbiterFromExprs), so only the expression survives. */
arbiter_elem_list:
		arbiter_elem                        { $$ = []Expr{$1} }
	| arbiter_elem_list ',' arbiter_elem    { $$ = append($1, $3) }

arbiter_elem:
		a_expr            { $$ = $1 }
	| a_expr IDENT        { $$ = $1 } /* opclass: parsed and dropped */

sort_using_op:
		exclude_op        { $$ = $1 }
	| qual_op         { $$ = dottedName($1) }
	| ColId               { $$ = $1 }
	| ColId '.' ColId     { $$ = $1 + "." + $3 }

SortBy:
		a_expr
			{
				$$ = box(NewSortBy($<p>1, $1, false, ""))
			}
	| a_expr ASC
			{
				$$ = box(NewSortBy($<p>1, $1, false, ""))
			}
	| a_expr DESC
			{
				$$ = box(NewSortBy($<p>1, $1, true, ""))
			}
	/* NULLS FIRST|LAST without an explicit ASC/DESC — gram.y's sortby is
	   `a_expr opt_asc_desc opt_nulls_order`, so both parts are optional
	   independently. */
	/* ORDER BY x USING op — gram.y sortby's first alternative. */
	| a_expr USING sort_using_op
			{
				$$ = box(newSortUsing($<p>1, $1, $3, $<p>3))
			}
	| a_expr USING sort_using_op NULLS_LA FIRST_P
			{
				$$ = box(newSortUsing($<p>1, $1, $3, $<p>3))
				v := true
				$$.NullsFirst = &v
			}
	| a_expr USING sort_using_op NULLS_LA LAST_P
			{
				$$ = box(newSortUsing($<p>1, $1, $3, $<p>3))
				v := false
				$$.NullsFirst = &v
			}
	| a_expr NULLS_LA FIRST_P
			{
				$$ = box(NewSortBy($<p>1, $1, false, ""))
				v := true
				$$.NullsFirst = &v
			}
	| a_expr NULLS_LA LAST_P
			{
				$$ = box(NewSortBy($<p>1, $1, false, ""))
				v := false
				$$.NullsFirst = &v
			}
	| a_expr ASC NULLS_LA FIRST_P
			{
				$$ = box(NewSortBy($<p>1, $1, false, ""))
				v := true
				$$.NullsFirst = &v
			}
	| a_expr ASC NULLS_LA LAST_P
			{
				$$ = box(NewSortBy($<p>1, $1, false, ""))
				v := false
				$$.NullsFirst = &v
			}
	| a_expr DESC NULLS_LA FIRST_P
			{
				$$ = box(NewSortBy($<p>1, $1, true, ""))
				v := true
				$$.NullsFirst = &v
			}
	| a_expr DESC NULLS_LA LAST_P
			{
				$$ = box(NewSortBy($<p>1, $1, true, ""))
				v := false
				$$.NullsFirst = &v
			}

// opt_select_limit/select_limit/limit_clause/offset_clause — gram.y
// :13261-13360. The LIMIT #,# form reproduces upstream's in-action error.
opt_select_limit:
		/* empty */
			{
				$$ = nil
			}
	| select_limit
			{
				$$ = $1
			}

select_limit:
		limit_clause offset_clause
			{
				lc := $1.(*selectLimit)
				lc.offset = $2.(*selectLimit).offset
				lc.set = true
				$$ = lc
			}
	| offset_clause limit_clause
			{
				lc := $2.(*selectLimit)
				lc.offset = $1.(*selectLimit).offset
				lc.set = true
				$$ = lc
			}
	| limit_clause
			{
				$$ = $1
			}
	| offset_clause
			{
				$$ = $1
			}

limit_clause:
		LIMIT select_limit_value
			{
				$$ = &selectLimit{count: $2, set: true}
			}
	| LIMIT select_limit_value ',' select_offset_value
			{
				gateSyntaxError(yylex.(*lexerState),
					"LIMIT #,# syntax is not supported",
					"Use separate LIMIT and OFFSET clauses.")
				$$ = &selectLimit{set: true}
			}
	| FETCH first_or_next select_fetch_first_value row_or_rows ONLY
			{
				$$ = &selectLimit{count: $3, set: true}
			}
	| FETCH first_or_next row_or_rows WITH TIES
			{
				/* Countless form: the row count defaults to one
				   (gram.y makeIntConst(1, -1)). */
				$$ = &selectLimit{count: NewIntegerConst($<p>3, 1), withTies: true, tiesPos: $<p>4, set: true}
			}
	| FETCH first_or_next row_or_rows ONLY
			{
				// Omitted count defaults to 1 (gram.y :13346 alt).
				$$ = &selectLimit{count: NewIntegerConst($<p>3, 1), set: true}
			}
	| FETCH first_or_next select_fetch_first_value row_or_rows WITH TIES
			{
				$$ = &selectLimit{count: $3, withTies: true, tiesPos: $<p>5, set: true}
			}

offset_clause:
		OFFSET select_offset_value row_or_rows_opt
			{
				$$ = &selectLimit{offset: $2, set: true}
			}

row_or_rows_opt:
		/* empty */ { $$ = nil }
	| ROW         { $$ = nil }
	| ROWS        { $$ = nil }

row_or_rows:
		ROW  { $$ = nil }
	| ROWS { $$ = nil }

first_or_next:
		FIRST_P { $$ = "" }
	| NEXT     { $$ = "" }

select_limit_value:
		a_expr
			{
				$$ = $1
			}
	| ALL
			{
				$$ = NewNullConst($<p>1) /* no limit */
			}

select_offset_value:
		a_expr
			{
				$$ = $1
			}

// select_fetch_first_value — gram.y :13346ff: c_expr or signed ICONST/FCONST.
select_fetch_first_value:
		c_expr
			{
				$$ = $1
			}
	| '-' ICONST
			{
				e := NewIntegerConst($<p>1, int64(-$2))
				$$ = e
			}
	| '-' FCONST
			{
				$$ = NewNumericConst($<p>1, "-"+$2)
			}

/* The start of gram.y's two alternatives of simple_select, "opt_all_clause */
/* opt_target_list" and "distinct_clause target_list": DISTINCT needs a target. */
select_head:
		opt_target_list
			{
				$$ = &selectHead{targets: $1}
			}
	| ALL opt_target_list
			{
				$$ = &selectHead{targets: $2}
			}
	| DISTINCT target_list
			{
				$$ = &selectHead{distinct: true, targets: $2}
			}
	| DISTINCT ON '(' expr_list ')' target_list
			{
				// Distinct stays false: what reads it means DISTINCT without ON.
				$$ = &selectHead{on: $4, targets: $6}
			}

/* opt_target_list / target_list — gram.y :13505ish / :17246. */
opt_target_list:
		target_list
			{
				$$ = $1
			}
	/* Genuinely empty: `SELECT FROM t` and `SELECT;` are both legal upstream
	   (gram.y opt_target_list's empty alternative) and produce a
	   zero-column result. Only target_list was ported, so a zero-column join
	   — the shape TestPort_ZeroColumnJoinDoesNotCrashBackend exercises —
	   raised 42601 instead of running. */
	| /* empty */
			{
				$$ = nil
			}

target_list:
		target_el
			{
				$$ = []ResTarget{*$1}
			}
	| target_list ',' target_el
			{
				$$ = append($1, *$3)
			}

/* target_el — gram.y :17251-17287: AS alias, bare-label alias, bare expr, */
/* and '*'. */
target_el:
		a_expr AS as_col_label
			{
				$$ = box(NewResTarget($<p>1, $3, $1))
			}
	| a_expr BareColLabel
			{
				$$ = box(NewResTarget($<p>1, $2, $1))
			}
	| a_expr
			{
				$$ = box(NewResTarget($<p>1, "", $1))
			}
	| '*'
			{
				/* $<p>1, not lastConsumedPos(): this alternative can reduce
				   without a lookahead having been read, and the stale value
				   was the token BEFORE the star. */
				$$ = box(NewResTarget($<p>1, "", NewStarExpr($<p>1, "", "")))
			}


/* from_clause — gram.y :13598. */
opt_from_clause:
		/* empty */
			{
				$$ = nil
			}
	| FROM from_list
			{
				$$ = $2
			}

from_list:
		table_ref
			{
				$$ = box([]FromExpr{*$1})
			}
	| from_list ',' table_ref
			{
				$$ = box(append(val($1), *$3))
			}

/* table_ref — gram.y :13600 area. Shape note: upstream nests joined tables
   as a tree; goopg's AST flattens each comma-item into ONE FromExpr with an
   ordered Joins chain (parseFromItem, select.go:1250-1269), so this port
   reduces left-recursively and appends JoinExpr entries instead of building
   nested nodes. JOIN's high precedence (block above) preserves upstream
   associativity and delimits ON expressions. */
table_ref:
		base_table_ref
			{
				$$ = box(NewFromExpr($1.Pos(), *$1, nil))
			}
	/* The right operand is a table_ref, as in gram.y's joined_table: in
	   `a JOIN b JOIN c ON p ON q` the first ON ends the inner join. A join on
	   the right becomes the group that `a JOIN (b JOIN c ON p) ON q` is. */
	| table_ref join_outer table_ref join_qual
			{
				q := joinQual{}
				if jq, ok := $4.(*joinQual); ok && jq != nil {
					q = *jq
				}
				j := buildJoin(yylex.(*lexerState), $2, joinOperand(yylex.(*lexerState), *$3), q)
				$$.Joins = append($1.Joins, j)
			}
	| table_ref join_no_qual base_table_ref
			{
				j := buildJoin(yylex.(*lexerState), $2, *$3, joinQual{})
				$$.Joins = append($1.Joins, j)
			}

/* join_outer — gram.y :13840-13975 prefix alternatives collapsed into one
   carrier. Reduction happens after the prefix's LAST keyword, so
   lastConsumedPos lands on the JOIN token (differs from upstream @1 only
   for NATURAL-prefixed spellings; content dumps unaffected). */
join_outer:
		JOIN
			{
				$$ = newJoinSpec(false, "inner")
				$$.pos = $<p>1
			}
	| INNER_P JOIN
			{
				$$ = newJoinSpec(false, "inner")
				$$.pos = $<p>1
			}
	| LEFT OUTER_P JOIN
			{
				$$ = newJoinSpec(false, "left")
				$$.pos = $<p>1
			}
	| LEFT JOIN
			{
				$$ = newJoinSpec(false, "left")
				$$.pos = $<p>1
			}
	| RIGHT OUTER_P JOIN
			{
				$$ = newJoinSpec(false, "right")
				$$.pos = $<p>1
			}
	| RIGHT JOIN
			{
				$$ = newJoinSpec(false, "right")
				$$.pos = $<p>1
			}
	| FULL OUTER_P JOIN
			{
				$$ = newJoinSpec(false, "full")
				$$.pos = $<p>1
			}
	| FULL JOIN
			{
				$$ = newJoinSpec(false, "full")
				$$.pos = $<p>1
			}

/* The joins that take no ON or USING. */
join_no_qual:
		NATURAL JOIN
			{
				$$ = newJoinSpec(true, "inner")
				$$.pos = $<p>1
			}
	| NATURAL INNER_P JOIN
			{
				$$ = newJoinSpec(true, "inner")
				$$.pos = $<p>1
			}
	| NATURAL LEFT OUTER_P JOIN
			{
				$$ = newJoinSpec(true, "left")
				$$.pos = $<p>1
			}
	| NATURAL LEFT JOIN
			{
				$$ = newJoinSpec(true, "left")
				$$.pos = $<p>1
			}
	| NATURAL RIGHT OUTER_P JOIN
			{
				$$ = newJoinSpec(true, "right")
				$$.pos = $<p>1
			}
	| NATURAL RIGHT JOIN
			{
				$$ = newJoinSpec(true, "right")
				$$.pos = $<p>1
			}
	| NATURAL FULL OUTER_P JOIN
			{
				$$ = newJoinSpec(true, "full")
				$$.pos = $<p>1
			}
	| NATURAL FULL JOIN
			{
				$$ = newJoinSpec(true, "full")
				$$.pos = $<p>1
			}
	| CROSS JOIN
			{
				$$ = newJoinSpec(false, "cross")
				$$.pos = $<p>1
			}

/* join_qual — ON a_expr | USING '(' cols ')' [AS alias]. */
join_qual:
		ON a_expr
			{
				$$ = &joinQual{on: $2}
			}
	| USING '(' col_alias_list ')'
			{
				$$ = &joinQual{using: $3}
			}
	| USING '(' col_alias_list ')' AS ColId
			{
				$$ = &joinQual{using: $3, alias: $6}
			}

col_alias_list:
		ColId
			{
				$$ = []string{$1}
			}
	| col_alias_list ',' ColId
			{
				$$ = append($1, $3)
			}

/* tablesample_clause / opt_repeatable_clause — gram.y:14001-14020, verbatim
   shape. Two deliberate narrowings, both recorded rather than silent:

   - the method name uses ColId where upstream uses func_name. func_name is
     `type_function_name | ColId indirection`; goopg has no type_function_name
     nonterminal, and the indirection arm only exists upstream to let a
     schema-qualified method name parse. ColId already covers every spelling
     the two built-in methods and the regress corpus need (`bernoulli` is an
     IDENT, `system` is the unreserved keyword SYSTEM_P), and it is STRICTER,
     not laxer, than upstream — the direction §12 asks for when a narrowing
     is unavoidable.
   - REPEATABLE takes a_expr, as upstream does, so `REPEATABLE (1+2)` and
     `REPEATABLE (0.4)` parse as expressions rather than literals.

   Method-name VALIDATION is deliberately not done here. Upstream also defers
   it (parse_tablesample_method, parse_clause.c) so that an unknown method
   raises 42704 `tablesample method X does not exist` with a caret on the
   name, rather than a syntax error. */
tablesample_clause:
		TABLESAMPLE ColId '(' expr_list ')' opt_repeatable_clause
			{
				var rep Expr
				if r, ok := $6.(Expr); ok {
					rep = r
				}
				$$ = NewRangeTableSample($<p>2, $2, $4, rep)
			}

opt_repeatable_clause:
		REPEATABLE '(' a_expr ')'
			{
				$$ = $3
			}
	| /*EMPTY*/
			{
				$$ = nil
			}

relation_expr_opt_alias:
		qualified_name %prec UMINUS
			{
				$$ = box(rangeVarFromName($1, ""))
			}
	| qualified_name ColId
			{
				$$ = box(rangeVarFromName($1, $2))
			}
	| qualified_name AS ColId
			{
				$$ = box(rangeVarFromName($1, $3))
			}
	/* `person*` — gram.y relation_expr's inheritance-star form. It asks for
	   descendants explicitly, which is already the default, so PG and legacy
	   both parse it and record nothing; RangeVar.Only stays false. */
	| qualified_name '*'
			{
				$$ = box(rangeVarFromName($1, ""))
			}
	| qualified_name '*' ColId
			{
				$$ = box(rangeVarFromName($1, $3))
			}
	| qualified_name '*' AS ColId
			{
				$$ = box(rangeVarFromName($1, $4))
			}
	/* Alias with a COLUMN-alias list — gram.y alias_clause's
	   `AS ColId '(' name_list ')'` / `ColId '(' name_list ')'`. RangeVar.Columns
	   already carries them; only the productions were missing. */
	| qualified_name ColId '(' col_alias_list ')'
			{
				rv := rangeVarFromName($1, $2)
				rv.Columns = $4
				$$ = box(rv)
			}
	| qualified_name AS ColId '(' col_alias_list ')'
			{
				rv := rangeVarFromName($1, $3)
				rv.Columns = $5
				$$ = box(rv)
			}

/* base_table_ref — gram.y :13600 alternatives, P1.2 subset: plain relation
   (+ONLY inheritance limiter) and parenthesised subquery with the
   mandatory-in-practice alias (:1416-1452). Parenthesised join groups and
   function tables remain explicit P1.2 TODO sub-items. */
base_table_ref:
		relation_expr_opt_alias
			{
				$$ = $1
			}
	/* gram.y:13616 `relation_expr opt_alias_clause tablesample_clause`.
	   Upstream WRAPS the relation in a RangeTableSample node; goopg's FROM
	   item is a flat RangeVar, so the descriptor hangs off it instead
	   (M0134-0175). Placing the arm here rather than on each of
	   relation_expr_opt_alias's eight alternatives keeps it to one rule and
	   still covers every alias spelling, since they all reduce through
	   relation_expr_opt_alias first. No conflict with `qualified_name ColId`:
	   TABLESAMPLE is a type_func_name_keyword (kwlists_gen.y:425), so it can
	   never reduce to ColId — which is precisely why upstream put it in that
	   category. */
	| relation_expr_opt_alias tablesample_clause
			{
				rv := *$1
				if ts, ok := $2.(*RangeTableSample); ok {
					rv.TableSample = ts
				}
				$$ = box(rv)
			}
	| ONLY qualified_name opt_alias_ident
			{
				rv := rangeVarFromName($2, $3)
				rv.Only = true
				$$ = box(rv)
			}
	| '(' table_ref ')' opt_derived_alias
			{
				fe := *$2
				lateral := false
				alias := ""
				var cols []string
				if da, ok2 := $4.(*derivedAlias); ok2 && da != nil {
					alias, cols = da.alias, da.cols
					lateral = da.lateral
				}
				// The '(' offset, which is what select.go records. It used
				// to be approximated by the base item's own position (a
				// here created an unresolvable S/R against nested groups).
				pos := $<p>1
				sub := syntheticParenSelect(pos, fe)
				$$ = box(groupedJoinRangeVar(yylex.(*lexerState), pos, sub, alias, cols, lateral))
			}
	| select_with_parens opt_derived_alias
			{
				sub, ok := $1.(*SelectStmt)
				if !ok {
					lerr(yylex, "subquery in FROM did not produce SELECT", yylex.(*lexerState).lastConsumedPos())
					sub = NewSelectStmt(0)
				}
				sub.Parenthesized = true
				/* The opening PAREN — select.go anchors a derived table there, not at the inner SELECT (whose own position is now the SELECT keyword). */
				pos := $<p>1
				lateral := false
				alias := ""
				var cols []string
				if da, ok2 := $2.(*derivedAlias); ok2 && da != nil {
					alias, cols = da.alias, da.cols
					lateral = da.lateral
				}
				$$ = box(derivedRangeVar(yylex.(*lexerState), pos, sub, alias, cols, lateral))
			}
	| LATERAL_P select_with_parens opt_derived_alias
			{
				sub, ok := $2.(*SelectStmt)
				if !ok {
					lerr(yylex, "subquery in FROM did not produce SELECT", yylex.(*lexerState).lastConsumedPos())
					sub = NewSelectStmt(0)
				}
				// Legacy parseParenthesisedSelectStmt marks every
				// paren-wrapped select Parenthesized=true (:1396-1402);
				// planner stops flattening at such branches.
				sub.Parenthesized = true
				/* The opening PAREN — select.go anchors a derived table there, not at the inner SELECT (whose own position is now the SELECT keyword). */
				pos := $<p>2
				lateral := true
				alias := ""
				var cols []string
				if da, ok2 := $3.(*derivedAlias); ok2 && da != nil {
					alias, cols = da.alias, da.cols
					lateral = lateral || da.lateral
				}
				$$ = box(derivedRangeVar(yylex.(*lexerState), pos, sub, alias, cols, lateral))
			}

	| func_table_expr opt_func_alias            { $$ = box(funcRangeVar($1, $2)) }
	| LATERAL_P func_table_expr opt_func_alias  { $$ = box(funcRangeVar($2, $3)) }

/* func_table_expr — gram.y func_table :13930ish subset: name(args)
   [WITH ORDINALITY] and ROWS FROM(name(args), ...) [WITH ORDINALITY].
   Name normalization per legacy select.go:1499-1528. */
func_table_expr:
		qualified_name '(' opt_func_arg_list ')'
			{
				ft := splitFuncName($1)
				ft.ref = tableFuncCall($1.pos, funcTableName(ft.schema, ft.name), $3.(*callArgs), false)
				$$ = ft
			}
	| qualified_name '(' opt_func_arg_list ')' WITH_LA ORDINALITY
			{
				ft := splitFuncName($1)
				ft.ref = tableFuncCall($1.pos, funcTableName(ft.schema, ft.name), $3.(*callArgs), true)
				$$ = ft
			}
	| ROWS FROM '(' row_from_list ')' opt_with_ordinality
			{
				ord := $6 == ordYes
				$$ = &funcTable{ref: newTableFuncRef($<p>2, "", nil, ord, val($4))}
			}

/* opt_ordinality — gram.y :14069: WITH_LA (base_yylex substitutes
   WITH->WITH_LA before ORDINALITY), keeping this optional clause
   conflict-free against WITH-led continuations. */
opt_with_ordinality:
		/* empty */ { $$ = ordNo }
	| WITH_LA ORDINALITY { $$ = ordYes }

row_from_list:
		row_from_entry_one
			{
				$$ = box([]RowsFromEntry{*$1})
			}
	| row_from_list ',' row_from_entry_one
			{
				$$ = box(append(val($1), *$3))
			}

row_from_entry_one:
		qualified_name '(' opt_func_arg_list ')'
			{
				$$ = box(rowsFromCall($1.pos, rowsFromName($1.parts), $3.(*callArgs)))
			}
	| qualified_name '(' opt_func_arg_list ')' AS '(' column_definitions ')'
			{
				$$ = box(rowsFromCall($1.pos, rowsFromName($1.parts), $3.(*callArgs)))
				$$.ColDefs = val($7)
			}

opt_func_arg_list:
		/* empty */ { $$ = (*callArgs)(nil) }
	| func_arg_list { $$ = $1 }

/* func_arg_expr — gram.y :16160: a positional argument or a named one
   (`name => value`, `name := value`), as call_arg. */
func_arg_expr:
		a_expr                          { $$ = callArg{expr: $1} }
	| a_expr EQUALS_GREATER a_expr      { $$ = namedArg(yylex, $1, $<p>2, "=>", $3) }
	| a_expr COLON_EQUALS a_expr        { $$ = namedArg(yylex, $1, $<p>2, ":=", $3) }
	| VARIADIC func_arg_expr            { $$ = variadicArg(yylex, $<p>1, $2.(callArg)) }

func_arg_list:
		func_arg_expr                   { $$ = appendTableArg(yylex, nil, $1.(callArg)) }
	| func_arg_list ',' func_arg_expr   { $$ = appendTableArg(yylex, $1.(*callArgs).more(yylex, $<p>2), $3.(callArg)) }

/* opt_derived_alias — AS alias / bare IDENT / +column list; missing alias
   triggers the synthetic __sq_<pos> fallback (legacy :1427-1432 mirrors
   PG16). Bare-ident form accepts plain IDENT only (isAliasStart subset;
   unreserved-keyword aliases arrive with generated BareColLabel wiring at
   the next sub-phase if any corpus case needs them). */
opt_derived_alias:
		/* empty */
			{
				$$ = &derivedAlias{}
			}
	| AS ColId
			{
				$$ = &derivedAlias{alias: $2}
			}
	| ColId
			{
				// ColId, not IDENT: a bare derived-table alias may be any
				// UNRESERVED keyword, and those lex as TokenKeyword rather than
				// IDENT. TPC-DS Q90 aliases its subqueries `at` and `pt`.
				$$ = &derivedAlias{alias: $1}
			}
	| AS ColId '(' col_alias_list ')'
			{
				$$ = &derivedAlias{alias: $2, cols: $4}
			}
	| ColId '(' col_alias_list ')'
			{
				$$ = &derivedAlias{alias: $1, cols: $3}
			}

/* opt_func_alias — gram.y func_alias_clause, column_definitions is its
   TableFuncElementList. */
opt_func_alias:
		opt_derived_alias                          { $$ = $1 }
	| AS '(' column_definitions ')'            { $$ = &derivedAlias{defs: val($3)} }
	| AS ColId '(' column_definitions ')'      { $$ = &derivedAlias{alias: $2, defs: val($4)} }
	| ColId '(' column_definitions ')'         { $$ = &derivedAlias{alias: $1, defs: val($3)} }

column_definitions:
		column_definition                          { $$ = box([]ColumnDefinition{*$1}) }
	| column_definitions ',' column_definition { $$ = box(append(val($1), *$3)) }

column_definition:
		ColId col_type_name
			{ $$ = box(columnDefinition(yylex, $<p>1, $1, $2, $<p>2)) }
	| ColId SETOF col_type_name
			{
				$$ = box(columnDefinition(yylex, $<p>1, $1, $3, $<p>3))
				$$.SetOf = true
			}
	| column_definition COLLATE qualified_name
			{
				name := objectNameFromQn($3)
				$$ = $1
				$$.Collation, $$.collPos = &name, $<p>2
			}

opt_alias_ident:
		/* empty */ { $$ = "" }
	| AS ColId        { $$ = $2 }
	| ColId           { $$ = $1 }

/* group_clause / group_by_list / group_by_item — gram.y :13456-13484.
   P1.3 subset: plain a_expr items. empty_grouping_set / CUBE / ROLLUP /
   GROUPING SETS carry legacy expansion machinery and are tracked as TODO
   P1.3a. */
group_clause:
		/* empty */
			{
				$$ = nil
			}
	| GROUP_P BY group_by_list
			{
				$$ = buildGroupClause($<p>3, $3.([]*groupItem))
			}
	| GROUP_P BY ALL group_by_list
			{
				$$ = buildGroupClause($<p>4, $4.([]*groupItem))
			}
	| GROUP_P BY DISTINCT group_by_list
			{
				gc := buildGroupClause($<p>4, $4.([]*groupItem))
				if gc.sets != nil {
					gc.sets.Distinct = true
				}
				$$ = gc
			}

group_by_list:
		group_by_item
			{
				$$ = []*groupItem{$1.(*groupItem)}
			}
	| group_by_list ',' group_by_item
			{
				$$ = append($1.([]*groupItem), $3.(*groupItem))
			}

/* group_by_item — gram.y group_by_item: plain expression, ROLLUP / CUBE
   / GROUPING SETS constructs, and the empty grouping set. Legacy expands the
   constructs at PARSE time (parseGroupByElems): the flat GroupBy list keeps
   every expression in order, duplicates included, and GroupingSets holds the
   cartesian product of each element's alternatives. A parenthesised operand
   `(a, b)` arrives from the expression grammar as a RowExpr and is one unit,
   which is what legacy's own operand loop produces. */
group_by_item:
		a_expr
			{
				$$ = plainGroupItem($1)
			}
	| grouping_set
			{
				$$ = $1
			}

grouping_set:
		'(' ')'                        { $$ = groupingSetItem(GroupingSetSimple, nil) }
	| ROLLUP '(' expr_list ')'         { $$ = groupingSetItem(GroupingSetRollup, groupingUnits($3)) }
	| ROLLUP '(' ')'                   { $$ = groupingSetItem(GroupingSetRollup, nil) }
	| CUBE '(' expr_list ')'           { $$ = groupingSetItem(GroupingSetCube, groupingUnits($3)) }
	| CUBE '(' ')'                     { $$ = groupingSetItem(GroupingSetCube, nil) }
	| GROUPING SETS '(' gs_list ')'    { $$ = groupingSetsItem($4.([]*groupItem)) }

/* One GROUPING SETS operand contributes one or more sets: nested ones expand
   in place, `()` is the empty set, `(a, b)` is a RowExpr. */
gs_list:
		gs_elem                  { $$ = []*groupItem{$1.(*groupItem)} }
	| gs_list ',' gs_elem        { $$ = append($1.([]*groupItem), $3.(*groupItem)) }

gs_elem:
		a_expr
			{
				$$ = groupingSetItem(GroupingSetSimple, groupingUnits([]Expr{$1}))
			}
	| grouping_set                     { $$ = $1 }

/* sort_clause — gram.y :13196 (mandatory ORDER BY variant). */
sort_clause:
		ORDER BY sort_by_list
			{
				$$ = $3
			}

/* having_clause — gram.y :13522. */
opt_with_clause:
		/* empty */ { $$ = nil }
	| with_clause     { $$ = $1 }

/* Two flat alternatives instead of an optional opt_recursive prefix: the
   optional form creates an S/R on RECURSIVE (it is an UNRESERVED keyword,
   so it also starts cte_item's ColId); splitting lets LALR decide purely
   from the lookahead with zero conflicts (upstream parity: gram.y :13005
   uses the same two-alternative spelling). */
with_clause:
		WITH cte_list
			{
				w := NewWithClause($<p>1, false, val($2))
				if se := RewriteSearchCycle(w); se != nil {
					raiseErr(yylex, se)
				}
				$$ = w
			}
	| WITH_LA cte_list
			{
				w := NewWithClause($<p>1, false, val($2))
				if se := RewriteSearchCycle(w); se != nil {
					raiseErr(yylex, se)
				}
				$$ = w
			}
	| WITH RECURSIVE cte_list
			{
				w := NewWithClause($<p>1, true, val($3))
				if se := RewriteSearchCycle(w); se != nil {
					raiseErr(yylex, se)
				}
				$$ = w
			}

cte_list:
		cte_item
			{
				ci, _ := $1.(*cteItem)
				if ci == nil || ci.cte == nil {
					ci = &cteItem{cte: NewCommonTableExpr(0, "", nil, nil)}
				}
				$$ = box([]*CommonTableExpr{ci.cte})
			}
	| cte_list ',' cte_item
			{
				ci, _ := $3.(*cteItem)
				if ci == nil || ci.cte == nil {
					ci = &cteItem{cte: NewCommonTableExpr(0, "", nil, nil)}
				}
				$$ = box(append(val($1), ci.cte))
			}

/* cte_item — gram.y :13030ish subset: SELECT body only (DML bodies arrive
   with P3). MATERIALIZED markers per M0097-0047. */
cte_item:
		ColId cte_col_list AS opt_materialized select_with_parens opt_search_clause opt_cycle_clause
			{
				sub, ok := $5.(*SelectStmt)
				if !ok || sub == nil {
					sub = NewSelectStmt(0)
				}
				mat := $4
				cte := NewCommonTableExpr($<p>1, $1, $2, sub)
				cte.Materialized = mat
				cte.Search, _ = $6.(*CTESearchClause)
				cte.Cycle, _ = $7.(*CTECycleClause)
				$$ = &cteItem{cte: cte}
			}
	/* Data-modifying CTEs — gram.y common_table_expr's PreparableStmt body.
	   CommonTableExpr.DMLBody has existed on the AST all along; only the
	   grammar restricted the body to SelectStmt, so
	   `WITH u AS (UPDATE ... RETURNING ...) INSERT ...` was a syntax error on
	   the routed path. INSERT/UPDATE/DELETE start with distinct reserved
	   keywords, so this costs no conflict. */
	| ColId cte_col_list AS opt_materialized '(' cte_dml_body ')'
			{
				cte := NewCommonTableExpr($<p>1, $1, $2, nil)
				cte.Materialized = $4
				cte.DMLBody = $6.(Stmt)
				$$ = &cteItem{cte: cte}
			}

/* gram.y opt_search_clause / opt_cycle_clause (M0150-0165). The TO / DEFAULT
   values are AexprConst upstream; c_expr is parsed and RewriteSearchCycle
   keeps only literals. */
opt_search_clause:
		/* empty */ { $$ = nil }
	| SEARCH DEPTH FIRST_P BY col_alias_list SET ColId
			{
				$$ = &CTESearchClause{pos: $<p>1, Cols: $5, SeqColumn: $7}
			}
	| SEARCH BREADTH FIRST_P BY col_alias_list SET ColId
			{
				$$ = &CTESearchClause{pos: $<p>1, Cols: $5, BreadthFirst: true, SeqColumn: $7}
			}

opt_cycle_clause:
		/* empty */ { $$ = nil }
	| CYCLE col_alias_list SET ColId TO c_expr DEFAULT c_expr USING ColId
			{
				$$ = &CTECycleClause{pos: $<p>1, Cols: $2, MarkColumn: $4, MarkValue: $6, MarkDefault: $8, PathColumn: $10}
			}
	| CYCLE col_alias_list SET ColId USING ColId
			{
				$$ = &CTECycleClause{pos: $<p>1, Cols: $2, MarkColumn: $4, PathColumn: $6}
			}

cte_dml_body:
		insert_stmt   { $$ = $1 }
	| update_stmt     { $$ = $1 }
	| delete_stmt     { $$ = $1 }
	| merge_stmt      { $$ = $1 }

cte_col_list:
		/* empty */           { $$ = nil }
	| '(' col_alias_list ')'  { $$ = $2 }

opt_materialized:
		/* empty */    { $$ = "" }
	| MATERIALIZED         { $$ = "materialized" }
	| NOT MATERIALIZED     { $$ = "not materialized" }

having_clause:
		/* empty */
			{
				$$ = nil
			}
	| HAVING a_expr
			{
				$$ = $2
			}

/* opt_window_clause / window_definition — gram.y :13470ff subset. Flat
   alternatives mirror the inline-OVER variants in name_or_call; frame
   clauses (ROWS/RANGE ...) arrive with a later wave. */
opt_window_clause:
		/* empty */
			{
				$$ = nil
			}
	| WINDOW window_definition_list
			{
				$$ = $2
			}

window_definition_list:
		window_definition
			{
				$$ = box([]NamedWindowDef{val($1)})
			}
	| window_definition_list ',' window_definition
			{
				$$ = box(append(val($1), val($3)))
			}

window_definition:
		ColId AS '(' opt_window_spec ')'
			{
				$$ = box(NamedWindowDef{Name: $1, Def: windowAt($4, $<p>3)})
			}

/* Upstream's window_specification shape, verbatim (gram.y :16417): ONE rule
   of four optional parts, not the cross-product of spellings.
   The cross-product cannot express `OVER (w PARTITION BY x)` at all: after
   the name, deciding between reducing an empty frame tail and shifting
   PARTITION is an IDENT-vs-PARTITION pair, and both sit on the SAME
   %nonassoc level (tokens_gen/pg_grammar precedence block), so yacc resolves
   it to an ERROR — the state table shows the shift, and the parse still
   fails. `%prec Op` on the empty name is exactly how gram.y:16446 dodges it. */
opt_window_spec:
		opt_existing_window_name opt_partition_clause opt_window_sort opt_frame_tail
			{
				wd := NewWindowDef(yylex.(*lexerState).lastConsumedPos())
				wd.RefName = $1
				wd.PartitionBy = $2
				wd.OrderBy = val($3)
				if fr := $4; fr != nil {
					wd.Frame = fr
				}
				$$ = wd
			}

opt_existing_window_name:
		ColId                { $$ = $1 }
	| /* empty */ %prec Op   { $$ = "" }

opt_partition_clause:
		PARTITION BY expr_list   { $$ = $3 }
	| /* empty */                { $$ = nil }

opt_window_sort:
		ORDER BY sort_by_list    { $$ = $3 }
	| /* empty */                { $$ = nil }

opt_frame_tail:
		/* empty */
			{
				$$ = nil
			}
	| ROWS part_frame_extent part_frame_excl
			{
				$$ = finishFrame(FrameModeRows, $2.(*partFrameExtent), $3.(*partFrameExcl))
			}
	| RANGE part_frame_extent part_frame_excl
			{
				$$ = finishFrame(FrameModeRange, $2.(*partFrameExtent), $3.(*partFrameExcl))
			}
	| GROUPS part_frame_extent part_frame_excl
			{
				$$ = finishFrame(FrameModeGroups, $2.(*partFrameExtent), $3.(*partFrameExcl))
			}

part_frame_extent:
		part_frame_bound
			{
				fp := $1.(*partFrameBound)
				$$ = &partFrameExtent{start: fp.k, startOff: fp.off, end: FrameBoundCurrentRow, hasBetween: false}
			}
	| BETWEEN part_frame_bound AND part_frame_bound
			{
				s := $2.(*partFrameBound)
				e := $4.(*partFrameBound)
				$$ = &partFrameExtent{start: s.k, startOff: s.off, end: e.k, endOff: e.off, hasBetween: true}
			}

part_frame_bound:
		UNBOUNDED PRECEDING
			{ $$ = &partFrameBound{k: FrameBoundUnboundedPreceding} }
	| UNBOUNDED FOLLOWING
			{ $$ = &partFrameBound{k: FrameBoundUnboundedFollowing} }
	| CURRENT_P ROW
			{ $$ = &partFrameBound{k: FrameBoundCurrentRow} }
	| a_expr PRECEDING
			{ $$ = &partFrameBound{k: FrameBoundOffsetPreceding, off: $1} }
	| a_expr FOLLOWING
			{ $$ = &partFrameBound{k: FrameBoundOffsetFollowing, off: $1} }

part_frame_excl:
		/* empty */
			{ $$ = &partFrameExcl{} }
	| EXCLUDE CURRENT_P ROW
			{ $$ = &partFrameExcl{x: FrameExcludeCurrentRow} }
	| EXCLUDE GROUP_P
			{ $$ = &partFrameExcl{x: FrameExcludeGroup} }
	| EXCLUDE TIES
			{ $$ = &partFrameExcl{x: FrameExcludeTies} }
	| EXCLUDE NO OTHERS
			{ $$ = &partFrameExcl{} }

/* CASE WHEN ... THEN ... [ELSE ...] END — gram.y :15464 case_expr subset.
   Both forms are supported: the searched form and the simple form
   (CASE operand WHEN val THEN ...). Historical note — the simple form was
   deferred until
   P2.3 func_call lands; searched form covers TPC-H Q12/Q13. */cse_wl:
		when_then { $$ = $1 }
	| cse_wl when_then
			{
				prev := $1.(*whenList)
				nxt := $2.(*whenList)
				$$ = &whenList{items: append(prev.items, nxt.items[0])}
			}

when_then:
		WHEN a_expr THEN a_expr
			{
				$$ = &whenList{items: []CaseWhen{NewCaseWhen($2, $4)}}
			}

/* expr_list — gram.y :13944ish; reused by DISTINCT ON and later waves. */
expr_list:
		a_expr
			{
				$$ = []Expr{$1}
			}
	| expr_list ',' a_expr
			{
				$$ = append($1, $3)
			}

/* where_clause — gram.y :14074. */
where_clause:
		/* empty */
			{
				$$ = nil
			}
	| WHERE a_expr
			{
				$$ = $2
			}

/* qualified_name — gram.y :14024ish ColId('.'attr_name)*; parts kept as */
/* strings; interpretation (schema/table/column vs schema/table) happens at */
/* the consumption sites. */
qualified_name:
		ColId
			{
				/* $<p>1, NOT lastConsumedPos(): this rule is a DEFAULT
				   reduction in many states, so the lookahead has not been
				   read and lastConsumedPos points one token too far back —
				   every FuncCall built from a func_name carried the position
				   of whatever preceded the name (0 for `select rank(...)`).
				   $<p>1 is the ColId's own captured offset and is correct
				   whether or not a lookahead was taken. */
				$$ = qname{parts: []string{$1}, pos: $<p>1}
			}
	| qualified_name '.' attr_name
			{
				$$ = qname{parts: append($1.parts, $3), pos: $1.pos}
			}

/* a_expr — gram.y :15464ff, P1.1 operator subset. Precedence comes from the */
/* verbatim block above, so these rules stay flat exactly like upstream's. */
a_expr:
		c_expr
			{
				$$ = $1
			}
	| a_expr '+' a_expr
			{
				$$ = NewBinaryOp($<p>2, OpAdd, $1, $3)
			}
	| a_expr '-' a_expr
			{
				$$ = NewBinaryOp($<p>2, OpSub, $1, $3)
			}
	| a_expr '*' a_expr
			{
				$$ = NewBinaryOp($<p>2, OpMul, $1, $3)
			}
	| a_expr '/' a_expr
			{
				$$ = NewBinaryOp($<p>2, OpDiv, $1, $3)
			}
	| a_expr '%' a_expr
			{
				$$ = NewBinaryOp($<p>2, OpMod, $1, $3)
			}
	/* Exponentiation. '^' is in scan.l's {self} set and has a %left entry, but
	   no production ever consumed it, so `a ^ b` was a syntax error. */
	| a_expr '^' a_expr
			{
				$$ = NewBinaryOp($<p>2, binOp(yylex, "^"), $1, $3)
			}
	| a_expr '<' a_expr
			{
				$$ = NewBinaryOp($<p>2, OpLt, $1, $3)
			}
	| a_expr '>' a_expr
			{
				$$ = NewBinaryOp($<p>2, OpGt, $1, $3)
			}
	| a_expr '=' a_expr
			{
				$$ = NewBinaryOp($<p>2, OpEq, $1, $3)
			}
	| a_expr LESS_EQUALS a_expr
			{
				$$ = NewBinaryOp($<p>2, OpLe, $1, $3)
			}
	| a_expr GREATER_EQUALS a_expr
			{
				$$ = NewBinaryOp($<p>2, OpGe, $1, $3)
			}
	| a_expr NOT_EQUALS a_expr
			{
				$$ = NewBinaryOp($<p>2, OpNe, $1, $3)
			}
	| a_expr AND a_expr
			{
				$$ = NewBinaryOp($<p>2, OpAnd, $1, $3)
			}
	| a_expr OR a_expr
			{
				$$ = NewBinaryOp($<p>2, OpOr, $1, $3)
			}
	| NOT a_expr
			{
				$$ = NewUnaryOp($<p>1, OpNot, $2)
			}
	| '-' a_expr %prec UMINUS
			{
				$$ = foldNegate($<p>1, $2)
			}
	| '+' a_expr %prec UMINUS
			{
				$$ = NewUnaryOp($<p>1, OpUnaryPos, $2)
			}
	/* IS [NOT] NULL / TRUE / FALSE / UNKNOWN / DISTINCT FROM — gram.y
	   :15160ff IS NULL_P etc; DISTINCT FROM uses %prec IS like upstream.
	   Positions ride on the LEFT operand (content dumps strip them). */
	| a_expr IS NULL_P
			{
				$$ = NewIsNullExpr($<p>2, $1, false)
			}
	| a_expr IS NOT NULL_P
			{
				$$ = NewIsNullExpr($<p>2, $1, true)
			}
	| a_expr IS TRUE_P
			{
				$$ = NewIsBoolExpr($<p>2, $1, true, false, false)
			}
	| a_expr IS NOT TRUE_P
			{
				$$ = NewIsBoolExpr($<p>2, $1, true, false, true)
			}
	| a_expr IS FALSE_P
			{
				$$ = NewIsBoolExpr($<p>2, $1, false, true, false)
			}
	| a_expr IS NOT FALSE_P
			{
				$$ = NewIsBoolExpr($<p>2, $1, false, true, true)
			}
	| a_expr IS UNKNOWN
			{
				$$ = NewIsBoolExpr($<p>2, $1, false, false, false)
			}
	| a_expr IS NOT UNKNOWN
			{
				$$ = NewIsBoolExpr($<p>2, $1, false, false, true)
			}
	| a_expr IS DISTINCT FROM a_expr %prec IS
			{
				$$ = NewIsDistinctFromExpr($<p>2, $1, $5, false)
			}
	| a_expr IS NOT DISTINCT FROM a_expr %prec IS
			{
				$$ = NewIsDistinctFromExpr($<p>2, $1, $6, true)
			}
	/* IS [NOT] [form] NORMALIZED — gram.y :15364ff, COERCE_SQL_SYNTAX rewrite
	   to is_normalized(text[, text]), NOT-wrapped for the negated forms. */
	| a_expr IS NORMALIZED %prec IS
			{
				$$ = specialFormCall($<p>2, "is_normalized", []Expr{$1})
			}
	| a_expr IS unicode_normal_form NORMALIZED %prec IS
			{
				$$ = specialFormCall($<p>2, "is_normalized", []Expr{$1, NewStringConst($<p>3, $3)})
			}
	| a_expr IS NOT NORMALIZED %prec IS
			{
				$$ = NewUnaryOp($<p>2, OpNot, specialFormCall($<p>2, "is_normalized", []Expr{$1}))
			}
	| a_expr IS NOT unicode_normal_form NORMALIZED %prec IS
			{
				$$ = NewUnaryOp($<p>2, OpNot, specialFormCall($<p>2, "is_normalized", []Expr{$1, NewStringConst($<p>4, $4)}))
			}
	/* IS [NOT] JSON [VALUE | ARRAY | OBJECT | SCALAR] [WITH | WITHOUT UNIQUE
	   [KEYS]] — gram.y :15394 json_predicate_type_constraint /
	   json_key_uniqueness_constraint_opt (JsonIsPredicate). goopg has no
	   JsonIsPredicate node: the predicate is a keyword-syntax call of the
	   internal name "is json" (unreachable unquoted) whose second argument is
	   the SQL text that follows IS JSON, as ruleutils prints it. The NOT form
	   wraps it, as gram.y's makeNotExpr does. */
	| a_expr IS json_predicate_type_constraint json_key_uniqueness_constraint_opt %prec IS
			{
				$$ = jsonIsPredicate($<p>2, $1, $3+$4)
			}
	| a_expr IS NOT json_predicate_type_constraint json_key_uniqueness_constraint_opt %prec IS
			{
				$$ = NewUnaryOp($<p>2, OpNot, jsonIsPredicate($<p>2, $1, $4+$5))
			}
	/* Postfix spellings — gram.y :15200 ISNULL / NOTNULL. */
	| a_expr ISNULL
			{
				$$ = NewIsNullExpr($<p>2, $1, false)
			}
	| a_expr NOTNULL
			{
				$$ = NewIsNullExpr($<p>2, $1, true)
			}
	| EXISTS select_with_parens
			{
				sub, _ := $2.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = NewExistsExpr($<p>1, false, sub)
			}

	/* Generic operator terminal — gram.y `a_expr Op a_expr` (%left Op).
	   Covers || << >> ~* !~ <@ @> && -> ->> #> #>> and any future
	   multi-character spelling routed here by the adapter. */
	| a_expr COLLATE collation_name
			{
				$$ = NewCollateExpr($<p>2, $1, objectNameFromQn($3))
			}
	/* AT TIME ZONE / AT LOCAL — gram.y :15540ff. Both are rewritten into a
	   timezone() call with the ZONE argument FIRST (gram.y builds
	   makeFuncCall(timezone, list_make2($5, $1))); AT LOCAL passes the value
	   alone. Only the productions were missing — the %left AT precedence
	   declaration was already there from the verbatim block — so every
	   spelling was a hard 42601. Like TRIM these are SYNTHESISED calls, so
	   Variadic stays nil. */
	| a_expr AT TIME ZONE a_expr %prec AT
			{
				$$ = specialFormCall($<p>2, "timezone", []Expr{tzZone(yylex, $5), $1})
			}
	| a_expr AT LOCAL %prec AT
			{
				$$ = specialFormCall($<p>2, "timezone", []Expr{$1})
			}
	/* gram.y: row OVERLAPS row. A row is a c_expr here. */
	| c_expr OVERLAPS c_expr
			{
				$$ = overlapsCall(yylex, $<p>2, $1, $3)
			}
	| a_expr Op a_expr
			{
				$$ = operatorExpr($<p>2, qname{parts: []string{$2}}, $1, $3)
			}
	/* Prefix operator — gram.y `qual_Op a_expr %prec Op`. '-' and '+' arrive
	   as char terminals and have their own alternatives above. */
	| Op a_expr %prec Op
			{
				$$ = operatorExpr($<p>1, qname{parts: []string{$1}}, nil, $2)
			}
	/* Schema-qualified spellings of the two rules above — gram.y :15009 and
	   :15011 reach them through qual_Op. `%prec Op` is mandatory: the rule
	   bodies end in a nonterminal, so without it yacc would take the rule's
	   precedence from ')' . */
	| a_expr qual_op a_expr %prec Op
			{
				$$ = operatorExpr($2.pos, $2, $1, $3)
			}
	| qual_op a_expr %prec Op
			{
				$$ = operatorExpr($1.pos, $1, nil, $2)
			}
	/* op ANY/SOME/ALL — gram.y :15150ff quantified comparisons via
	   subquery_Op subset. */
	/* LIKE / ILIKE quantified over a list — legacy folds these into the IN
	   shape with the pattern operator as AnyOp (OpLike / OpNotLike / OpILike),
	   exactly like `op ANY`. */
	/* One rule per quantifier instead of one per (pattern-op x quantifier)
	   pair: the four spellings and the SOME synonym are 12 combinations, and
	   half of them (NOT ILIKE ANY / ALL / SOME, and every SOME) were simply
	   missing. */
	| a_expr like_op any_or_some '(' expr_list ')'
			{ $$ = quantifiedAny(yylex, $<p>2, $1, OpCode($2), nil, $5, $<p>5) }
	| a_expr like_op ALL '(' expr_list ')'
			{ $$ = quantifiedAll(yylex, $<p>2, $1, OpCode($2), $5, $<p>5) }
	| a_expr like_op any_or_some select_with_parens
			{
				sub, _ := $4.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = quantifiedAny(yylex, $<p>2, $1, OpCode($2), sub, nil, 0)
			}
	| a_expr like_op ALL select_with_parens
			{
				sub, _ := $4.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = NewInExpr($<p>2, $1, false, OpCode($2), true, sub, nil)
			}
	| a_expr subq_op ANY '(' expr_list ')'
			{
				$$ = quantifiedOp(yylex, $<p>2, $1, $2, false, $5, $<p>5)
			}
	| a_expr subq_op SOME '(' expr_list ')'
			{
				$$ = quantifiedOp(yylex, $<p>2, $1, $2, false, $5, $<p>5)
			}
	| a_expr subq_op ALL '(' expr_list ')'
			{
				$$ = quantifiedOp(yylex, $<p>2, $1, $2, true, $5, $<p>5)
			}
	| a_expr subq_op ANY select_with_parens
			{
				sub, _ := $4.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = quantifiedAny(yylex, $<p>2, $1, binOp(yylex, $2), sub, nil, 0)
			}
	| a_expr subq_op SOME select_with_parens
			{
				sub, _ := $4.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = quantifiedAny(yylex, $<p>2, $1, binOp(yylex, $2), sub, nil, 0)
			}
	| a_expr subq_op ALL select_with_parens
			{
				sub, _ := $4.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = NewInExpr($<p>2, $1, false, binOp(yylex, $2), true, sub, nil)
			}

	| a_expr TYPECAST cast_typename
			{
				// $3.args is the datetime targets' INLINE typmod
				// (`timestamp(3) with time zone`), which cannot ride the
				// trailing `'(' ICONST ')'` alternatives below.
				$$ = castTo(yylex, $1, *$3, nil, $<p>3, $<p>2)
			}
	| a_expr TYPECAST cast_typename '(' ICONST ')' opt_array_tail
			{
				/* castTo, NOT an inline float fold: this arm carried its own
				   copy that folded float(p) without opt_float's two range
				   checks, so `'3'::float(54)` silently became float8 and
				   `float(0)` became float4 — both hard 22023 errors upstream.
				   One implementation, one behaviour. */
				$$ = castTo(yylex, $1, $3.withArrays($7), []int64{int64($5)}, $<p>3, $<p>2)
			}
	| a_expr TYPECAST cast_typename '(' ICONST ',' signed_iconst ')' opt_array_tail
			{
				$$ = castTo(yylex, $1, $3.withArrays($9), []int64{int64($5), $7}, $<p>3, $<p>2)
			}

	/* Subscripts — gram.y :15040ff opt_slice_bound forms: base[i],
	   base[l:u], base[:u], base[l:], base[:] (M0097 array slice parity). */
	| a_expr '[' a_expr ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, false, $3, nil), $<p>2)
			}
	/* `$1[1].f`, `t.c[1].f`: an indirection of several steps. */
	| a_expr '[' a_expr ']' '.' attr_name
			{
				$$ = NewFieldSelect($1.Pos(), subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, false, $3, nil), $<p>2), $6)
			}
	| a_expr '[' a_expr ':' a_expr ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, true, $3, $5), $<p>2)
			}
	| a_expr '[' ':' a_expr ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, true, nil, $4), $<p>2)
			}
	| a_expr '[' a_expr ':' ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, true, $3, nil), $<p>2)
			}
	| a_expr '[' ':' ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, true, nil, nil), $<p>2)
			}

	/* [NOT] SIMILAR TO [+ ESCAPE] — gram.y :15080-15115; constant folding
	   via buildSimilarTo (legacy buildSimilarTo parity). */
	| a_expr SIMILAR TO a_expr %prec SIMILAR
			{
				$$ = similarTo($1, $4, nil, $<p>2, false)
			}
	| a_expr SIMILAR TO a_expr ESCAPE a_expr %prec SIMILAR
			{
				$$ = similarTo($1, $4, $6, $<p>2, false)
			}
	| a_expr NOT_LA SIMILAR TO a_expr %prec NOT_LA
			{
				$$ = similarTo($1, $5, nil, $<p>2, true)
			}
	| a_expr NOT_LA SIMILAR TO a_expr ESCAPE a_expr %prec NOT_LA
			{
				$$ = similarTo($1, $5, $7, $<p>2, true)
			}

	/* [NOT] LIKE / ILIKE [+ ESCAPE] — gram.y :15080ff. ESCAPE wraps the
	   pattern in LikeEscapePattern (legacy parity). */
	| a_expr LIKE a_expr
			{
				$$ = NewBinaryOp($<p>2, OpLike, $1, $3)
			}
	| a_expr NOT_LA LIKE a_expr
			{
				$$ = NewBinaryOp($<p>2, OpNotLike, $1, $4)
			}
	| a_expr ILIKE a_expr
			{
				$$ = NewBinaryOp($<p>2, OpILike, $1, $3)
			}
	| a_expr NOT_LA ILIKE a_expr
			{
				$$ = NewBinaryOp($<p>2, OpNotILike, $1, $4)
			}
	| a_expr LIKE a_expr ESCAPE a_expr
			{
				$$ = NewBinaryOp($<p>2, OpLike, $1, NewLikeEscapePattern($<p>4, $3, $5))
			}
	| a_expr NOT_LA LIKE a_expr ESCAPE a_expr
			{
				$$ = NewBinaryOp($<p>2, OpNotLike, $1, NewLikeEscapePattern($<p>5, $4, $6))
			}
	| a_expr ILIKE a_expr ESCAPE a_expr
			{
				$$ = NewBinaryOp($<p>2, OpILike, $1, NewLikeEscapePattern($<p>4, $3, $5))
			}
	| a_expr NOT_LA ILIKE a_expr ESCAPE a_expr
			{
				$$ = NewBinaryOp($<p>2, OpNotILike, $1, NewLikeEscapePattern($<p>5, $4, $6))
			}

	/* [NOT] IN — gram.y :15130ff in_expr (list and subquery forms). */
	| a_expr IN_P '(' expr_list ')'
			{
				$$ = NewInExpr($<p>2, $1, false, 0, false, nil, $4)
			}
	| a_expr NOT_LA IN_P '(' expr_list ')'
			{
				$$ = NewInExpr($<p>2, $1, true, 0, false, nil, $5)
			}
	| a_expr IN_P select_with_parens
			{
				sub, _ := $3.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = NewInExpr($<p>2, $1, false, 0, false, sub, nil)
			}
	| a_expr NOT_LA IN_P select_with_parens
			{
				sub, _ := $4.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = NewInExpr($<p>2, $1, true, 0, false, sub, nil)
			}

	/* [NOT] BETWEEN [SYMMETRIC] — gram.y :15190ff with b_expr operands;
	   desugars via buildBetween (legacy parseBetweenTail parity). */
	| a_expr BETWEEN b_expr AND a_expr %prec BETWEEN
			{
				$$ = buildBetween($<p>2, $1, $3, $5, false, false)
			}
	| a_expr BETWEEN SYMMETRIC b_expr AND a_expr %prec BETWEEN
			{
				$$ = buildBetween($<p>2, $1, $4, $6, false, true)
			}
	/* ASYMMETRIC is the explicit spelling of the DEFAULT, so it desugars like
	   the bare form, not like SYMMETRIC. */
	| a_expr BETWEEN ASYMMETRIC b_expr AND a_expr %prec BETWEEN
			{
				$$ = buildBetween($<p>2, $1, $4, $6, false, false)
			}
	| a_expr NOT_LA BETWEEN ASYMMETRIC b_expr AND a_expr %prec BETWEEN
			{
				$$ = buildBetween($<p>2, $1, $5, $7, true, false)
			}
	| a_expr NOT_LA BETWEEN b_expr AND a_expr %prec BETWEEN
			{
				$$ = buildBetween($<p>2, $1, $4, $6, true, false)
			}
	| a_expr NOT_LA BETWEEN SYMMETRIC b_expr AND a_expr %prec BETWEEN
			{
				$$ = buildBetween($<p>2, $1, $5, $7, true, true)
			}

/* `(expr).field` — composite field selection: gram.y c_expr
   `'(' a_expr ')' opt_indirection` with `'.' attr_name` steps
   (transformIndirection → one FieldSelect per step). Left-recursive, so
   `(q).c1.i` selects c1 and then its field i. The planner resolves each field
   against its operand's composite type, or, for a bare name, against the
   relation of that name (`(b).x` = `b.x`). Position: the '(' (M0146-0047b). */
field_select_expr:
		'(' a_expr ')' '.' attr_name
			{
				$$ = NewFieldSelect($<p>1, $2, $5)
			}
	| PARAM '.' attr_name
			{
				$$ = NewFieldSelect($<p>1, NewParamRef($<p>1, $1), $3)
			}
	| select_with_parens '.' attr_name
			{
				$$ = NewFieldSelect($<p>1, NewSubqueryExpr($<p>1, $1.(*SelectStmt)), $3)
			}
	| field_select_expr '.' attr_name
			{
				$$ = NewFieldSelect($1.Pos(), $1, $3)
			}

/* c_expr — gram.y :15640ff, P1.1 subset: literals, parameters, column refs. */
c_expr:
	/* NOT PORTED: `tbl.*` as an EXPRESSION (whole-row expansion — VALUES(n.*),
	   f(n.*)). gram.y reaches it through columnref's indirection; grafting
	   `qualified_name '.' '*'` onto c_expr here costs 20 reduce/reduce
	   conflicts (measured 2026-08-27), all of them the pre-existing
	   a_expr/b_expr c_expr split rather than anything about the star itself.
	   Target-list `tbl.*` is unaffected — it has its own target_el
	   alternative (:839). Cost recorded in docs/design/not_ralph/TODO.md. */
	/* The parenthesised expression lives HERE, in c_expr, as gram.y :15540 has
	   it — not in a_expr and b_expr as two separate copies, which is where
	   this grammar kept it until 2026-08-27. That split was the "a_expr/b_expr
	   c_expr split" behind every reduce/reduce measurement on this file: with
	   two paren rules the parser had to decide, right after '(', whether the
	   inside was an a_expr or a b_expr, and any third rule sharing the prefix
	   (a row constructor, `tbl.*`) collided with both. With one rule here the
	   row constructor beside it merely shares a prefix state and the decision
	   is made on ',' versus ')'. b_expr reaches this through `b_expr: c_expr`,
	   so `BETWEEN (x) AND y` still parses. */
		'(' a_expr ')'
			{
				$$ = $2
			}
	/* `(expr).*` — whole-row expansion of a function call's result. It is a
	   PARSE-TIME placeholder: RewriteIndirectionStarTargets (select.go) turns
	   it into a synthetic `__irs_N`-aliased FROM entry plus a qualified star,
	   and legacy runs that rewrite at the end of parseSelect. The position is
	   the '(' — legacy stamps it from the same token. */
	| '(' a_expr ')' '.' '*'
			{
				$$ = NewIndirectionStar($<p>1, $2)
			}
	| PARAM '.' '*'
			{
				$$ = NewIndirectionStar($<p>1, NewParamRef($<p>1, $1))
			}
	| select_with_parens '.' '*'
			{
				$$ = NewIndirectionStar($<p>1, NewSubqueryExpr($<p>1, $1.(*SelectStmt)))
			}
	/* `(expr).field[.field…]` — composite field selection (field_select_expr). */
	| field_select_expr
			{
				$$ = $1
			}
	/* Implicit row constructor — gram.y implicit_row (:16632), spelled with a
	   mandatory second element so it cannot collide with grouping parens.
	   Legacy builds RowExpr for this form and a plain `row(...)` FuncCall for
	   the explicit ROW(...) spelling (name_or_call already does that); it
	   rejects indirection on either, so none is offered. */
	| '(' expr_list ',' a_expr ')'
			{
				$$ = NewRowExpr($<p>1, append($2, $4))
			}
	/* `tbl.*` as an EXPRESSION — whole-row expansion: VALUES(n.*), f(n.*).
	   gram.y reaches it through columnref's indirection. Only ONE rule may
	   spell it: target_el used to carry its own copy, and the two reduced in
	   the same state — 21 reduce/reduce, one per token that can follow a
	   target entry. target_el now reaches it through a_expr like everything
	   else, and builds the same StarExpr it always did. */
	| qualified_name '.' '*'
			{
				parts := $1.parts
				schema, table := "", parts[len(parts)-1]
				if len(parts) > 1 {
					schema = parts[len(parts)-2]
				}
				$$ = NewStarExpr($1.pos, schema, table)
			}
	| CASE cse_wl END_P
			{
				wl := $2.(*whenList)
				$$ = NewCaseExpr($<p>1, nil, wl.items, nil)
			}
	| CASE cse_wl ELSE a_expr END_P
			{
				wl := $2.(*whenList)
				$$ = NewCaseExpr($<p>1, nil, wl.items, $4)
			}
	/* SIMPLE form: CASE operand WHEN value THEN ... (gram.y case_expr's
	   case_arg). NewCaseExpr has always taken an operand — only the grammar
	   was missing, so `CASE x WHEN 1 THEN 2 END` was a syntax error on the
	   routed SELECT path in every shape. WHEN is a reserved keyword and cannot
	   start an a_expr, so the operand is LALR(1)-unambiguous against the
	   searched form above. */
	| CASE a_expr cse_wl END_P
			{
				wl := $3.(*whenList)
				$$ = NewCaseExpr($<p>1, $2, wl.items, nil)
			}
	| CASE a_expr cse_wl ELSE a_expr END_P
			{
				wl := $3.(*whenList)
				$$ = NewCaseExpr($<p>1, $2, wl.items, $5)
			}
	/* B'...' / X'...' — the adapter delivers both as BCONST with legacy's
	   marker byte in the value; bitStringConst reproduces decodeBitStringLit
	   (a plain StringConst, hex expanded to bits). */
	| BCONST
			{
				$$ = bitStringConst(yylex, $<p>1, $1)
			}
	| ICONST
			{
				/* $1 is already the parsed integer (adapter fills ival). */
				$$ = NewIntegerConst($<p>1, int64($1))
			}
	| FCONST
			{
				$$ = NewNumericConst($<p>1, $1)
			}
	| SCONST
			{
				$$ = NewStringConst($<p>1, $1)
			}
	| TRUE_P
			{
				$$ = NewBooleanConst($<p>1, true)
			}
	| FALSE_P
			{
				$$ = NewBooleanConst($<p>1, false)
			}
	| NULL_P
			{
				$$ = NewNullConst($<p>1)
			}
	| PARAM
			{
				$$ = NewParamRef($<p>1, $1)
			}
	/* interval(p) 'body' — a precision typmod BEFORE the literal. Legacy
	   records it as the Qualified form with unit "second" and the precision. */
	| INTERVAL '(' ICONST ')' SCONST
			{
				if buildIntervalLit($<p>1, $5) == nil {
					$$ = NewCastExpr($<p>5, NewStringConst($<p>5, $5), ObjectName{Name: "interval"}, nil)
				} else {
					$$ = NewIntervalLitQualified($<p>1, $5, "second", true, min($3, 6), colTypmodArgs(&typeWithArgs{ct: castType{name: "interval"}}, int64(min($3, 6)))[0])
				}
			}
	| INTERVAL SCONST
			{
				/* $<p>1 — the INTERVAL keyword, where select.go's
				   tryTypedLiteral anchors the node. The error, though, points
				   at the LITERAL ($<p>2), which is the token legacy's
				   fall-through blames. */
				e := buildIntervalLit($<p>1, $2)
				if e == nil {
					/* A body that is not an interval is reported by interval_in
					   at the string, as makeStringConstCast leaves it to do. */
					e = NewCastExpr($<p>2, NewStringConst($<p>2, $2), ObjectName{Name: "interval"}, nil)
				}
				$$ = e
			}
	/* GROUPING(a, b) — the SQL-standard pseudo-function, which legacy gives
	   its OWN node rather than a FuncCall. GROUPING is a col_name_keyword, so
	   it cannot reach name_or_call's IDENT path. */
	| GROUPING '(' expr_list ')'
			{ $$ = NewGroupingCall($<p>1, $3) }
	| TYPEDLIT
			{
				/* $<ival>1 is the string's position: coerce_type reports a bad
				   literal there (makeStringConstCast), not at the type name. */
				$$ = typedLitExpr(yylex, $1, $<p>1, $<ival>1)
			}
	/* gram.y AexprConst: func_name Sconst — a typed literal of a type the
	   lexer's TYPEDLIT fold does not know (a user type: `mood 'happy'`,
	   or an unknown name, which the analyzer rejects
	   as typenameType does; `schema.type 'x'` is the lexer's TYPEDLIT
	   fold). As a grammar rule it applies only where an
	   expression is expected, so option lists (`OPTIONS (host 'x')`) are
	   untouched. M0149-0001h1a85. */
	| IDENT SCONST
			{
				rejectTypeName(yylex, "", $1, nil, $<p>1)
				$$ = newTypedLitCast($<p>2, $2, ObjectName{Name: $1}, $<p>1)
			}
	/* NCHAR Sconst and NATIONAL CHARACTER Sconst — gram.y ConstCharacter
	   Sconst; both are bpchar. */
	| NCHAR SCONST
			{ $$ = NewCastExpr($<p>2, NewStringConst($<p>2, $2), ObjectName{Name: "bpchar"}, nil) }
	| NATIONAL TYPEDLIT
			{
				/* The lexer has already folded `character 'x'`. */
				$$ = typedLitExpr(yylex, $2, $<p>2, $<ival>2)
			}
	/* Multi-word typed literals — gram.y ConstDatetime Sconst. The lexer's
	   TYPEDLIT fold needs the SCONST to follow the type name IMMEDIATELY, so
	   `TIMESTAMP WITH TIME ZONE '...'` cannot fold and needs real productions.
	   WITH/WITHOUT arrive as WITH_LA/WITHOUT_LA because base_yylex substitutes
	   them when TIME follows. */
	| TIMESTAMP WITH_LA TIME ZONE SCONST
			{ $$ = NewTypedStringLit($<p>5, "timestamptz", $5) }
	| TIMESTAMP WITHOUT_LA TIME ZONE SCONST
			{ $$ = NewTypedStringLit($<p>5, "timestamp", $5) }
	| TIME WITH_LA TIME ZONE SCONST
			{ $$ = NewTypedStringLit($<p>5, "timetz", $5) }
	| TIME WITHOUT_LA TIME ZONE SCONST
			{ $$ = NewTypedStringLit($<p>5, "time", $5) }
	/* ARRAY[...] — gram.y array_expr: the inner brackets nest WITHOUT the
	   keyword (`array[[1,2],[3,4]]`), and legacy builds nested
	   ArrayConstructorExpr for them. */
	| ARRAY array_expr
			{
				// An empty ARRAY[] carries a NIL element list, as legacy does.
				$$ = NewArrayConstructorExpr($<p>1, $2)
			}
	/* ARRAY(select) — legacy parses the body with parseSelect inside its own
	   parens, so it is neither Parenthesized nor allowed to start with '('. */
	| ARRAY '(' select_bare ')'
			{
				sub, _ := $3.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				$$ = NewArraySubqueryExpr($<p>1, sub)
			}
	| INTERVAL SCONST YEAR_P
			{ $$ = buildIntervalQualified($<p>1, $2, "year", "", -1) }
	| INTERVAL SCONST MONTH_P
			{ $$ = buildIntervalQualified($<p>1, $2, "month", "", -1) }
	| INTERVAL SCONST DAY_P
			{ $$ = buildIntervalQualified($<p>1, $2, "day", "", -1) }
	| INTERVAL SCONST HOUR_P
			{ $$ = buildIntervalQualified($<p>1, $2, "hour", "", -1) }
	| INTERVAL SCONST MINUTE_P
			{ $$ = buildIntervalQualified($<p>1, $2, "minute", "", -1) }
	| INTERVAL SCONST SECOND_P
			{ $$ = buildIntervalQualified($<p>1, $2, "second", "", -1) }
	| INTERVAL SCONST YEAR_P TO MONTH_P
			{ $$ = buildIntervalQualified($<p>1, $2, "year", "month", -1) }
	| INTERVAL SCONST DAY_P TO HOUR_P
			{ $$ = buildIntervalQualified($<p>1, $2, "day", "hour", -1) }
	| INTERVAL SCONST DAY_P TO MINUTE_P
			{ $$ = buildIntervalQualified($<p>1, $2, "day", "minute", -1) }
	| INTERVAL SCONST DAY_P TO SECOND_P
			{ $$ = buildIntervalQualified($<p>1, $2, "day", "second", -1) }
	| INTERVAL SCONST HOUR_P TO MINUTE_P
			{ $$ = buildIntervalQualified($<p>1, $2, "hour", "minute", -1) }
	| INTERVAL SCONST HOUR_P TO SECOND_P
			{ $$ = buildIntervalQualified($<p>1, $2, "hour", "second", -1) }
	| INTERVAL SCONST MINUTE_P TO SECOND_P
			{ $$ = buildIntervalQualified($<p>1, $2, "minute", "second", -1) }
	| INTERVAL SCONST SECOND_P '(' ICONST ')'
			{ $$ = buildIntervalQualified($<p>1, $2, "second", "", $5) }
	/* `<field> TO SECOND(p)` — the range form with a fractional-seconds
	   precision on its trailing field (interval.sql writes it 11 times). */
	| INTERVAL SCONST DAY_P TO SECOND_P '(' ICONST ')'
			{ $$ = buildIntervalQualified($<p>1, $2, "day", "second", $7) }
	| INTERVAL SCONST HOUR_P TO SECOND_P '(' ICONST ')'
			{ $$ = buildIntervalQualified($<p>1, $2, "hour", "second", $7) }
	| INTERVAL SCONST MINUTE_P TO SECOND_P '(' ICONST ')'
			{ $$ = buildIntervalQualified($<p>1, $2, "minute", "second", $7) }
	/* Scalar subquery. %prec UMINUS is what lets ')' SHIFT (nested parens,
	   `((SELECT 1))`) over reducing to c_expr — gram.y :16220 does the same.
	   No stamp: legacy's scalar-subquery path calls parseSelect inside its own
	   parens, so `SELECT (SELECT 1)` is Parenthesized=false there and only a
	   NESTED paren marks it; the previous action stamped unconditionally and
	   every scalar subquery was a silent parity diff. */
	| select_with_parens %prec UMINUS
			{
				sub, _ := $1.(*SelectStmt)
				if sub == nil {
					sub = NewSelectStmt(0)
				}
				/* $<p>1 — the opening paren of select_with_parens, which is
				   where ddl.go/select.go anchor a scalar subquery.
				   lastConsumedPos() lands PAST the closing paren here. */
				$$ = NewSubqueryExpr($<p>1, sub)
			}

	| name_or_call
			{
				$$ = $1
			}
	| func_expr_common_subexpr
			{
				$$ = $1
			}

/* func_expr_common_subexpr — gram.y :15812ff, restricted to the SQL value
   functions (the niladic "no-parens" family). goopg's AST has no
   SQLValueFunction node: the legacy parser emits a plain zero-arg FuncCall
   carrying the lower-cased name (internal/parser/select.go:4729-4731,
   classified by IsNoParenFuncName at :4753), so the actions below must
   reproduce that shape byte-for-byte or the differential harness diffs.

   These tokens are RESERVED, so ColId/ColLabel exclude them and nothing
   else in the grammar consumed them — before this rule every one of them
   was unreachable, which is what broke `INSERT INTO pgbench_history
   (..., mtime) VALUES (..., CURRENT_TIMESTAMP)` once INSERT was routed
   (P3.1). SYSTEM_USER is deliberately ABSENT: IsNoParenFuncName does not
   list it, so legacy treats it as a bare identifier and adding it here
   would create a parity diff, not fix one.

   The call form covers both `current_timestamp()` (legacy: parseFuncCallTail
   returns immediately on ')' leaving Args and Variadic nil) and the
   precision form `current_timestamp(3)` (Args=[IntegerConst],
   Variadic=[false] — what NewFuncCall appends for a non-star call). Passing
   $3 straight through preserves the nil, which name_or_call deliberately
   does NOT do; matching legacy is what matters here. */
func_expr_common_subexpr:
		SUBSTRING '(' substr_list ')'
			{ $$ = specialFormCall($<p>1, "substring", $3) }
	| SUBSTRING '(' expr_list ')'
			{ $$ = plainCall(specialFormCall($<p>1, "substring", $3)) }
	| SUBSTRING '(' a_expr SIMILAR a_expr ESCAPE a_expr ')'
			{ $$ = specialFormCall($<p>1, "substring", []Expr{$3, $5, $7}) }
	| OVERLAY '(' overlay_list ')'
			{ $$ = specialFormCall($<p>1, "overlay", $3) }
	| OVERLAY '(' expr_list ')'
			{ $$ = plainCall(specialFormCall($<p>1, "overlay", $3)) }
	| POSITION '(' position_list ')'
			{ $$ = specialFormCall($<p>1, "position", $3) }
	/* b_expr first in both alternatives, so the reduce after the first
	   argument is the same either way; an a_expr here would reduce/reduce. */
	| POSITION '(' b_expr ',' expr_list ')'
			{ $$ = plainCall(specialFormCall($<p>1, "position", append([]Expr{$3}, $5...))) }
	/* TRIM — gram.y :15900ff. The direction keyword picks the target function
	   (btrim / ltrim / rtrim) and trim_list REVERSES the operands: the string
	   to trim ends up first and the trim characters after it, because gram.y
	   builds it with lappend($3, $1). Legacy reproduces that ordering, so the
	   port has to as well. */
	| TRIM '(' BOTH trim_list ')'
			{
				$$ = specialFormCall($<p>1, "btrim", $4)
			}
	| TRIM '(' LEADING trim_list ')'
			{
				$$ = specialFormCall($<p>1, "ltrim", $4)
			}
	| TRIM '(' TRAILING trim_list ')'
			{
				$$ = specialFormCall($<p>1, "rtrim", $4)
			}
	| TRIM '(' trim_list ')'
			{
				$$ = specialFormCall($<p>1, "btrim", $3)
			}
	| COLLATION FOR '(' a_expr ')'
			{
				$$ = specialFormCall($<p>1, "pg_collation_for", []Expr{$4})
			}
	/* NORMALIZE(str [, form]) — gram.y :15896ff, COERCE_SQL_SYNTAX rewrite to
	   normalize(text[, text]). unicode_normal_form supplies the uppercase form
	   name as a plain StringConst arg, matching makeStringConst($5, @5). */
	| NORMALIZE '(' a_expr ')'
			{
				$$ = specialFormCall($<p>1, "normalize", []Expr{$3})
			}
	| NORMALIZE '(' a_expr ',' unicode_normal_form ')'
			{
				$$ = specialFormCall($<p>1, "normalize", []Expr{$3, NewStringConst($<p>5, $5)})
			}
	| EXTRACT '(' extract_field FROM a_expr ')'
			{
				$$ = NewExtractExpr($<p>1, $3, $5)
			}
	| CAST '(' a_expr AS cast_typename ')'
			{
				$$ = castTo(yylex, $3, *$5, nil, $<p>5, $<p>1)
			}
	/* CAST(x AS t(n)) / CAST(x AS t(p,s)) — SIBLING of the `a_expr TYPECAST
	   cast_typename '(' ... ')'` alternatives, which have carried typmods since
	   P2.5. Only the '::' spelling did: `CAST(x AS decimal(15,4))` was a syntax
	   error, and SELECT is routed, so it broke five TPC-DS queries
	   (Q18/Q49/Q61/Q75/Q90). Float-precision folding is kept identical to the
	   TYPECAST arm — legacy collapses float(p) into float4/float8. */
	| CAST '(' a_expr AS cast_typename '(' ICONST ')' opt_array_tail ')'
			{
				$$ = castTo(yylex, $3, $5.withArrays($9), []int64{int64($7)}, $<p>5, $<p>1)
			}
	| CAST '(' a_expr AS cast_typename '(' ICONST ',' signed_iconst ')' opt_array_tail ')'
			{
				$$ = castTo(yylex, $3, $5.withArrays($11), []int64{int64($7), $9}, $<p>5, $<p>1)
			}
	| sql_value_func_name
			{
				$$ = NewFuncCall($<p>1, ObjectName{pos: $<p>1, Name: $1}, nil, false)
			}
	| sql_value_func_name '(' opt_func_call_args ')'
			{
				$$ = NewFuncCall($<p>1, ObjectName{pos: $<p>1, Name: $1}, $3, false)
			}

/* sql_value_func_name — the exact eleven names IsNoParenFuncName accepts.
   Keep this list and internal/parser/select.go:4753-4762 in sync: they are
   sibling paths (encode/decode-style) and a name present in only one of
   them is a silent parity diff. */
trim_list:
		a_expr FROM expr_list   { $$ = append($3, $1) }
	| FROM expr_list            { $$ = $2 }
	| expr_list                 { $$ = $1 }

/* unicode_normal_form — gram.y :16789ff. Bare unquoted identifiers (NFC is an
   unreserved keyword, not a string literal), fed as a StringConst arg to
   normalize()/is_normalized(). */
unicode_normal_form:
		NFC			{ $$ = "NFC" }
	| NFD			{ $$ = "NFD" }
	| NFKC			{ $$ = "NFKC" }
	| NFKD			{ $$ = "NFKD" }

json_predicate_type_constraint:
	JSON %prec UNBOUNDED		{ $$ = "" }
	| JSON VALUE_P			{ $$ = "" }
	| JSON ARRAY			{ $$ = " ARRAY" }
	| JSON OBJECT_P			{ $$ = " OBJECT" }
	| JSON SCALAR			{ $$ = " SCALAR" }

/* KEYS is a noise word; the KEYS-less forms take a precedence below KEYS
   (gram.y's comment on json_key_uniqueness_constraint_opt). */
json_key_uniqueness_constraint_opt:
	WITH UNIQUE KEYS			{ $$ = " WITH UNIQUE KEYS" }
	| WITH UNIQUE %prec UNBOUNDED		{ $$ = " WITH UNIQUE KEYS" }
	| WITHOUT UNIQUE KEYS			{ $$ = "" }
	| WITHOUT UNIQUE %prec UNBOUNDED	{ $$ = "" }
	| /* EMPTY */ %prec UNBOUNDED		{ $$ = "" }

sql_value_func_name:
		CURRENT_TIMESTAMP	{ $$ = "current_timestamp" }
	| CURRENT_DATE		{ $$ = "current_date" }
	| CURRENT_TIME		{ $$ = "current_time" }
	| LOCALTIMESTAMP	{ $$ = "localtimestamp" }
	| LOCALTIME		{ $$ = "localtime" }
	| CURRENT_USER		{ $$ = "current_user" }
	| SESSION_USER		{ $$ = "session_user" }
	| USER			{ $$ = "user" }
	| CURRENT_ROLE		{ $$ = "current_role" }
	| CURRENT_CATALOG	{ $$ = "current_catalog" }
	| CURRENT_SCHEMA	{ $$ = "current_schema" }

/* b_expr — gram.y :15040ff subset: the operand grammar for predicates that
   must not swallow AND/BETWEEN/IN/LIKE keywords. Kept name-identical to
   upstream for greppability; grows alongside a_expr waves. */
b_expr:
		c_expr
			{
				$$ = $1
			}
	| b_expr '+' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpAdd, $1, $3)
			}
	| b_expr '-' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpSub, $1, $3)
			}
	| b_expr '*' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpMul, $1, $3)
			}
	| b_expr '/' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpDiv, $1, $3)
			}
	| b_expr '%' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpMod, $1, $3)
			}
	| b_expr '<' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpLt, $1, $3)
			}
	| b_expr '>' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpGt, $1, $3)
			}
	| b_expr '=' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpEq, $1, $3)
			}
	| b_expr LESS_EQUALS b_expr
			{
				$$ = NewBinaryOp($<p>2, OpLe, $1, $3)
			}
	| b_expr GREATER_EQUALS b_expr
			{
				$$ = NewBinaryOp($<p>2, OpGe, $1, $3)
			}
	| b_expr NOT_EQUALS b_expr
			{
				$$ = NewBinaryOp($<p>2, OpNe, $1, $3)
			}
	/* b_expr's own unary signs and generic operator — gram.y gives b_expr the
	   same four (`'+' b_expr`, `'-' b_expr`, `b_expr qual_Op b_expr`,
	   `qual_Op b_expr`). Without them BETWEEN, whose operands are b_expr,
	   rejected every signed bound: `BETWEEN -1e6 AND 1e6`. */
	| '-' b_expr %prec UMINUS
			{
				$$ = foldNegate($<p>1, $2)
			}
	| '+' b_expr %prec UMINUS
			{
				$$ = NewUnaryOp($<p>1, OpUnaryPos, $2)
			}
	| b_expr '[' a_expr ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, false, $3, nil), $<p>2)
			}
	| b_expr '[' a_expr ']' '.' attr_name
			{
				$$ = NewFieldSelect($1.Pos(), subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, false, $3, nil), $<p>2), $6)
			}
	| b_expr '[' a_expr ':' a_expr ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, true, $3, $5), $<p>2)
			}
	| b_expr '[' ':' a_expr ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, true, nil, $4), $<p>2)
			}
	| b_expr '[' a_expr ':' ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, true, $3, nil), $<p>2)
			}
	| b_expr '[' ':' ']'
			{
				$$ = subscriptAfter(yylex, NewArraySubscriptExpr($<p>2, $1, true, nil, nil), $<p>2)
			}
	/* gram.y b_expr also has TYPECAST; POSITION's operands are b_expr, and
	   strings.sql writes POSITION('x'::bytea IN ''::bytea). */
	| b_expr TYPECAST cast_typename
			{
				$$ = castTo(yylex, $1, *$3, nil, $<p>3, $<p>2)
			}
	| b_expr TYPECAST cast_typename '(' ICONST ')' opt_array_tail
			{
				$$ = castTo(yylex, $1, $3.withArrays($7), []int64{int64($5)}, $<p>3, $<p>2)
			}
	| b_expr TYPECAST cast_typename '(' ICONST ',' signed_iconst ')' opt_array_tail
			{
				$$ = castTo(yylex, $1, $3.withArrays($9), []int64{int64($5), $7}, $<p>3, $<p>2)
			}
	| b_expr '^' b_expr
			{
				$$ = NewBinaryOp($<p>2, OpPow, $1, $3)
			}
	| b_expr Op b_expr
			{
				$$ = operatorExpr($<p>2, qname{parts: []string{$2}}, $1, $3)
			}
	| Op b_expr %prec Op
			{
				$$ = operatorExpr($<p>1, qname{parts: []string{$1}}, nil, $2)
			}
	/* b_expr's qual_Op pair — gram.y :15488 and :15490. BETWEEN's operands are
	   b_expr, so without these `x BETWEEN OPERATOR(pg_catalog.-) 1 AND 1` and
	   `a OPERATOR(pg_catalog.||) b BETWEEN ...` would not parse. */
	| b_expr qual_op b_expr %prec Op
			{
				$$ = operatorExpr($2.pos, $2, $1, $3)
			}
	| qual_op b_expr %prec Op
			{
				$$ = operatorExpr($1.pos, $1, nil, $2)
			}

opt_func_call_args:
		/* empty */ { $$ = nil }
	| expr_list  { $$ = $1 }

/* opt_call_args — the name_or_call argument list, which unlike
   opt_func_call_args may carry VARIADIC per argument (gram.y func_arg_expr /
   func_arg_list). ARRAY[...] and the SQL value functions keep the plain list. */
opt_call_args:
		/* empty */                    { $$ = (*callArgs)(nil) }
	| call_arg_list                    { $$ = $1 }

call_arg_list:
		call_arg                       { $$ = appendCallArg(yylex, nil, $1.(callArg)) }
	| call_arg_list ',' call_arg       { $$ = appendCallArg(yylex, $1.(*callArgs).more(yylex, $<p>2), $3.(callArg)) }

/* The name is an a_expr rather than a ColId so that it cannot be ambiguous
   with the positional alternative; namedArg takes the name out of it. */
call_arg:
		a_expr                         { $$ = callArg{expr: $1} }
	| VARIADIC call_arg                { $$ = variadicArg(yylex, $<p>1, $2.(callArg)) }
	| a_expr EQUALS_GREATER a_expr     { $$ = namedArg(yylex, $1, $<p>2, "=>", $3) }
	| a_expr COLON_EQUALS a_expr       { $$ = namedArg(yylex, $1, $<p>2, ":=", $3) }

/* name_or_call — merged ColumnRef/FuncCall disambiguation: after
   qualified_name, seeing '(' shifts into FuncCall; anything else reduces
   ColumnRef. Single nonterminal = zero S/R conflicts. */
name_or_call:
	/* gram.y's func_name is type_function_name, which ADMITS
	   type_func_name_keyword; ColId does not, so `left('ahoj', 2)` and
	   `right(...)` were hard 42601s. Only the CALL form is added: legacy reads
	   a BARE `left` as a column reference, so routing the bare spelling here
	   too would change its node rather than fix an error.

	   The list is spelled out rather than reusing the generated
	   type_func_name_keyword nonterminal, and omits exactly one token from it:
	   CURRENT_SCHEMA, which is ALSO a sql_value_func_name. Reusing the
	   generated list makes that token reducible two ways and costs a
	   reduce/reduce conflict — resolved correctly by rule order, but the
	   conflict gate does not admit reduce/reduce. TestFuncNameKeywordListInSync
	   pins this list against kwlists_gen.y so it cannot drift. */
		func_name_keyword '(' opt_call_args ')'
			{
				$$ = callFuncExpr($<p>1, ObjectName{pos: $<p>1, Name: lowerIdent($1)}, $3.(*callArgs))
			}
	| qualified_name
			{
				$$ = columnRefFromParts($1)
			}
	| qualified_name '(' opt_call_args ')'
			{
				ft := splitFuncName($1)
				// Pass $3 through NIL. Legacy's parseFuncCallTail returns on the
				// empty-parens path without touching fc.Args (select.go:4778), so
				// `now()` is Args=∅; coercing to []Expr{} made every
				// non-OVER zero-arg call a parity diff. The OVER alternatives
				// below already pass $3 straight through.
				$$ = callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
			}
	| qualified_name '(' '*' ')'
			{
				ft := splitFuncName($1)
				_ = ft
				$$ = NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, nil, true)
			}
	| qualified_name '(' '*' ')' filter_clause
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, nil, true)
				fc.Filter = $5.(Expr)
				$$ = fc
			}
	| qualified_name '(' '*' ')' filter_clause OVER ColId
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, nil, true)
				fc.Filter = $5.(Expr)
				fc.Over = NewBareWindowRef($<p>7, $7)
				$$ = fc
			}
	| qualified_name '(' '*' ')' filter_clause OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, nil, true)
				fc.Filter = $5.(Expr)
				fc.Over = windowAt($8, $<p>7)
				$$ = fc
			}
	| qualified_name '(' '*' ')' OVER ColId
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, nil, true)
				fc.Over = NewBareWindowRef($<p>6, $6)
				$$ = fc
			}
	| qualified_name '(' '*' ')' OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, nil, true)
				fc.Over = windowAt($7, $<p>6)
				$$ = fc
			}
	| qualified_name '(' DISTINCT expr_list ')' OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				fc.Over = windowAt($8, $<p>7)
				$$ = fc
			}
	| qualified_name '(' DISTINCT expr_list ')'
			{
				ft := splitFuncName($1)
				_ = ft
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				$$ = fc
			}
	| qualified_name '(' DISTINCT expr_list ')' filter_clause
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				fc.Filter, _ = $6.(Expr)
				$$ = fc
			}
	| qualified_name '(' DISTINCT expr_list ')' OVER ColId
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				fc.Over = NewBareWindowRef($<p>7, $7)
				$$ = fc
			}
	| qualified_name '(' opt_call_args ')' OVER ColId
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.Over = NewBareWindowRef($<p>6, $6)
				$$ = fc
			}
	/* ONE arm over opt_window_spec, replacing six hand-inlined spellings of
	   the same window body. The cross-product was missing exactly one cell —
	   `OVER (w PARTITION BY x)` — and that form has to PARSE so parse-analysis
	   can raise "cannot override PARTITION BY clause of window w". gram.y has
	   a single window_specification for the same reason. */
	| qualified_name '(' opt_call_args ')' OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.Over = windowAt($7, $<p>6)
				$$ = fc
			}
	| qualified_name '(' call_arg_list ORDER BY sort_by_list ')'
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.OrderBy = val($6)
				$$ = fc
			}
	/* ... and with a window on top. gram.y reaches this through one
	   func_application feeding over_clause; here every combination is its own
	   alternative, so the OVER pair needs writing out or
	   `sum(x ORDER BY y) OVER ()` is a syntax error. */
	| qualified_name '(' call_arg_list ORDER BY sort_by_list ')' OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.OrderBy = val($6)
				fc.Over = windowAt($10, $<p>9)
				$$ = fc
			}
	| qualified_name '(' call_arg_list ORDER BY sort_by_list ')' OVER ColId
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.OrderBy = val($6)
				fc.Over = NewBareWindowRef($<p>9, $9)
				$$ = fc
			}
	/* expr_list, like the other DISTINCT alternatives — a call_arg_list here
	   reduce/reduces against them on ','. */
	| qualified_name '(' DISTINCT expr_list ORDER BY sort_by_list ')'
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				fc.OrderBy = val($7)
				$$ = fc
			}
	/* gram.y's func_expr = func_application within_group_clause filter_clause
	   over_clause, one rule with every clause optional; each cross-product
	   cell below is one instantiation of it. aggregates.sql reaches
	   `aggfns(distinct a,b,c order by a,c using ~<~,b) filter (where a > 1)`
	   and `sum(two order by two) filter (where two > 1)`, so the
	   args-ORDER-BY(+DISTINCT) × FILTER(+OVER) cells must exist. */
	| qualified_name '(' DISTINCT expr_list ORDER BY sort_by_list ')' filter_clause
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				fc.OrderBy = val($7)
				fc.Filter = $9.(Expr)
				$$ = fc
			}
	| qualified_name '(' DISTINCT expr_list ORDER BY sort_by_list ')' filter_clause OVER ColId
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				fc.OrderBy = val($7)
				fc.Filter = $9.(Expr)
				fc.Over = NewBareWindowRef($<p>11, $11)
				$$ = fc
			}
	| qualified_name '(' DISTINCT expr_list ORDER BY sort_by_list ')' filter_clause OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				fc.OrderBy = val($7)
				fc.Filter = $9.(Expr)
				fc.Over = windowAt($12, $<p>11)
				$$ = fc
			}
	| qualified_name '(' opt_call_args ')' filter_clause
			{
				ft := splitFuncName($1)
				_ = ft
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.Filter = $5.(Expr)
				$$ = fc
			}
	| qualified_name '(' opt_call_args ')' filter_clause OVER ColId
			{
				ft := splitFuncName($1)
				_ = ft
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.Filter = $5.(Expr)
				fc.Over = NewBareWindowRef($<p>7, $7)
				$$ = fc
			}
	| qualified_name '(' opt_call_args ')' filter_clause OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				_ = ft
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.Filter = $5.(Expr)
				fc.Over = windowAt($8, $<p>7)
				$$ = fc
			}
	/* args-ORDER-BY × FILTER (+OVER) cells — `sum(two order by two) filter
	   (where two > 1)` (aggregates.sql presort check). */
	| qualified_name '(' call_arg_list ORDER BY sort_by_list ')' filter_clause
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.OrderBy = val($6)
				fc.Filter = $8.(Expr)
				$$ = fc
			}
	| qualified_name '(' call_arg_list ORDER BY sort_by_list ')' filter_clause OVER ColId
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.OrderBy = val($6)
				fc.Filter = $8.(Expr)
				fc.Over = NewBareWindowRef($<p>10, $10)
				$$ = fc
			}
	| qualified_name '(' call_arg_list ORDER BY sort_by_list ')' filter_clause OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.OrderBy = val($6)
				fc.Filter = $8.(Expr)
				fc.Over = windowAt($11, $<p>10)
				$$ = fc
			}
	| qualified_name '(' opt_call_args ')' within_group_clause
			{
				ft := splitFuncName($1)
				_ = ft
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				if wg, ok := $5.([]SortBy); ok {
					fc.WithinGroup = wg
				}
				$$ = fc
			}
	| qualified_name '(' DISTINCT expr_list ')' within_group_clause
			{
				ft := splitFuncName($1)
				_ = ft
				fc := NewFuncCall($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $4, false)
				fc.Distinct = true
				if wg, ok := $6.([]SortBy); ok {
					fc.WithinGroup = wg
				}
				$$ = fc
			}
	/* within_group_clause × filter_clause cell — `percentile_disc(0.5)
	   within group (order by thousand) filter (where hundred=1)`
	   (aggordview1, aggregates.sql). gram.y attaches agg_filter after
	   agg_order in the same production. */
	| qualified_name '(' opt_call_args ')' within_group_clause filter_clause
			{
				ft := splitFuncName($1)
				_ = ft
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				if wg, ok := $5.([]SortBy); ok {
					fc.WithinGroup = wg
				}
				fc.Filter = $6.(Expr)
				$$ = fc
			}
	/* The analysis refuses OVER with WITHIN GROUP. */
	| qualified_name '(' opt_call_args ')' within_group_clause OVER ColId
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.WithinGroup = $5.([]SortBy)
				fc.Over = NewBareWindowRef(yylex.(*lexerState).lastConsumedPos(), $7)
				$$ = fc
			}
	| qualified_name '(' opt_call_args ')' within_group_clause OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.WithinGroup = $5.([]SortBy)
				fc.Over = windowAt($8, $<p>6)
				$$ = fc
			}
	| qualified_name '(' opt_call_args ')' within_group_clause filter_clause OVER ColId
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.WithinGroup = $5.([]SortBy)
				fc.Filter = $6.(Expr)
				fc.Over = NewBareWindowRef(yylex.(*lexerState).lastConsumedPos(), $8)
				$$ = fc
			}
	| qualified_name '(' opt_call_args ')' within_group_clause filter_clause OVER '(' opt_window_spec ')'
			{
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.WithinGroup = $5.([]SortBy)
				fc.Filter = $6.(Expr)
				fc.Over = windowAt($9, $<p>7)
				$$ = fc
			}
	/* args-ORDER-BY × within_group_clause: gram.y's func_expr action raises
	   "cannot use multiple ORDER BY clauses with WITHIN GROUP" (42601, at
	   parser_errposition(@2) = the WITHIN token) when agg_order was already
	   set by func_application; reproduce the raise, not the merge. */
	| qualified_name '(' call_arg_list ORDER BY sort_by_list ')' within_group_clause
			{
				raiseErr(yylex, &SyntaxError{
					Pos:     $<p>8,
					Message: "cannot use multiple ORDER BY clauses with WITHIN GROUP",
					Raw:     true,
				})
				ft := splitFuncName($1)
				fc := callFuncExpr($1.pos, ObjectName{pos: $1.pos, Schema: ft.schema, Name: ft.name}, $3.(*callArgs))
				fc.OrderBy = val($6)
				$$ = fc
			}

/* filter_clause / within_group_clause — gram.y :15230ff */
filter_clause:
		FILTER '(' WHERE a_expr ')'
			{
				$$ = $4
			}

within_group_clause:
		WITHIN GROUP_P '(' ORDER BY sort_by_list ')'
			{
				/* $6, not $5: WITHIN=1 GROUP=2 '('=3 ORDER=4 BY=5 list=6.
				   $5 is the BY keyword, so the type assertion at every call
				   site silently failed and FuncCall.WithinGroup stayed empty
				   — `rank(...) WITHIN GROUP (ORDER BY x)` parsed as a plain
				   rank() call and resolved to "function rank does not
				   exist". canonDump does print WithinGroup; no parity case
				   covered the form. */
				$$ = val($6)
			}

/* subq_op — gram.y :15150 subquery_Op subset: comparison operators legal
   before ANY/SOME/ALL. Char literals + named terminals, plus subquery_Op's
   `OPERATOR '(' any_operator ')'` arm (gram.y:16674) through qual_op —
   pg_dump's -t / -T / --filter emit `relkind OPERATOR(pg_catalog.=) ANY
   (array[...])`, which failed with a syntax error at ANY (M0122-0015b).
   yyVAL starts as qual_op's symbol, so $<p> is the OPERATOR keyword's
   offset, where upstream anchors the A_Expr. */
subq_op:
		Op        { $$ = $1 }
	| qual_op       { $$ = dottedName($1) }
	| '='           { $$ = "=" }
	| '<'           { $$ = "<" }
	| '>'           { $$ = ">" }
	| LESS_EQUALS    { $$ = "<=" }
	| GREATER_EQUALS { $$ = ">=" }
	| NOT_EQUALS     { $$ = "<>" }

/* qual_op — the OPERATOR(...) half of gram.y's `qual_Op` (gram.y:16658).
   Upstream's qual_Op is `Op | OPERATOR '(' any_operator ')'`; the bare-Op half
   already has its own alternatives on a_expr/b_expr (and '+' '-' '=' '<' '>'
   arrive as char terminals with alternatives of their own), so only the
   parenthesised spelling is new. Kept as a SEPARATE nonterminal rather than
   folded into the existing `a_expr Op a_expr` rules so those proven rules and
   their positions are untouched.

   The operand is any_operator_name (goopg_ext.y), which is already gram.y's
   `any_operator` minus the >1-qualifier recursion.

   qname.pos carries the OPERATOR keyword's offset, which is where upstream
   anchors the resulting A_Expr (`@2` of gram.y:15009 is the start of qual_Op).
   psql reaches this rule on every `\d <pattern>` meta-command: processSQLNamePattern
   (postgres/src/fe_utils/string_utils.c:1121-1152) emits
   `<namevar> OPERATOR(pg_catalog.~) '^(pat)$' COLLATE pg_catalog.default`. */
qual_op:
		OPERATOR '(' any_operator_name ')'
			{
				$$ = qname{parts: $3.parts, pos: $<p>1}
			}

/* Identifier context aliases — gram.y :17632-17720. Generated lists come */
/* from kwlists_gen.y. */
ColId:
		IDENT
			{
				$$ = $1
			}
	| unreserved_keyword
			{
				$$ = $1
			}
	| col_name_keyword
			{
				$$ = $1
			}

ColLabel:
		IDENT
			{
				$$ = $1
			}
	| unreserved_keyword
			{
				$$ = $1
			}
	| col_name_keyword
			{
				$$ = $1
			}
	| type_func_name_keyword
			{
				$$ = $1
			}

/* as_col_label is upstream's ColLabel: everything this grammar's ColLabel takes
   PLUS the reserved keywords. `SELECT true AS true` and `SELECT f1 AS five` are
   both ordinary regress spellings.

   It is a SEPARATE nonterminal rather than a widening of ColLabel because
   ColLabel's other user is set_value_atom (goopg_ext.y:951), and admitting
   reserved words there makes `SET ROLE TO x` ambiguous — TO becomes a candidate
   VALUE for `SET ROLE`, and the shift that wins would swallow it. */
/* A collation name may be schema-qualified; legacy's parseCollationName keeps
   only the LAST component, so `pg_catalog."C"` and `"C"` are the same value. */
/* The pattern operator of a quantified LIKE, as its AST Op. */
like_op:
		LIKE              { $$ = int(OpLike) }
	| ILIKE               { $$ = int(OpILike) }
	| NOT_LA LIKE         { $$ = int(OpNotLike) }
	| NOT_LA ILIKE        { $$ = int(OpNotILike) }

/* SOME is upstream's synonym for ANY (gram.y sub_type). */
any_or_some:
		ANY       { }
	| SOME        { }

/* gram.y spells the COLLATE operand `any_name` (:14867), and any_name's second
   component is `attrs: '.' attr_name` with `attr_name: ColLabel` (:9161,
   :17724) — ColLabel there is upstream's all-keywords label, which this
   grammar calls as_col_label. Using ColId for it rejected `COLLATE
   pg_catalog.default`, the spelling psql appends to every pattern-matching
   \d query (processSQLNamePattern, fe_utils/string_utils.c:1121) and the one
   `default` is RESERVED in, so it is unreachable through ColId. */
collation_name:
		ColId                    { $$ = qname{parts: []string{$1}, pos: $<p>1} }
	| ColId '.' as_col_label     { $$ = qname{parts: []string{$1, $3}, pos: $<p>1} }

as_col_label:
		ColLabel          { $$ = $1 }
	| reserved_keyword    { $$ = $1 }

BareColLabel:
		IDENT
			{
				$$ = $1
			}
	| bare_label_keyword
			{
				$$ = $1
			}

/* extract_field — gram.y :14085 extract_list subset (the datetime fields
   TPC-H uses; full list arrives with P2.5). Lowercased via helper so the
   grammar prologue needs no extra import. */
extract_field:
		IDENT            { $$ = lowerIdent($1) }
	| YEAR_P           { $$ = "year" }
	| MONTH_P          { $$ = "month" }
	| DAY_P            { $$ = "day" }
	| HOUR_P           { $$ = "hour" }
	| MINUTE_P         { $$ = "minute" }
	| SECOND_P         { $$ = "second" }

/* cast_target — P2.5 slice of gram.y Typename for cast positions (:: and CAST).
   Zero-conflict architecture: tokens starting multi-word forms are EXCLUDED
   from cast_ident so each input has exactly one derivation. Canonicalization
   mirrors legacy parseMultiWordTypeName (ddl.go:5278). Schema-qualified and
   array-typmod forms stay deferred (TODO P2.5). */
/* interval_qual is deliberately NON-empty: an empty alternative here would
   reduce right after INTERVAL and decide one token before the field keyword is
   visible, the mid-rule trap documented in the playbook. A bare INTERVAL keeps
   reaching cast_ident instead. */
interval_qual:
		iv_field                              { $$ = box(ivQual{hi: $1, prec: -1}) }
	/* A single field may carry its own precision (`interval second(2)`), which
	   is NOT the same as `interval(2)`: the range mask differs. */
	| iv_field '(' ICONST ')'                 { $$ = box(ivQual{hi: $1, prec: $3}) }
	| iv_field TO iv_field                    { $$ = box(ivQual{hi: $1, lo: $3, prec: -1}) }
	| iv_field TO iv_field '(' ICONST ')'     { $$ = box(ivQual{hi: $1, lo: $3, prec: $5}) }

iv_field:
		YEAR_P     { $$ = "year" }
	| MONTH_P      { $$ = "month" }
	| DAY_P        { $$ = "day" }
	| HOUR_P       { $$ = "hour" }
	| MINUTE_P     { $$ = "minute" }
	| SECOND_P     { $$ = "second" }

cast_target:
		cast_ident
			{ $$ = box(castType{name: $1}) }
	| DOUBLE_P double_tail
			{ $$ = box(castType{name: "float8"}) }
	| character_word VARYING
			{ $$ = box(castType{name: "varchar"}) }
	| NATIONAL character_word VARYING
			{ $$ = box(castType{name: "varchar"}) }
	| character_word
			{ $$ = box(castType{name: lowerIdent($1)}) }
	| NATIONAL character_word
			{ $$ = box(castType{name: "character"}) }
	| BIT VARYING
			{ $$ = box(castType{name: "varbit"}) }
	| BIT
			{ $$ = box(castType{name: "bit"}) }
	| TIME opt_tzmark
			{ $$ = box(castType{name: tzJoin("time", $2)}) }
	| TIMESTAMP opt_tzmark
			{ $$ = box(castType{name: tzJoin("timestamp", $2)}) }
	/* gram.y ConstDatetime's counted forms. The precision sits BEFORE the tz
	   mark, so col_type_name's trailing typmod suffix cannot express them and
	   `time(2) with time zone` was a hard 42601. */
	| TIME '(' ICONST ')' opt_tzmark
			{ $$ = box(castType{name: tzJoin("time", $5), args: []int64{int64($3)}}) }
	| TIMESTAMP '(' ICONST ')' opt_tzmark
			{ $$ = box(castType{name: tzJoin("timestamp", $5), args: []int64{int64($3)}}) }
	| IDENT '.' ColId
			{ $$ = box(castType{schema: $1, name: $3}) }
	/* INTERVAL <hi> [TO <lo>] [(p)] — gram.y ConstInterval opt_interval. The
	   fields cannot ride col_type_name's trailing typmod suffix (they are bare
	   keywords, not a parenthesised number), so `interval year to month` was a
	   hard 42601 in EVERY routed position: column definitions and casts alike. */
	| INTERVAL interval_qual
			{
				typmod, ok := IntervalQualTypmod($2.hi, $2.lo, $2.prec)
				if !ok {
					yylex.Error("invalid interval field combination")
					return 1
				}
				$$ = box(castType{name: "interval", args: []int64{typmod}})
			}

/* cast_typename — cast_target plus optional array suffixes ("int[]" folds
   into Name, legacy parity). */
cast_typename:
		cast_target opt_array_tail
			{
				$$ = box($1.withArrays($2))
			}

opt_array_tail:
		opt_array_bounds
	| ARRAY %prec UMINUS       { $$ = 1 } /* '[' is of the type */
	| ARRAY '[' ICONST ']'     { $$ = 1 }

opt_array_bounds:
		/* empty */ %prec UMINUS { $$ = 0 } /* '[' is of the type */
	| '[' ']' opt_array_bounds { $$ = $3 + 1 }
	| '[' ICONST ']' opt_array_bounds { $$ = $4 + 1 } /* bounds are not enforced (gram.y opt_array_bounds) */

character_word:
		CHARACTER  { $$ = "character" }
	| CHAR_P      { $$ = "char" }
	| NCHAR       { $$ = "character" } /* legacy: bare nchar aliases character */

double_tail:
		/* empty */ { $$ = "double" }
	| PRECISION    { $$ = "precision" }

opt_tzmark:
		/* empty */             { $$ = "" }
	| WITH_LA TIME ZONE       { $$ = "tz" }
	| WITHOUT_LA TIME ZONE    { $$ = "" }

/* cast_ident — single-word type names legal bare in cast position. Enumerates
   col_name type tokens + unreserved ones legacy accepts; EXCLUDES every
   starter of the multi-word alternatives above so lookahead never has two
   derivations (the P2.5 trap documented in TODO). */
cast_ident:
		IDENT        { $$ = $1 }
	| VARCHAR       { $$ = "varchar" }
	| TEXT_P        { $$ = "text" }
	| NAME_P        { $$ = "name" }
	| BIGINT        { $$ = "bigint" }
	| INT_P         { $$ = "int" }
	| INTEGER       { $$ = "integer" }
	| SMALLINT      { $$ = "smallint" }
	| FLOAT_P       { $$ = "float" }
	| REAL          { $$ = "real" }
	| NUMERIC       { $$ = "numeric" }
	| DECIMAL_P     { $$ = "decimal" }
	| DEC           { $$ = "decimal" }
	| BOOLEAN_P     { $$ = "boolean" }
	| INTERVAL      { $$ = "interval" }
	| UNKNOWN       { $$ = "unknown" }
	/* Keyword-tokenised type names. Measured against legacy, json / xml / path
	   are the ONLY three names it accepts in cast position that do not already
	   arrive as IDENT — every other candidate (jsonb, bytea, uuid, inet,
	   money, the geometric types, ...) is a plain identifier and reaches
	   cast_ident's IDENT alternative unchanged. */
	| JSON          { $$ = "json" }
	| XML_P         { $$ = "xml" }
	| PATH          { $$ = "path" }
	/* label is an UNRESERVED keyword (kwlist.h:251) — PG accepts it as a type
	   name in every position (a user DOMAIN may legitimately be named label;
	   the pg_dump DU-002 fixture's `dom` table exercises exactly that). It
	   scans as the LABEL token for SECURITY LABEL, never as IDENT, so without
	   this alternative `x label` / `x::label` hard-42601. Unlike TRIGGER (kept
	   out below, `x::trigger` must stay rejected), LABEL carries no special
	   cast-position semantics. */
	| LABEL         { $$ = "label" }


/* values_rows — gram.y :13035 values_clause LIST subset: rows are '(' expr_list ')'
   comma-separated; single-row VALUES and multi-type rows inherit the same shape. */
values_rows:
		'(' values_item_list ')'
			{
				$$ = box([][]Expr{$2})
			}
	| values_rows ',' '(' values_item_list ')'
			{
				$$ = box(append(val($1), $4))
			}

/* values_item — a VALUES row may carry the DEFAULT placeholder
   (`INSERT INTO t VALUES (1, DEFAULT)`), which is not an a_expr. */
values_item_list:
		values_item                          { $$ = []Expr{$1} }
	| values_item_list ',' values_item       { $$ = append($1, $3) }

values_item:
		a_expr    { $$ = $1 }
	| DEFAULT     { $$ = NewDefaultMarker($<p>1) }

/* insert_stmt — P3.1 v0 (gram.y :17213 insert_rest subset): [WITH ctes]
   INSERT INTO name [(cols)] source where source is VALUES_LA rows / SelectStmt /
   DEFAULT VALUES. ON CONFLICT + RETURNING arrive with later P3 stages.
   VALUES rides VALUES_LA so the DML site shares the expression-site's
   conflict-free treatment of the col_name keyword. */
insert_stmt:
		insert_core opt_on_conflict opt_returning
			{
				is := $1.(*InsertStmt)
				is.OnConflict = $2
				$$ = setReturning(is, *$3)
			}

/* insert_rest folds the optional column list INTO the source alternative
   instead of an empty opt_ins_cols nonterminal — gram.y :12210 does the same,
   and for the same reason: once the source may be a parenthesised select
   (`INSERT INTO t (SELECT 1)`), an EMPTY column-list reduction on '(' fights
   the shift of '(' for `(a, b)`, and the shift that wins would parse the
   select as a column list. With both spelled out, '(' is shifted either way
   and the SECOND token (ColId vs SELECT) decides. */
insert_core:
		INSERT INTO qualified_name opt_ins_alias insert_rest
			{
				src := $5.(*insRest)
				is := NewInsertStmt($<p>1, rangeVarFromName($3, $4), nil, src.src.rows)
				is.Columns, is.ColumnPos, is.ColumnPaths = splitTargets(src.cols)
				if src.src.sel != nil {
					SetInsertSelect(is, src.src.sel)
				}
				if src.src.def {
					SetInsertDefaultValues(is)
				}
				is.Overriding = src.overriding
				$$ = is
			}
	| with_clause INSERT INTO qualified_name opt_ins_alias insert_rest
			{
				src := $6.(*insRest)
				/* $<p>2 — the INSERT keyword. $<p>1 is with_clause, whose
				   own offset is the WITH at the start of the statement. */
				is := NewInsertStmt($<p>2, rangeVarFromName($4, $5), nil, src.src.rows)
				is.Columns, is.ColumnPos, is.ColumnPaths = splitTargets(src.cols)
				if src.src.sel != nil {
					SetInsertSelect(is, src.src.sel)
				}
				if src.src.def {
					SetInsertDefaultValues(is)
				}
				is.Overriding = src.overriding
				is.With = $1
				$$ = is
			}

/* opt_on_conflict — gram.y :17275 subset: all arbiter spellings + both
   actions; DO UPDATE SET supports single- and table-qualified columns. */
opt_on_conflict:
		/* empty */
			{ $$ = nil }
	| ON CONFLICT opt_arbiter DO NOTHING
			{ $$ = NewOnConflictClauseAt($<p>1, $3, OnConflictNothing, nil, nil) }
	| ON CONFLICT opt_arbiter DO UPDATE SET update_set_list opt_update_where
			{ $$ = NewOnConflictClauseAt($<p>1, $3, OnConflictUpdate, val($7), $8) }

opt_arbiter:
		/* empty */               { $$ = nil }
	| '(' arbiter_elem_list ')'           { $$ = arbiterAt(arbiterFromExprs($2), $<p>1) } /* items may be expressions, not just names */
	| '(' arbiter_elem_list ')' WHERE a_expr
			{
				t := arbiterAt(arbiterFromExprs($2), $<p>1)
				t.Where = $5
				$$ = t
			}
	| ON CONSTRAINT ColId { $$ = arbiterAt(NewOnConflictTarget(nil, $3, nil), $<p>1) }

update_set_list:
		update_assign                   { $$ = box([]UpdateAssign{*$1}) }
	| update_set_list ',' update_assign { $$ = box(append(val($1), *$3)) }

/* set_target — gram.y: a column, or a part of one: a.f, a[1], a[2:3].f. */
set_target:
		ColId opt_indirection    { $$ = box(setTarget{name: $1, pos: $<p>1, path: val($2)}) }

set_target_list:
		set_target                      { $$ = box([]setTarget{*$1}) }
	| set_target_list ',' set_target    { $$ = box(append(val($1), *$3)) }

opt_indirection:
		/* empty */                         { $$ = nil }
	| opt_indirection indirection_el    { $$ = box(append(val($1), val($2)...)) }

indirection_el:
		'.' attr_name                { $$ = box([]Indirection{{Field: $2}}) }
	| '.' '*'                        { $$ = box([]Indirection{{Star: true}}) }
	| '[' a_expr ']'                 { $$ = box(subscriptStep($<p>1, false, $2, nil)) }
	| '[' a_expr ':' a_expr ']'      { $$ = box(subscriptStep($<p>1, true, $2, $4)) }
	| '[' ':' a_expr ']'             { $$ = box(subscriptStep($<p>1, true, nil, $3)) }
	| '[' a_expr ':' ']'             { $$ = box(subscriptStep($<p>1, true, $2, nil)) }
	| '[' ':' ']'                    { $$ = box(subscriptStep($<p>1, true, nil, nil)) }

update_assign:
		set_target '=' a_expr
			{ $$ = box(assignTo(*$1, $3)) }
	/* `SET col = DEFAULT` — the DEFAULT placeholder is not an a_expr. */
	| set_target '=' DEFAULT
			{ $$ = box(assignTo(*$1, NewDefaultMarker($<p>3))) }
	/* Multi-column form `(c1, c2) = (e1, e2)` / `= (subquery)` / `= ROW(...)`
	   — gram.y set_clause's `'(' set_target_list ')' '=' a_expr`. The RHS is
	   whatever the expression grammar makes of it: a RowExpr for `(1, 2)`, a
	   SubqueryExpr for a select, a FuncCall for ROW(...). One legacy detail:
	   a single parenthesised value `(a) = (1)` is a one-element RowExpr there,
	   which the expression grammar cannot tell from `1` — multiSetRHS checks
	   the token stream for the '('. */
	| '(' set_target_list ')' '=' a_expr
			{ $$ = box(assignRow($<p>1, val($2), multiSetRHS(yylex, $5, $<p>5))) }
	| '(' set_target_list ')' '=' '(' default_list ')'
			{ $$ = box(assignRow($<p>1, val($2), NewRowExpr($<p>5, $6))) }

/* A row that has DEFAULT, which only an assignment takes. */
default_list:
		DEFAULT                          { $$ = []Expr{NewDefaultMarker($<p>1)} }
	| expr_list ',' DEFAULT              { $$ = append($1, NewDefaultMarker($<p>3)) }
	| default_list ',' DEFAULT           { $$ = append($1, NewDefaultMarker($<p>3)) }
	| default_list ',' a_expr            { $$ = append($1, $3) }

opt_update_where:
		/* empty */   { $$ = nil }
	| WHERE a_expr    { $$ = $2 }

/* opt_returning — gram.y :17340 returning_clause. */
opt_returning:
		/* empty */               { $$ = box(returningClause{}) }
	/* target_list, NOT opt_target_list: gram.y's returning_clause (:12377)
	   requires at least one item, and so does legacy — sharing the optional
	   form here would make the yacc parser accept a bare RETURNING. */
	| RETURNING returning_with_clause target_list   { $$ = box(returningClause{options: val($2), targets: $3}) }

returning_with_clause:
		/* empty */                  { $$ = nil }
	| WITH '(' returning_options ')' { $$ = $3 }

returning_options:
		returning_option_kind AS ColId
			{ $$ = box([]ReturningOption{{pos: $<p>1, New: $1, Name: $3}}) }
	| returning_options ',' returning_option_kind AS ColId
			{ $$ = box(append(val($1), ReturningOption{pos: $<p>3, New: $3, Name: $5})) }

returning_option_kind:
		OLD   { $$ = false }
	| NEW     { $$ = true }

/* gram.y insert_target: the alias needs AS, so it cannot be mistaken for a
   column list or a parenthesised source. */
opt_ins_alias:
		/* empty */   { $$ = "" }
	| AS ColId        { $$ = $2 }

insert_rest:
		insert_source                       { $$ = &insRest{src: $1} }
	| insert_columns insert_source          { $$ = &insRest{cols: val($1), src: $2} }
	| OVERRIDING override_kind VALUE_P insert_select
			{ $$ = &insRest{overriding: OverridingKind($2), src: $4} }
	| insert_columns OVERRIDING override_kind VALUE_P insert_select
			{ $$ = &insRest{cols: val($1), overriding: OverridingKind($3), src: $5} }

insert_columns:
		'(' set_target_list ')'         { $$ = $2 }

override_kind:
		USER                     { $$ = int(OverridingUserValue) }
	| SYSTEM_P                   { $$ = int(OverridingSystemValue) }

colid_list:
		ColId                    { $$ = []string{$1} }
	| colid_list ',' ColId       { $$ = append($1, $3) }

insert_source:
		insert_select            { $$ = $1 }
	| DEFAULT VALUES
			{ i := &insSrc{def: true}; $$ = i }

insert_select:
		SelectStmt
			{
				// Upstream parses INSERT's source as a full select_stmt; a
				// bare VALUES select converts to Rows here so analyzer/
				// executor see legacy's InsertStmt.Rows shape.
				sel, _ := $1.(*SelectStmt)
				i := &insSrc{}
				if isBareValues(sel) {
					i.rows = sel.ValuesRows
					sel.ValuesRows = nil
				} else if sel != nil {
					i.sel = sel
				}
				$$ = i
			}

/* update_stmt — P3.2 (gram.y :17400 subset): [WITH] UPDATE [ONLY] name
   [alias] SET assignments [FROM tables] WHERE expr|CURRENT OF cursor
   [RETURNING]. SET reuses the ON CONFLICT assign productions; FROM is a
   plain range-var list (joins in UPDATE FROM stay deferred). */
update_stmt:
		update_core opt_returning
			{ $$ = setReturning($1, *$2) }

update_core:
		UPDATE qualified_name opt_upd_alias SET update_set_list opt_upd_from upd_where
			{
				rv := rangeVarFromName($2, $3)
				w := $7.(*updWhere)
				if w.currentOf != "" {
					u := NewUpdateStmt($<p>1, rv, val($5), val($6), nil)
					SetUpdateWhereCurrentOf(u, w.currentOf)
					$$ = u
				} else {
					$$ = NewUpdateStmt($<p>1, rv, val($5), val($6), w.expr)
				}
			}
	/* The leading UPDATE keyword was MISSING from this alternative, so
	   `UPDATE ONLY t SET ...` could never reduce. */
	| UPDATE ONLY qualified_name opt_upd_alias SET update_set_list opt_upd_from upd_where
			{
				rv := rangeVarFromName($3, $4)
				rv.Only = true
				w := $8.(*updWhere)
				if w.currentOf != "" {
					u := NewUpdateStmt($<p>1, rv, val($6), val($7), nil)
					SetUpdateWhereCurrentOf(u, w.currentOf)
					$$ = u
				} else {
					$$ = NewUpdateStmt($<p>1, rv, val($6), val($7), w.expr)
				}
			}
	| with_clause UPDATE qualified_name opt_upd_alias SET update_set_list opt_upd_from upd_where
			{
				rv := rangeVarFromName($3, $4)
				w := $8.(*updWhere)
				var u *UpdateStmt
				if w.currentOf != "" {
					u = NewUpdateStmt($<p>2, rv, val($6), val($7), nil)
					SetUpdateWhereCurrentOf(u, w.currentOf)
				} else {
					u = NewUpdateStmt($<p>2, rv, val($6), val($7), w.expr)
				}
				u.With = $1
				$$ = u
			}

/* opt_upd_alias — bare aliases restricted to plain IDENT so the SET keyword
   cannot be captured as an alias (unreserved-keyword aliases need AS). */
opt_upd_alias:
		/* empty */   { $$ = "" }
	| AS ColId         { $$ = $2 }
	| IDENT            { $$ = $1 }

opt_upd_from:
		/* empty */                       { $$ = nil }
	| FROM upd_from_list               { $$ = $2 }

/* The FROM list of UPDATE and the USING list of DELETE. Their nodes hold
   relations only, so a join is the group that it is in parentheses. */
upd_from_list:
		table_ref                     { $$ = box([]RangeVar{joinOperand(yylex.(*lexerState), *$1)}) }
	| upd_from_list ',' table_ref    { $$ = box(append(val($1), joinOperand(yylex.(*lexerState), *$3))) }

/* upd_where / del_where — the empty alternative was MISSING, so an
   unqualified `UPDATE t SET x = 1` or `DELETE FROM t` was a syntax error on
   the routed path even though both are everyday SQL. */
upd_where:
		/* empty */                 { $$ = &updWhere{} }
	| WHERE a_expr                  { $$ = &updWhere{expr: $2} }
	| WHERE CURRENT_P OF ColId     { $$ = &updWhere{currentOf: $4} }

/* delete_stmt — P3.3 (gram.y :17560 subset): [WITH] DELETE FROM [ONLY] name
   [alias] [USING tables] WHERE expr|CURRENT OF cursor [RETURNING]. Alias
   uses the IDENT-only bare form (USING is unreserved — same dodge as
   UPDATE's SET). */
delete_stmt:
		delete_core opt_returning
			{ $$ = setReturning($1, *$2) }

delete_core:
		DELETE_P FROM qualified_name opt_upd_alias opt_using_list del_where
			{
				rv := rangeVarFromName($3, $4)
				w := $6.(*updWhere)
				if w.currentOf != "" {
					d := NewDeleteStmt($<p>1, rv, val($5), nil)
					SetDeleteWhereCurrentOf(d, w.currentOf)
					$$ = d
				} else {
					$$ = NewDeleteStmt($<p>1, rv, val($5), w.expr)
				}
			}
	| DELETE_P FROM ONLY qualified_name opt_upd_alias opt_using_list del_where
			{
				rv := rangeVarFromName($4, $5)
				rv.Only = true
				w := $7.(*updWhere)
				if w.currentOf != "" {
					d := NewDeleteStmt($<p>1, rv, val($6), nil)
					SetDeleteWhereCurrentOf(d, w.currentOf)
					$$ = d
				} else {
					$$ = NewDeleteStmt($<p>1, rv, val($6), w.expr)
				}
			}
	| with_clause DELETE_P FROM qualified_name opt_upd_alias opt_using_list del_where
			{
				rv := rangeVarFromName($4, $5)
				w := $7.(*updWhere)
				var d *DeleteStmt
				if w.currentOf != "" {
					d = NewDeleteStmt($<p>2, rv, val($6), nil)
					SetDeleteWhereCurrentOf(d, w.currentOf)
				} else {
					d = NewDeleteStmt($<p>2, rv, val($6), w.expr)
				}
				d.With = $1
				$$ = d
			}

opt_using_list:
		/* empty */            { $$ = nil }
	| USING upd_from_list    { $$ = $2 }

del_where:
		/* empty */                 { $$ = &updWhere{} }
	| WHERE a_expr                  { $$ = &updWhere{expr: $2} }
	| WHERE CURRENT_P OF ColId     { $$ = &updWhere{currentOf: $4} }


col_constraints:
		/* empty */                    { $$ = &colConstraints{} }
	| col_constraints col_constraint
			{ cc := $1.(*colConstraints); cc.add(yylex, $2.(*colConstraint), $<p>2); $$ = cc }

col_constraint:
		NOT NULL_P        { $$ = &colConstraint{kind: "nn"} }
	| NOT NULL_P NO INHERIT { $$ = &colConstraint{kind: "nn_noinh"} }
	/* `CONSTRAINT name` prefix — gram.y ColConstraint. */
	| CONSTRAINT ColId col_constraint
			{
				c := $3.(*colConstraint)
				refuseNamed(yylex, c, $<p>3)
				c.name = $2
				$$ = c
			}
	/* COLLATE and COMPRESSION ride the same qualifier loop as the constraints
	   (gram.y puts COLLATE in ColQualList; COMPRESSION sits just before it).
	   ColId, not a_expr, so `DEFAULT x COLLATE "C"` keeps binding the COLLATE
	   into the DEFAULT expression exactly as it did before. */
	| COLLATE collation_name { $$ = &colConstraint{kind: "collate", collation: objectNameFromQn($2), pos: $<p>1} }
	| COMPRESSION ColId   { $$ = &colConstraint{kind: "compression", text: $2} }
	/* gram.y columnDef has create_generic_options between the storage clauses
	   and ColQualList; col_constraints' action keeps that order. */
	| OPTIONS '(' generic_option_list ')'   { $$ = &colConstraint{kind: "fdwoptions", fdwOptions: val($3)} }
	/* PRIMARY KEY / UNIQUE / DEFAULT used to sit at the END of fk_kw below:
	   the FK rules (opt_ref_cols … fk_kw) were inserted between REFERENCES
	   and these three alternatives, so yacc read them as fk_kw alternatives.
	   Effects, all live because CREATE TABLE is routed: `a int primary key`,
	   `a int unique` and `a int default 0` were syntax errors, and
	   `ON DELETE PRIMARY KEY` PANICKED applyFkAction with an interface
	   conversion (*colConstraint is not FKAction). Keep new
	   col_constraint alternatives ABOVE the FK helper rules. */
	/* gram.y ColConstraintElem: PRIMARY KEY / UNIQUE … OptConsTableSpace. */
	| PRIMARY KEY opt_cons_tablespace         { $$ = &colConstraint{kind: "pk", tablespace: $3} }
	| UNIQUE opt_cons_tablespace              { $$ = &colConstraint{kind: "uq", tablespace: $2} }
	| UNIQUE NULLS_P NOT DISTINCT opt_cons_tablespace { $$ = &colConstraint{kind: "uq_nnd", tablespace: $5} }
	| UNIQUE NULLS_P DISTINCT opt_cons_tablespace     { $$ = &colConstraint{kind: "uq", tablespace: $4} }
	/* ConstraintAttr — gram.y ColConstraint's own alternatives, NOT a trailer
	   on each constraint element. Making them siblings in this loop is what
	   keeps `NOT NULL` and `NOT DEFERRABLE` separable with one token of
	   lookahead: after shifting NOT, NULL_P and DEFERRABLE pick the arm. */
	/* Generated columns — gram.y ColConstraintElem's GENERATED arms. The
	   expression is a RAW SOURCE SPAN in legacy (like CHECK), so it uses the
	   same markSpanStart / spanTextCloseParen pair. IDENTITY option lists
	   (START WITH / INCREMENT BY / ...) are not ported yet; see TODO.md. */
	/* The expression text is legacy's TOKEN JOIN (joinGeneratedExprTokens),
	   not a source span, and the storage word is optional — PG 18 defaults a
	   generated column to VIRTUAL, and so does legacy. No mid-rule action any
	   more: the join takes the two paren positions. */
	| GENERATED ALWAYS AS '(' a_expr ')' opt_gen_storage
			{
				k := "gen"
				if $7 {
					k = "gen_virtual"
				}
				$$ = &colConstraint{kind: k, text: joinLegacyTokens(yylex, $<p>4, $<p>6)}
			}
	| GENERATED ALWAYS AS IDENTITY_P opt_identity_seq_opts
			{ $$ = &colConstraint{kind: "identity_always", seq: $5.(*identityOpts)} }
	| GENERATED BY DEFAULT AS '(' a_expr ')' opt_gen_storage
			{
				raiseErr(yylex, &SyntaxError{Pos: $<p>2, Raw: true, Message: "for a generated column, GENERATED ALWAYS must be specified"})
				$$ = &colConstraint{kind: "gen"}
			}
	| GENERATED BY DEFAULT AS IDENTITY_P opt_identity_seq_opts
			{ $$ = &colConstraint{kind: "identity_default", seq: $6.(*identityOpts)} }
	| DEFERRABLE          { $$ = &colConstraint{kind: "attr_deferrable"} }
	| NOT DEFERRABLE      { $$ = &colConstraint{kind: "attr_not_deferrable"} }
	| INITIALLY DEFERRED  { $$ = &colConstraint{kind: "attr_initially_deferred"} }
	| INITIALLY IMMEDIATE { $$ = &colConstraint{kind: "attr_initially_immediate"} }
	/* %prec Op (below COLLATE): `DEFAULT 'x' COLLATE "C"` binds the COLLATE
	   into the default expression, which is legacy's greedy parseExpr
	   behaviour; a column-level COLLATE must precede DEFAULT to be one. */
	| DEFAULT a_expr %prec Op { $$ = &colConstraint{kind: "def", expr: $2} }
	/* ONE check_body for both spellings: two alternatives sharing the prefix
	   and each carrying its own mid-rule markSpanStart() would be two
	   distinct empty nonterminals reducible at the same point — the 420-
	   reduce/reduce trap generated columns hit, and 1329 here. */
	| check_body opt_no_inherit
			{
				k := "check"
				if $2 {
					k = "check_noinh"
				}
				$$ = &colConstraint{kind: k, text: $1}
			}
	/* [NOT] ENFORCED is its OWN list item, as gram.y's ConstraintAttributeSpec
	   is: written as a trailer on the CHECK rule, `CHECK (...) . NOT` cannot
	   tell NOT ENFORCED from a following NOT NULL constraint with one token
	   of lookahead, and the shift that wins breaks `CHECK (x > 0) NOT NULL`. */
	| NOT ENFORCED        { $$ = &colConstraint{kind: "attr_not_enforced"} }
	| ENFORCED            { $$ = &colConstraint{kind: "attr_enforced"} }
	/* NOT VALID is a list item for the same reason, and legacy parses and
	   DROPS it on a column constraint. */
	| NOT VALID           { $$ = &colConstraint{kind: "attr_not_valid"} }
	| NULL_P              { $$ = &colConstraint{kind: "null"} }   /* explicit nullability: a no-op, as legacy */
	| STORAGE ColId       { $$ = &colConstraint{kind: "storage", text: $2} }
	| REFERENCES qualified_name opt_ref_cols opt_fk_match opt_fk_actions
			{
				i := &colConstraint{kind: "fk"}
				acts := $5.(*fkActs)
				i.fk = &fkInfo{refTable: objectNameFromQn($2), refCols: $3, onDel: acts.del, onUp: acts.up, delSetCols: acts.delSetCols, matchFull: $4}
				$$ = i
			}

opt_ref_cols:
		/* empty */       { $$ = nil }
	| '(' colid_list ')'  { $$ = $2 }

opt_fk_actions:
		/* empty */      { $$ = &fkActs{} }
	| fk_actions         { $$ = $1 }

fk_actions:
		fk_action                  { i := &fkActs{}; $$ = applyFkAction(i, $1.(*namedFkAct)) }
	| fk_actions fk_action         { $$ = applyFkAction($1.(*fkActs), $2.(*namedFkAct)) }

fk_action:
		ON DELETE_P fk_kw    { $$ = &namedFkAct{del: true, act: $3.(FKAction)} }
	| ON DELETE_P fk_set_act
			{
				sa := $3.(*namedFkAct)
				sa.del = true
				$$ = sa
			}
	| ON UPDATE SET fk_kw    { $$ = &namedFkAct{up: true, act: $4.(FKAction)} }
	| ON UPDATE fk_kw        { $$ = &namedFkAct{up: true, act: $3.(FKAction)} }
	| ON UPDATE fk_set_act
			{
				sa := $3.(*namedFkAct)
				sa.up = true
				$$ = sa
			}

/* SET NULL / SET DEFAULT live outside fk_kw so their optional column list
   (`ON DELETE SET NULL (cols)`, PG 15) does not shift/reduce against the
   keyword-only reduce. Legacy keeps the list for ON DELETE only. */
fk_set_act:
		SET NULL_P opt_fk_set_cols       { $$ = &namedFkAct{act: FKActionSetNull, setCols: $3} }
	| SET DEFAULT opt_fk_set_cols        { $$ = &namedFkAct{act: FKActionSetDefault, setCols: $3} }

opt_fk_set_cols:
		/* empty */         { $$ = nil }
	| '(' colid_list ')'    { $$ = $2 }

opt_fk_match:
		/* empty */      { $$ = false }
	| MATCH FULL         { $$ = true }
	| MATCH SIMPLE       { $$ = false }
	| MATCH PARTIAL      { $$ = false }

opt_enforced:
		/* empty */      { $$ = false }
	| ENFORCED           { $$ = false }
	| NOT ENFORCED       { $$ = true }

opt_gen_storage:
		/* empty */   { $$ = true }
	| STORED          { $$ = false }
	| VIRTUAL         { $$ = true }

fk_kw:
		CASCADE              { $$ = FKActionCascade }
	| RESTRICT               { $$ = FKActionRestrict }
	| NO ACTION              { $$ = FKActionNoAction }
