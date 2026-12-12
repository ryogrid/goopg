# Working Set — loop end 2026-12-13 (M0150-0002 [x])

- Task: M0150-0002 done. It closes the banner's item-0 privilege list. Nothing
  half-finished.
- Files: executor/has_privilege_objects.go (checkRoutineExecute,
  checkSupportFunctionExecute), plpgsql_runtime.go, operators_call.go,
  operators_user_srf_scan.go, operators_project_set.go, operators_ddl.go.
- Findings: the check belongs at call sites, not in executeStoredRoutine; PG
  fires triggers and index support functions without one.
- Next step: banner item 0, "Data loss / corruption" list, first entry P0-E15.
  Read its entry in fix_plan.md.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, M0150-0009 and
  M0150-0013 (S2: pg_ls_dir, pg_stat_reset open to any role); owner action
  M0146-0162c.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0150-0002.
- In-flight: none.
