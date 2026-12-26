package executor

import "testing"

func TestXSDDatetime(t *testing.T) {
	for in, want := range map[string]string{
		"2020-01-02":                      "2020-01-02",
		"0044-03-15 BC":                   "0044-03-15 BC",
		"2020-01-02 03:04:05.5":           "2020-01-02T03:04:05.5",
		"2020-01-02 03:04:05+09":          "2020-01-02T03:04:05+09:00",
		"2020-01-02 03:04:05-03:30":       "2020-01-02T03:04:05-03:30",
		"0044-03-15 03:04:05+09:18:59 BC": "0044-03-15T03:04:05+09:18:59 BC",
		"infinity":                        "infinity",
	} {
		if got := xsdDatetime(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}
