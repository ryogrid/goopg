package postmaster

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// CREATE DATABASE locale options (gram.y createdb_opt_item, dbcommands.c
// createdb). Each regex follows createDatabaseOptionValue's shape: a quoted
// string, a quoted identifier or a bare word. `locale` must not match the
// tail of builtin_locale / icu_locale (a word character precedes it there)
// nor locale_provider (followed by '_').
var (
	createDatabaseLocaleProviderRe = regexp.MustCompile(`(?i)\blocale_provider\s*=?\s*(?:"([^"]*)"|'((?:[^']|'')*)'|([A-Za-z_][A-Za-z0-9_$]*))`)
	createDatabaseLocaleRe         = regexp.MustCompile(`(?i)\blocale(?:\s*=\s*|\s+)(?:"([^"]*)"|'((?:[^']|'')*)'|([A-Za-z_][A-Za-z0-9_$.]*))`)
	createDatabaseBuiltinLocaleRe  = regexp.MustCompile(`(?i)\bbuiltin_locale\s*=?\s*(?:"([^"]*)"|'((?:[^']|'')*)'|([A-Za-z_][A-Za-z0-9_$.]*))`)
	createDatabaseICULocaleRe      = regexp.MustCompile(`(?i)\bicu_locale\s*=?\s*(?:"([^"]*)"|'((?:[^']|'')*)'|([A-Za-z_][A-Za-z0-9_$.]*))`)
	createDatabaseICURulesRe       = regexp.MustCompile(`(?i)\bicu_rules\s*=?\s*(?:"([^"]*)"|'((?:[^']|'')*)'|([A-Za-z_][A-Za-z0-9_$.]*))`)
	createDatabaseLCCollateRe      = regexp.MustCompile(`(?i)\blc_collate\s*=?\s*(?:"([^"]*)"|'((?:[^']|'')*)'|([A-Za-z_][A-Za-z0-9_$.]*))`)
	createDatabaseLCCtypeRe        = regexp.MustCompile(`(?i)\blc_ctype\s*=?\s*(?:"([^"]*)"|'((?:[^']|'')*)'|([A-Za-z_][A-Za-z0-9_$.]*))`)
)

// createDatabaseOptionRaw is createDatabaseOptionValue without the lower-case
// folding of a bare word: locale names keep their case (builtin_validate_locale
// compares "C.UTF-8" exactly).
func createDatabaseOptionRaw(sql string, re *regexp.Regexp) (string, bool) {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	if !strings.HasPrefix(strings.ToLower(s), "create database ") {
		return "", false
	}
	rest := s[len("create database "):]
	_, end := extractFirstIdentifierSpan(rest)
	m := re.FindStringSubmatch(rest[end:])
	if m == nil {
		return "", false
	}
	if m[2] != "" {
		return strings.ReplaceAll(m[2], "''", "'"), true
	}
	if m[1] != "" {
		return m[1], true
	}
	return m[3], true
}

// createDatabaseLocaleProvider parses LOCALE_PROVIDER as createdb does:
// builtin / icu / libc, case-insensitively; anything else is 42P17
// "unrecognized locale provider". Returns 0 when the option is absent.
// M0095-0004m2.
func createDatabaseLocaleProvider(sql string) (byte, error) {
	v, ok := createDatabaseOptionRaw(sql, createDatabaseLocaleProviderRe)
	if !ok {
		return 0, nil
	}
	switch strings.ToLower(v) {
	case "builtin":
		return 'b', nil
	case "icu":
		return 'i', nil
	case "libc":
		return 'c', nil
	}
	return 0, &databaseDDLError{code: errcodes.InvalidObjectDefinition,
		msg: fmt.Sprintf("unrecognized locale provider: %s", v)}
}

// collProviderName is pg_locale.c collprovider_name.
func collProviderName(p byte) string {
	switch p {
	case 'b':
		return "builtin"
	case 'i':
		return "icu"
	case 'c':
		return "libc"
	}
	return "???"
}

// icuUnsupportedEncodings are the server encodings encnames.c pg_enc2icu_tbl
// maps to NULL (is_encoding_supported_by_icu false).
var icuUnsupportedEncodings = map[string]bool{
	"SQL_ASCII": true, "EUC_JIS_2004": true, "MULE_INTERNAL": true, "LATIN10": true, "WIN874": true,
}

// checkCreateDatabaseLocale is the provider half of dbcommands.c createdb's
// locale validation, run after the template is resolved:
//
//   - defaults: the provider is the template's; the locale is LOCALE, then
//     BUILTIN_LOCALE, then ICU_LOCALE, else the template's when the provider
//     is the template's;
//   - BUILTIN_LOCALE needs the builtin provider, ICU_LOCALE and ICU_RULES the
//     icu provider (42P17);
//   - builtin needs a locale (22023) that builtin_validate_locale accepts for
//     the encoding (42809);
//   - icu needs an ICU encoding and a locale, and then fails as a --without-icu
//     PostgreSQL does (0A000 "ICU is not supported in this build");
//   - from a template other than template0 the provider must match the
//     template's (22023, with createdb's hint).
//
// It returns the locale of the new database. provider is createDatabaseLocaleProvider's
// result; encoding the resolved database encoding name. M0095-0004m2.
func checkCreateDatabaseLocale(sql, templateName string, template catalog.DatabaseLocale, provider byte, encoding string) (l catalog.DatabaseLocale, err error) {
	srcProvider, srcCollate, srcCtype := template.Provider, template.Collate, template.Ctype
	dblocale, haveLocale := createDatabaseOptionRaw(sql, createDatabaseLocaleRe)
	_, haveBuiltin := createDatabaseOptionRaw(sql, createDatabaseBuiltinLocaleRe)
	if v, ok := createDatabaseOptionRaw(sql, createDatabaseBuiltinLocaleRe); ok {
		dblocale, haveLocale = v, true
	}
	_, haveICULocale := createDatabaseOptionRaw(sql, createDatabaseICULocaleRe)
	if v, ok := createDatabaseOptionRaw(sql, createDatabaseICULocaleRe); ok {
		dblocale, haveLocale = v, true
	}
	_, haveICURules := createDatabaseOptionRaw(sql, createDatabaseICURulesRe)
	if provider == 0 {
		provider = srcProvider
	}
	if !haveLocale && provider == srcProvider && template.Locale != "" {
		dblocale, haveLocale = template.Locale, true
	}

	// LC_COLLATE / LC_CTYPE: LOCALE sets both, the explicit options override
	// it, and an unset one is the template's. M0095-0004m4.
	dbcollate, dbctype := srcCollate, srcCtype
	if v, ok := createDatabaseOptionRaw(sql, createDatabaseLocaleRe); ok {
		dbcollate, dbctype = v, v
	}
	if v, ok := createDatabaseOptionRaw(sql, createDatabaseLCCollateRe); ok {
		dbcollate = v
	}
	if v, ok := createDatabaseOptionRaw(sql, createDatabaseLCCtypeRe); ok {
		dbctype = v
	}
	if dbcollate, err = checkCreateDatabaseLCName("LC_COLLATE", dbcollate, provider); err != nil {
		return l, err
	}
	if dbctype, err = checkCreateDatabaseLCName("LC_CTYPE", dbctype, provider); err != nil {
		return l, err
	}
	if err := checkEncodingLocaleMatches(encoding, dbcollate, dbctype); err != nil {
		return l, err
	}

	if provider != 'b' && haveBuiltin {
		return l, &databaseDDLError{code: errcodes.InvalidObjectDefinition,
			msg: "BUILTIN_LOCALE cannot be specified unless locale provider is builtin"}
	}
	if provider != 'i' {
		if haveICULocale {
			return l, &databaseDDLError{code: errcodes.InvalidObjectDefinition,
				msg: "ICU locale cannot be specified unless locale provider is ICU"}
		}
		if haveICURules {
			return l, &databaseDDLError{code: errcodes.InvalidObjectDefinition,
				msg: "ICU rules cannot be specified unless locale provider is ICU"}
		}
	}
	switch provider {
	case 'b':
		if !haveLocale {
			return l, &databaseDDLError{code: errcodes.InvalidParameterValue,
				msg: "LOCALE or BUILTIN_LOCALE must be specified"}
		}
		if err := builtinValidateLocale(encoding, dblocale); err != nil {
			return l, err
		}
	case 'i':
		if icuUnsupportedEncodings[strings.ToUpper(encoding)] {
			return l, &databaseDDLError{code: errcodes.InvalidParameterValue,
				msg: fmt.Sprintf("encoding %q is not supported with ICU provider", encoding)}
		}
		if !haveLocale {
			return l, &databaseDDLError{code: errcodes.InvalidParameterValue,
				msg: "LOCALE or ICU_LOCALE must be specified"}
		}
		// icu_language_tag in a build without ICU.
		return l, &databaseDDLError{code: errcodes.FeatureNotSupported,
			msg: "ICU is not supported in this build"}
	}
	if templateName != "template0" && dbcollate != srcCollate {
		return l, &databaseDDLError{code: errcodes.InvalidParameterValue,
			msg: fmt.Sprintf("new collation (%s) is incompatible with the collation of the template database (%s)",
				dbcollate, srcCollate),
			hint: "Use the same collation as in the template database, or use template0 as template."}
	}
	if templateName != "template0" && dbctype != srcCtype {
		return l, &databaseDDLError{code: errcodes.InvalidParameterValue,
			msg: fmt.Sprintf("new LC_CTYPE (%s) is incompatible with the LC_CTYPE of the template database (%s)",
				dbctype, srcCtype),
			hint: "Use the same LC_CTYPE as in the template database, or use template0 as template."}
	}
	if templateName != "template0" && provider != srcProvider {
		return l, &databaseDDLError{code: errcodes.InvalidParameterValue,
			msg: fmt.Sprintf("new locale provider (%s) does not match locale provider of the template database (%s)",
				collProviderName(provider), collProviderName(srcProvider)),
			hint: "Use the same locale provider as in the template database, or use template0 as template."}
	}
	l = catalog.DatabaseLocale{Provider: provider, Collate: dbcollate, Ctype: dbctype}
	if provider != 'c' {
		l.Locale = strings.Replace(dblocale, "C.UTF8", "C.UTF-8", 1)
	}
	return l, nil
}

// builtinValidateLocale is pg_locale.c builtin_validate_locale: the builtin
// provider knows C, C.UTF-8 (also spelled C.UTF8) and PG_UNICODE_FAST, and the
// latter two need UTF8.
func builtinValidateLocale(encoding, locale string) error {
	var canonical string
	switch locale {
	case "C":
		canonical = "C"
	case "C.UTF-8", "C.UTF8":
		canonical = "C.UTF-8"
	case "PG_UNICODE_FAST":
		canonical = "PG_UNICODE_FAST"
	default:
		return &databaseDDLError{code: errcodes.WrongObjectType,
			msg: fmt.Sprintf("invalid locale name %q for builtin provider", locale)}
	}
	if canonical != "C" && !strings.EqualFold(encoding, "UTF8") {
		return &databaseDDLError{code: errcodes.WrongObjectType,
			msg: fmt.Sprintf("encoding %q does not match locale %q", encoding, locale)}
	}
	return nil
}

// databaseEncodingName returns the name of the encoding the new database gets:
// the ENCODING option's (encID >= 0) or the template's.
func databaseEncodingName(cat any, templateName string, encID int32) string {
	if encID >= 0 {
		return catalog.EncodingIDToName(encID)
	}
	if im, ok := cat.(*catalog.InMemory); ok {
		if e := im.DatabaseEncoding(templateName); e >= 0 {
			return catalog.EncodingIDToName(e)
		}
	}
	return "UTF8"
}

// checkCreateDatabaseLCName is createdb's check_locale(LC_COLLATE|LC_CTYPE)
// step: the name must be one setlocale accepts (misc.LocaleAvailable), else
// 42809 "invalid <category> locale name", hinting at BUILTIN_LOCALE /
// ICU_LOCALE for those providers. It returns setlocale's canonical spelling:
// glibc reports "POSIX" as "C". M0095-0004m4.
func checkCreateDatabaseLCName(category, name string, provider byte) (string, error) {
	if !misc.LocaleAvailable(name) {
		e := &databaseDDLError{code: errcodes.WrongObjectType,
			msg: fmt.Sprintf("invalid %s locale name: %q", category, name)}
		switch provider {
		case 'b':
			e.hint = "If the locale name is specific to the builtin provider, use BUILTIN_LOCALE."
		case 'i':
			e.hint = "If the locale name is specific to the ICU provider, use ICU_LOCALE."
		}
		return "", e
	}
	if name == "POSIX" {
		return "C", nil
	}
	return name, nil
}

// localeEncoding is pg_get_encoding_from_locale for the codesets goopg can
// name from a locale string: "" for C / POSIX (SQL_ASCII, always compatible)
// and for a codeset it does not map; UTF8 for a utf8 codeset.
func localeEncoding(locale string) string {
	i := strings.IndexByte(locale, '.')
	if i < 0 {
		return ""
	}
	cs := locale[i+1:]
	if j := strings.IndexByte(cs, '@'); j >= 0 {
		cs = cs[:j]
	}
	cs = strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(cs))
	if cs == "utf8" {
		return "UTF8"
	}
	return ""
}

// checkEncodingLocaleMatches is dbcommands.c check_encoding_locale_matches:
// a locale whose codeset implies an encoding must match the database's,
// unless the database is SQL_ASCII (createdb runs as a superuser here).
// LC_CTYPE is checked first, as PG does. M0095-0004m4.
func checkEncodingLocaleMatches(encoding, collate, ctype string) error {
	for _, c := range []struct{ setting, locale string }{{"LC_CTYPE", ctype}, {"LC_COLLATE", collate}} {
		le := localeEncoding(c.locale)
		if le == "" || strings.EqualFold(le, encoding) || strings.EqualFold(encoding, "SQL_ASCII") {
			continue
		}
		return &databaseDDLError{code: errcodes.InvalidParameterValue,
			msg:    fmt.Sprintf("encoding %q does not match locale %q", encoding, c.locale),
			detail: fmt.Sprintf("The chosen %s setting requires encoding %q.", c.setting, le)}
	}
	return nil
}
