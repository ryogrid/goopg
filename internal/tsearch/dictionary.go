package tsearch

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/tsearch/snowball"
)

// Dictionary makes lexemes of a token. ok is false if it does not know the token; a stop
// word has no lexeme.
type Dictionary interface {
	Lexize(token string) (lexemes []string, ok bool)
}

// Config is a text search configuration: the dictionaries for each type of token.
type Config struct{ Dictionaries map[int][]Dictionary }

// Option is one of the options of CREATE TEXT SEARCH DICTIONARY, with the name in
// lower case.
type Option struct {
	Name, Value string
	Numeric     bool // the value was written as a number
}

//go:embed stopwords
var stopWordFiles embed.FS

type stopList map[string]bool

var stopLists sync.Map // name -> stopList

// readStopList is readstoplist for the files that come with PostgreSQL.
func readStopList(name string) (stopList, error) {
	if name == "" {
		return nil, nil
	}
	if l, ok := stopLists.Load(name); ok {
		return l.(stopList), nil
	}
	if strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return nil, &Error{Code: "22023", Message: fmt.Sprintf("invalid text search configuration file name \"%s\"", name)}
	}
	text, err := fs.ReadFile(stopWordFiles, "stopwords/"+name+".stop")
	if err != nil {
		return nil, &Error{Code: "F0000", Message: fmt.Sprintf("could not open stop-word file \"%s.stop\": No such file or directory", name)}
	}
	list := stopList{}
	for line := range strings.Lines(string(text)) {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(line, f[0]) {
			list[strings.ToLower(f[0])] = true
		}
	}
	stopLists.Store(name, list)
	return list, nil
}

type simpleDictionary struct {
	stop   stopList
	accept bool
}

func (d *simpleDictionary) Lexize(token string) ([]string, bool) {
	word := strings.ToLower(token)
	switch {
	case word == "" || d.stop[word]:
		return nil, true
	case d.accept:
		return []string{word}, true
	}
	return nil, false
}

type snowballDictionary struct {
	stop     stopList
	language string
}

func (d *snowballDictionary) Lexize(token string) ([]string, bool) {
	word := strings.ToLower(token)
	switch {
	case len(token) > 1000: // no word of a language
		return []string{word}, true
	case word == "" || d.stop[word]:
		return nil, true
	}
	return []string{snowball.Stem(d.language, word)}, true
}

// NewDictionary is the init function of a template.
func NewDictionary(template string, options []Option) (Dictionary, error) {
	seen := map[string]bool{}
	once := func(name, text string) error {
		if seen[name] {
			return &Error{Code: "22023", Message: "multiple " + text + " parameters"}
		}
		seen[name] = true
		return nil
	}
	var stop stopList
	readStop := func(o Option) (err error) {
		if err = once("stopwords", "StopWords"); err == nil {
			stop, err = readStopList(o.Value)
		}
		return err
	}
	switch template {
	case "simple":
		accept := true
		for _, o := range options {
			var err error
			switch o.Name {
			case "stopwords":
				err = readStop(o)
			case "accept":
				if err = once("accept", "Accept"); err == nil {
					accept, err = parseBool(o)
				}
			default:
				err = &Error{Code: "22023", Message: fmt.Sprintf("unrecognized simple dictionary parameter: \"%s\"", o.Name)}
			}
			if err != nil {
				return nil, err
			}
		}
		return &simpleDictionary{stop, accept}, nil
	case "snowball":
		language := ""
		for _, o := range options {
			var err error
			switch o.Name {
			case "stopwords":
				err = readStop(o)
			case "language":
				if err = once("language", "Language"); err == nil {
					if language = strings.ToLower(o.Value); !snowball.Has(language) {
						err = &Error{Code: "42704", Message: fmt.Sprintf("no Snowball stemmer available for language \"%s\" and encoding \"UTF8\"", o.Value)}
					}
				}
			default:
				err = &Error{Code: "22023", Message: fmt.Sprintf("unrecognized Snowball parameter: \"%s\"", o.Name)}
			}
			if err != nil {
				return nil, err
			}
		}
		if language == "" {
			return nil, &Error{Code: "22023", Message: "missing Language parameter"}
		}
		return &snowballDictionary{stop, language}, nil
	}
	return nil, &Error{Code: "0A000", Message: fmt.Sprintf("dictionaries of the text search template \"%s\" are not supported", template)}
}

// parseBool is defGetBoolean.
func parseBool(o Option) (bool, error) {
	switch v := strings.ToLower(o.Value); {
	case v == "true" || v == "on" || v == "1" && o.Numeric:
		return true, nil
	case v == "false" || v == "off" || v == "0" && o.Numeric:
		return false, nil
	}
	return false, &Error{Code: "42601", Message: o.Name + " requires a Boolean value"}
}

// word is a lexeme of a text with its position.
type word struct {
	text string
	pos  int
}

// parse is parsetext. No dictionary here wants more than one token, as a thesaurus does.
func (c *Config) parse(text string) (words []word, err error) {
	pos := 0
	for p := NewParser(text); ; {
		kind, token := p.Next()
		if kind == 0 {
			return words, nil
		}
		if len(token) >= maxWordLen {
			return nil, &Error{Code: "54000", Message: "word is too long to be indexed",
				Detail: fmt.Sprintf("Words longer than %d characters are ignored.", maxWordLen)}
		}
		for _, d := range c.Dictionaries[kind] {
			lexemes, ok := d.Lexize(token)
			if !ok {
				continue
			}
			pos++ // a stop word counts too
			for _, l := range lexemes {
				words = append(words, word{l, min(pos, maxPos-1)})
			}
			break
		}
	}
}

// ToVector is to_tsvector.
func (c *Config) ToVector(text string) (Vector, error) {
	words, err := c.parse(text)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(words, func(a, b word) int {
		return compareWords(a.text, b.text, a.pos-b.pos)
	})
	var v Vector
	for _, w := range words {
		if n := len(v); n > 0 && v[n-1].Word == w.text {
			if at := v[n-1].Positions; len(at) < maxPositions-1 && at[len(at)-1].Pos() < min(maxPos-1, w.pos) {
				v[n-1].Positions = append(at, Position(w.pos))
			}
			continue
		}
		v = append(v, Lexeme{w.text, []Position{Position(w.pos)}})
	}
	return v, v.checkSize()
}
