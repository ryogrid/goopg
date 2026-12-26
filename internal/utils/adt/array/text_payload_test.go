package array

import "testing"

// Columns of a domain over an array type held the text of the array before.
func TestRenderTextOfTextPayload(t *testing.T) {
	for _, s := range []string{"{1,2}", "{}", "[0:1]={1,2}", "{a,NULL,\"x y\",and more than twenty bytes}"} {
		if got, err := RenderText("int4", []byte(s)); err != nil || got != s {
			t.Errorf("RenderText(%q) = %q, %v", s, got, err)
		}
	}
}
