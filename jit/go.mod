module github.com/goopg/goopg/jit

go 1.27

toolchain go1.27.5

// The run-time defaults of the root module (its go line), so that both builds
// are the same server.
godebug default=go1.25

require (
	github.com/goopg/goopg v0.0.0-00010101000000-000000000000
	github.com/kkkunny/go-llvm v0.0.0-20261006060351-b5ef04e1705e
)

require (
	golang.org/x/sys v0.47.0 // indirect
	golang.org/x/text v0.21.0 // indirect
)

replace github.com/goopg/goopg => ../
