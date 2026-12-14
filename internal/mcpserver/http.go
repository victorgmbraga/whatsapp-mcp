package mcpserver

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// NewToken makes a bearer token for the HTTP transport.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "wamcp_" + hex.EncodeToString(b), nil
}

// NewHTTP wires the same chat permissions and bearer token into both routes.
func NewHTTP(d Deps, addr, token string) (*http.Server, error) {
	d.links = newMediaLinks(d.Store, addr)
	return httpServer(New(d), addr, token, d.links)
}

// HTTPServer serves MCP over streamable HTTP to an agent on the same machine.
//
// Two things are mandatory and there is no way around either.
//
// A token. Loopback is not private: every user on the machine can connect to
// 127.0.0.1, and an open endpoint here is an unauthenticated door into
// someone's entire WhatsApp history.
//
// A loopback address. The only client is a local agent, so nothing needs to
// reach this from the network, and the SDK's DNS rebinding protection, which
// only accepts loopback Host headers, stays on.
func HTTPServer(srv *mcp.Server, addr, token string) (*http.Server, error) {
	return httpServer(srv, addr, token, nil)
}

func httpServer(srv *mcp.Server, addr, token string, links *mediaLinks) (*http.Server, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("refusing to serve HTTP without a token")
	}
	if err := RequireLoopback(addr); err != nil {
		return nil, err
	}

	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{
			MaxRequestBodyBytes:          4 << 20,
			SessionTimeout:               time.Hour,
			PropagateRequestCancellation: true,
		},
	)

	mux := http.NewServeMux()

	// A health check that needs no token, so systemd or a monitor can probe
	// the service without holding the token. It reveals nothing.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok"))
	})

	if links != nil {
		mux.Handle("GET /media/{ticket}", requireToken(token, links))
	}
	mux.Handle("/", requireToken(token, handler))

	return &http.Server{
		Addr:              addr,
		Handler:           requireLoopbackHost(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}, nil
}

// requireLoopbackHost extends the MCP SDK's DNS rebinding protection to every
// HTTP route (including /healthz and /media/{ticket}) whenever the connection
// arrived over a loopback listener.
func requireLoopbackHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && localAddr != nil {
			if isLoopbackHost(localAddr.String()) && !isLoopbackHost(r.Host) {
				http.Error(w, fmt.Sprintf("Forbidden: invalid Host header %q", r.Host), http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// RequireLoopback refuses any listen address that is not a loopback IP or
// localhost. An empty host, as in ":8787", means every interface, so it is
// refused too.
func RequireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("refusing to listen on %q: only a loopback address such as 127.0.0.1:8787 is allowed, because the only client is an agent on this machine", addr)
}

// requireToken checks the bearer token in constant time, so a wrong guess
// cannot be narrowed down by timing the reply.
func requireToken(token string, next http.Handler) http.Handler {
	want := []byte(token)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The scheme is required. TrimPrefix does nothing when the prefix is
		// absent, so trimming alone would accept a bare token with no scheme
		// at all. Cut reports whether it was actually there.
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := strings.TrimSpace(raw)

		if !ok || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="whatsapp-mcp"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"jsonrpc":"2.0","error":{"code":-32001,"message":"Missing or invalid bearer token"}}`)
			return
		}
		next.ServeHTTP(w, r)
	})
}
