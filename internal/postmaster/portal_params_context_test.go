package postmaster

import "testing"

// TestPortalParamsContext checks ParamsErrorCallback's text: NULL unquoted,
// quotes doubled, values clipped to log_parameter_max_length_on_error bytes
// with "...", nothing at 0, named portals spelled out. M0095-0004i4a.
func TestPortalParamsContext(t *testing.T) {
	long := "'Valame Dios!' dijo Sancho; 'no le dije yo a vuestra merced que mirase bien lo que hacia?'"
	params := []boundParam{{Text: "{ invalid "}, {Text: long}}
	if got := portalParamsContext("", params, 0); got != "" {
		t.Errorf("maxLen 0: %q", got)
	}
	want := `unnamed portal with parameters: $1 = '{ invalid ', $2 = '''Valame Dios!'' dijo Sancho; ''no le dije yo a vuestra merced que ...'`
	if got := portalParamsContext("", params, 64); got != want {
		t.Errorf("maxLen 64:\n got %s\nwant %s", got, want)
	}
	if got := portalParamsContext("p1", []boundParam{{Text: "1"}, {IsNull: true}}, -1); got != `portal "p1" with parameters: $1 = '1', $2 = NULL` {
		t.Errorf("named: %q", got)
	}
	if got := quotedParamValue("{ invalid ", 7); got != "'{ inval...'" {
		t.Errorf("clip 7: %q", got)
	}
	if got := quotedParamValue("日本語", 4); got != "'日...'" {
		t.Errorf("clip at a character boundary: %q", got)
	}
}
