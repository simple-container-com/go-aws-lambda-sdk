package service

import (
	"context"
	"net/http"
	"testing"
)

func TestListenAddrDefaults(t *testing.T) {
	s := &service{}
	if got := s.listenAddr(); got != "0.0.0.0:8080" {
		t.Fatalf("listenAddr() = %q, want 0.0.0.0:8080", got)
	}
}

func TestListenAddrHostAndPort(t *testing.T) {
	cases := map[string]struct{ host, port, want string }{
		"loopback v4": {"127.0.0.1", "9090", "127.0.0.1:9090"},
		"loopback v6": {"::1", "9090", "[::1]:9090"},
		"trimmed":     {" 127.0.0.1 ", "", "127.0.0.1:8080"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := &service{port: tc.port}
			WithBindHost(tc.host)(s)
			if got := s.listenAddr(); got != tc.want {
				t.Fatalf("listenAddr() = %q, want %q", got, tc.want)
			}
		})
	}
}

// BIND_HOST reaches the server New builds, and an explicit option wins.
func TestNewHonoursBindHost(t *testing.T) {
	t.Setenv("BIND_HOST", "127.0.0.1")
	t.Setenv("PORT", "18080")
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

	svc, err := New(context.Background(), WithVanillaHandler(h))
	if err != nil {
		t.Fatal(err)
	}
	if got := svc.(*service).server.Addr; got != "127.0.0.1:18080" {
		t.Fatalf("server.Addr = %q, want 127.0.0.1:18080", got)
	}

	svc, err = New(context.Background(), WithVanillaHandler(h), WithBindHost("::1"))
	if err != nil {
		t.Fatal(err)
	}
	if got := svc.(*service).server.Addr; got != "[::1]:18080" {
		t.Fatalf("server.Addr = %q, want [::1]:18080", got)
	}
}
