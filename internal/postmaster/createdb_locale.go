package postmaster

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/errcodes"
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
// Every goopg database uses libc with no datlocale (pg_database's
// datlocprovider 'c'), so the template's provider is libc and its locale
// absent. provider is createDatabaseLocaleProvider's result; encoding the
// resolved database encoding name. M0095-0004m2.
func checkCreateDatabaseLocale(sql, templateName string, provider byte, encoding string) error {
	const srcProvider = byte('c')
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
	// The template's libc database has no datlocale to inherit.

	if provider != 'b' && haveBuiltin {
		return &databaseDDLError{code: errcodes.InvalidObjectDefinition,
			msg: "BUILTIN_LOCALE cannot be specified unless locale provider is builtin"}
	}
	if provider != 'i' {
		if haveICULocale {
			return &databaseDDLError{code: errcodes.InvalidObjectDefinition,
				msg: "ICU locale cannot be specified unless locale provider is ICU"}
		}
		if haveICURules {
			return &databaseDDLError{code: errcodes.InvalidObjectDefinition,
				msg: "ICU rules cannot be specified unless locale provider is ICU"}
		}
	}
	switch provider {
	case 'b':
		if !haveLocale {
			return &databaseDDLError{code: errcodes.InvalidParameterValue,
				msg: "LOCALE or BUILTIN_LOCALE must be specified"}
		}
		if err := builtinValidateLocale(encoding, dblocale); err != nil {
			return err
		}
	case 'i':
		if icuUnsupportedEncodings[strings.ToUpper(encoding)] {
			return &databaseDDLError{code: errcodes.InvalidParameterValue,
				msg: fmt.Sprintf("encoding %q is not supported with ICU provider", encoding)}
		}
		if !haveLocale {
			return &databaseDDLError{code: errcodes.InvalidParameterValue,
				msg: "LOCALE or ICU_LOCALE must be specified"}
		}
		// icu_language_tag in a build without ICU.
		return &databaseDDLError{code: errcodes.FeatureNotSupported,
			msg: "ICU is not supported in this build"}
	}
	if templateName != "template0" && provider != srcProvider {
		return &databaseDDLError{code: errcodes.InvalidParameterValue,
			msg: fmt.Sprintf("new locale provider (%s) does not match locale provider of the template database (%s)",
				collProviderName(provider), collProviderName(srcProvider)),
			hint: "Use the same locale provider as in the template database, or use template0 as template."}
	}
	return nil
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
