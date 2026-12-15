package startup

import (
	"testing"
)

func TestListenAddr(t *testing.T) {
	tests := []struct {
		name   string
		listen string
		port   int
		want   string
	}{
		// Empty is the default, and the default is loopback — never all interfaces.
		{name: "empty falls back to loopback", listen: "", port: 3000, want: "127.0.0.1:3000"},
		// Explicit any-address stays the all-interfaces escape hatch.
		{name: "explicit IPv4 any", listen: "0.0.0.0", port: 3000, want: ":3000"},
		{name: "explicit IPv6 any", listen: "::", port: 3000, want: ":3000"},
		{name: "localhost IPv4", listen: "127.0.0.1", port: 8080, want: "127.0.0.1:8080"},
		{name: "localhost IPv6 brackets", listen: "::1", port: 3000, want: "[::1]:3000"},
		{name: "hostname", listen: "localhost", port: 9090, want: "localhost:9090"},
		{name: "LAN IP", listen: "192.168.1.50", port: 3000, want: "192.168.1.50:3000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := listenAddr(tt.listen, tt.port); got != tt.want {
				t.Errorf("listenAddr(%q, %d) = %q, want %q", tt.listen, tt.port, got, tt.want)
			}
		})
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	tests := []struct {
		listen string
		want   bool
	}{
		{listen: "", want: true},              // default = loopback
		{listen: "127.0.0.1", want: true},     //
		{listen: "127.0.0.53", want: true},    // whole 127/8 is loopback
		{listen: "::1", want: true},           //
		{listen: "[::1]", want: true},         // bracketed form
		{listen: "localhost", want: true},     //
		{listen: "0.0.0.0", want: false},      // explicit all interfaces
		{listen: "::", want: false},           //
		{listen: "192.168.1.50", want: false}, // LAN
		{listen: "10.0.0.5", want: false},     //
		{listen: "0.1.2.3", want: false},      // routable → treated as exposed
		{listen: "example.com", want: false},  //
	}
	for _, tt := range tests {
		if got := IsLoopbackAddr(tt.listen); got != tt.want {
			t.Errorf("IsLoopbackAddr(%q) = %v, want %v", tt.listen, got, tt.want)
		}
	}
}
