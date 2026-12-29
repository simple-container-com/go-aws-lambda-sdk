package service

import (
	"net"
	"strings"
)

// bindHostEnv names the interface the HTTP server listens on when it serves
// HTTP itself (local debug, a Yandex Serverless Container, any run outside
// Lambda). Unset keeps the historical 0.0.0.0, which a container runtime
// needs to reach the process. A desktop host that runs services on the
// operator's own machine sets it to 127.0.0.1, so the services are not
// reachable from the local network.
const bindHostEnv = "BIND_HOST"

const defaultBindHost = "0.0.0.0"

// WithBindHost sets the interface the HTTP server listens on. An explicit
// option wins over BIND_HOST, because New prepends the env-derived options.
func WithBindHost(host string) Option {
	return func(s *service) {
		s.bindHost = strings.TrimSpace(host)
	}
}

// listenAddr is the http.Server address: bind host and port, with the
// defaults 0.0.0.0 and 8080. JoinHostPort brackets an IPv6 host.
func (s *service) listenAddr() string {
	host := s.bindHost
	if host == "" {
		host = defaultBindHost
	}
	port := s.port
	if port == "" {
		port = "8080"
	}
	return net.JoinHostPort(host, port)
}
