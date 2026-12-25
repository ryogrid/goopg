package tsearch

import "slices"

// The rows of pg_ts_* that initdb of PostgreSQL makes. The generated files have them in two
// parts: those of postgres.bki and those of snowball_create.sql.

type ParserRow struct {
	OID                                       uint32
	Name                                      string
	Nsp, Start, Token, End, Headline, LexType uint32
}

type TemplateRow struct {
	OID               uint32
	Name              string
	Nsp, Init, Lexize uint32
}

type DictionaryRow struct {
	OID                  uint32
	Name                 string
	Nsp, Owner, Template uint32
	InitOption           string // dictinitoption; "" = NULL
}

type ConfigRow struct {
	OID                uint32
	Name               string
	Nsp, Owner, Parser uint32
}

type ConfigMapRow struct {
	Cfg            uint32
	TokenType, Seq int32
	Dict           uint32
}

func Parsers() []ParserRow     { return bootstrapParsers }
func Templates() []TemplateRow { return slices.Concat(bootstrapTemplates, initdbTemplates) }
func Dictionaries() []DictionaryRow {
	return slices.Concat(bootstrapDictionaries, initdbDictionaries)
}
func Configs() []ConfigRow       { return slices.Concat(bootstrapConfigs, initdbConfigs) }
func ConfigMaps() []ConfigMapRow { return slices.Concat(bootstrapConfigMaps, initdbConfigMaps) }
