package postmaster

import "testing"

// TestFlattenConfigValueList pins what ALTER DATABASE / ROLE ... SET stores
// in pg_db_role_setting: AlterSetting runs ExtractSetVariableArgs, so the
// value is flattened exactly as SET flattens it. Expected strings are PG
// 18.3's setconfig for the same statements.
func TestFlattenConfigValueList(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"search_path", `'Q', public`, `"Q", public`},
		{"search_path", `"$user", public`, `"$user", public`},
		{"search_path", `Foo`, `foo`},
		{"work_mem", `'64MB'`, `64MB`},
		{"DateStyle", `'ISO', 'MDY'`, `ISO, MDY`},
		// not a var_list: the text-level fallback keeps it verbatim
		{"work_mem", `64MB`, `64MB`},
	}
	for _, c := range cases {
		got, ok, err := flattenConfigValueList(c.name, c.in)
		if !ok || err != nil || got != c.want {
			t.Errorf("flattenConfigValueList(%q, %q) = %q, %v, %v; want %q", c.name, c.in, got, ok, err, c.want)
		}
	}
	if _, ok, err := flattenConfigValueList("work_mem", `'1MB', '2MB'`); !ok || err == nil ||
		err.Error() != "SET work_mem takes only one argument" {
		t.Errorf("two values for work_mem: ok=%v err=%v", ok, err)
	}
}

// TestSplitSetRawValue pins the value text the simple-query SET fast path
// hands to the var_list parser: everything after the name and its '=' / TO,
// quotes intact.
func TestSplitSetRawValue(t *testing.T) {
	for body, want := range map[string]string{
		`search_path = 'a b', public`: `'a b', public`,
		`search_path TO "x", y`:       `"x", y`,
		`search_path='a'`:             `'a'`,
		`timezone 'UTC'`:              `'UTC'`,
	} {
		if got := splitSetRawValue(body); got != want {
			t.Errorf("splitSetRawValue(%q) = %q, want %q", body, got, want)
		}
	}
}

// TestAlterRoleConfigCanonicalName pins the ALTER ROLE / DATABASE ... SET
// text path's config name: downcased unless double-quoted (var_name is a
// ColId), then normalised by AlterSetting's GUCArrayAdd (configArrayItem),
// which also rejects what validate_option_array_item rejects.
func TestAlterRoleConfigCanonicalName(t *testing.T) {
	for in, want := range map[string]string{
		`WORK_MEM = '2MB'`:   "work_mem",
		`"my.X" = 'y'`:       "my.X",
		`My.Y TO 'z'`:        "my.y",
		`datestyle TO 'iso'`: "datestyle",
	} {
		got, _, ok := splitLeadingConfigName(in)
		if !ok || got != want {
			t.Errorf("splitLeadingConfigName(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	iso := "iso"
	if name, err := (settingChecks{}).check("datestyle", &iso); err != nil || name != "DateStyle" {
		t.Errorf("SET datestyle: %q, %v", name, err)
	}
	if name, err := (settingChecks{}).check("timezone", nil); err != nil || name != "TimeZone" {
		t.Errorf("RESET timezone: %q, %v", name, err)
	}
	for _, c := range []struct{ name, value, code string }{
		{"no_such_guc", "1", "42704"},
		{"shared_buffers", "1GB", "55P02"},
		{"work_mem", "bogus", "22023"},
		{"random_page_cost", "1x", "22023"},
	} {
		if _, err := (settingChecks{}).check(c.name, &c.value); err == nil || string(storedSettingError(err).Code) != c.code {
			t.Errorf("SET %s = %q: %v; want %s", c.name, c.value, err, c.code)
		}
	}
}

// TestSetRestTimeZoneFlattened: ALTER DATABASE / ROLE ... SET TIME ZONE
// reaches set_rest's zone_value as text; it is flattened through the grammar
// exactly as SET TIME ZONE is, so pg_db_role_setting stores what PG 18.3's
// ExtractSetVariableArgs stores (TimeZone=INTERVAL '02:00:00'), LOCAL is a
// reset, and check_timezone's DETAIL reaches the client.
func TestSetRestTimeZoneFlattened(t *testing.T) {
	for _, c := range []struct {
		rest, value string
		reset       bool
	}{
		{"time zone INTERVAL '+02:00' HOUR TO MINUTE", "INTERVAL '02:00:00'", false},
		{"time zone INTERVAL(2) '1:00:30.555'", "INTERVAL '01:00:30.56'", false},
		{"time zone -7", "-7", false},
		{"time zone 'America/New_York'", "America/New_York", false},
		{"time zone LOCAL", "", true},
		{"time zone default", "", true},
	} {
		name, value, reset, matched := parseSetRestSpecialForm(c.rest)
		if !matched || name != "timezone" || value != c.value || reset != c.reset {
			t.Errorf("parseSetRestSpecialForm(%q) = %q %q reset=%v matched=%v; want timezone %q reset=%v",
				c.rest, name, value, reset, matched, c.value, c.reset)
		}
	}
	day := "INTERVAL '1 day'"
	_, err := (settingChecks{}).check("timezone", &day)
	if e := storedSettingError(err); e.Code != "22023" || e.Detail != "Cannot specify days in time zone interval." {
		t.Errorf("SET timezone = 1 day: %s %q / %q", e.Code, e.Message, e.Detail)
	}
}
