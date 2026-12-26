package testport

import "testing"

func TestHidePorts(t *testing.T) {
	hide := hidePorts([]string{"22143", "PORT1", "40000", "SHARDS"})
	got := hide(`22143 | connection to server at "127.0.0.1", port 22143 failed; (port '40000'), port=221439, port 22143`)
	want := `22143 | connection to server at "127.0.0.1", port PORT1 failed; (port 'SHARDS'), port=221439, port PORT1`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
