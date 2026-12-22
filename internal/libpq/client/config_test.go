package client

import "testing"

func TestOptionValidation(t *testing.T) {
	for in, want := range map[string]string{
		"channel_binding=x":              `invalid channel_binding value: "x"`,
		"sslmode=x":                      `invalid sslmode value: "x"`,
		"sslnegotiation=direct":          `weak sslmode "prefer" may not be used with sslnegotiation=direct (use "require", "verify-ca", or "verify-full")`,
		"ssl_min_protocol_version=foo":   `invalid "ssl_min_protocol_version" value: "foo"`,
		"ssl_max_protocol_version=TLSv1": `invalid SSL protocol version range`,
		"gssencmode=require":             `gssencmode value "require" invalid when GSSAPI support is not compiled in`,
		"target_session_attrs=x":         `invalid target_session_attrs value: "x"`,
		"load_balance_hosts=x":           `invalid load_balance_hosts value: "x"`,
		"min_protocol_version=3.1":       `invalid min_protocol_version value: "3.1"`,
		"scram_client_key=Zm9v":          `invalid SCRAM client key length: 3`,
		"scram_server_key=!":             `invalid SCRAM server key`,
		"port=1,2":                       `could not match 2 port numbers to 1 hosts`,
		"hostaddr=1.1.1.1,1.1.1.2":       `could not match 1 host names to 2 hostaddr values`,
		"require_auth=foo":               `invalid require_auth value: "foo"`,
		"require_auth=md5,!gss":          `negative require_auth method "!gss" cannot be mixed with non-negative methods`,
		"require_auth=!md5,gss":          `require_auth method "gss" cannot be mixed with negative methods`,
		"require_auth=!none,!none":       `require_auth method "!none" is specified more than once`,
	} {
		wantError(t, func() error { _, err := Connect(testContext(t), kvs("host=127.0.0.1", in)); return err }(), want)
	}
}
