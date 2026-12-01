package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sower-proxy/sower/config"
	transportSower "github.com/sower-proxy/sower/transport/sower"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

func TestSanitizeConfig(t *testing.T) {
	t.Parallel()

	cfg := config.SowerdConfig{
		LogLevel: slog.LevelDebug,
		ServeIP:  "0.0.0.0",
		Password: "secret",
		FakeSite: "127.0.0.1:8080",
	}
	cfg.Cert.Email = "ops@example.com"
	cfg.Cert.Cert = "/tmp/cert.pem"
	cfg.Cert.Key = "/tmp/key.pem"

	got := sanitizeConfig(cfg)
	if got["fake_site"] != cfg.FakeSite {
		t.Fatalf("unexpected fake_site: %#v", got["fake_site"])
	}
	if _, ok := got["password"]; ok {
		t.Fatal("password must not be logged")
	}
}

func TestIsLocalRemoteAddr(t *testing.T) {
	t.Parallel()

	// localAddrIsLocal reports whether an address is loopback; it can only
	// test the loopback half of isLocalRemoteAddr without knowing the test
	// host's interface addresses.
	tests := []struct {
		addr string
		want bool
	}{
		{addr: "127.0.0.1:1234", want: true},
		{addr: "[::1]:443", want: true},
		{addr: "10.0.0.1:1234", want: false},
		{addr: "not-an-addr", want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.addr, func(t *testing.T) {
			t.Parallel()
			if got := isLocalRemoteAddr(tt.addr); got != tt.want {
				t.Fatalf("isLocalRemoteAddr(%q) = %v, want %v", tt.addr, got, tt.want)
			}
		})
	}
}

func TestHasInstallFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "short flag", args: []string{"-i"}, want: true},
		{name: "long flag", args: []string{"--install"}, want: true},
		{name: "missing flag", args: []string{"-c", "/etc/sower/sowerd.toml"}, want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hasInstallFlag(tt.args); got != tt.want {
				t.Fatalf("hasInstallFlag(%q) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestResolveCacheDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		userCache   func() (string, error)
		fallbackDir string
		wantDir     string
		wantErr     bool
	}{
		{
			name: "user cache dir available",
			userCache: func() (string, error) {
				return "/tmp/cache", nil
			},
			fallbackDir: "/var/cache/sower",
			wantDir:     filepath.Join("/tmp/cache", "sower"),
		},
		{
			name: "fallback to system cache dir",
			userCache: func() (string, error) {
				return "", errors.New("missing home")
			},
			fallbackDir: "/var/cache/sower",
			wantDir:     "/var/cache/sower",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotDir, err := resolveCacheDir(tt.userCache, tt.fallbackDir)
			if tt.wantErr && err == nil {
				t.Fatal("expected error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotDir != tt.wantDir {
				t.Fatalf("resolveCacheDir() = %q, want %q", gotDir, tt.wantDir)
			}
		})
	}
}

func TestSiteRouterLookup(t *testing.T) {
	t.Parallel()

	router := newSiteRouter([]config.SiteRoute{
		{Domains: []string{"a.example.com", "B.Example.COM"}, Upstream: "http://127.0.0.1:9000"},
		{Domains: []string{"c.example.com"}, Upstream: "https://backend.example.com"},
	})

	tests := []struct {
		sni  string
		want string
	}{
		{sni: "a.example.com", want: "127.0.0.1:9000"},
		{sni: "b.example.com", want: "127.0.0.1:9000"},
		{sni: "B.EXAMPLE.COM", want: "127.0.0.1:9000"},
		{sni: "c.example.com", want: "backend.example.com"},
		{sni: "unknown.example.com", want: ""},
		{sni: "", want: ""},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.sni, func(t *testing.T) {
			t.Parallel()
			u := router.lookup(tt.sni)
			if tt.want == "" {
				if u != nil {
					t.Fatalf("lookup(%q) = %v, want nil", tt.sni, u)
				}
				return
			}
			if u == nil {
				t.Fatalf("lookup(%q) = nil, want host %q", tt.sni, tt.want)
			}
			if u.upstream.Host != tt.want {
				t.Fatalf("lookup(%q).upstream.Host = %q, want %q", tt.sni, u.upstream.Host, tt.want)
			}
		})
	}
}

func TestSniFromConn(t *testing.T) {
	t.Parallel()

	conn := &net.TCPConn{}
	if got := sniFromConn(conn); got != "" {
		t.Fatalf("sniFromConn(non-TLS) = %q, want empty", got)
	}
}

func TestSingleConnListener(t *testing.T) {
	t.Parallel()

	serverConn, _ := net.Pipe()
	ln := newSingleConnListener(serverConn)

	got, err := ln.Accept()
	if err != nil {
		t.Fatalf("first Accept: %v", err)
	}
	if got != serverConn {
		t.Fatal("first Accept returned wrong conn")
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := ln.Accept()
		errCh <- err
	}()

	_ = ln.Close()
	select {
	case err := <-errCh:
		if err != net.ErrClosed {
			t.Fatalf("second Accept err = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second Accept did not unblock after Close")
	}

	if ln.Addr() == nil {
		t.Fatal("Addr() should not be nil")
	}
	_ = serverConn.Close()
}

func TestReverseProxyConnHTTP(t *testing.T) {
	var upstreamHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != upstreamHost {
			t.Errorf("upstream Host = %q, want %q", r.Host, upstreamHost)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("upstream-response"))
	}))
	defer upstream.Close()

	upstreamURL, _ := url.Parse(upstream.URL)
	upstreamHost = upstreamURL.Host
	serverConn, clientConn := net.Pipe()

	errCh := make(chan error, 1)
	go func() {
		errCh <- reverseProxyConn(serverConn, &siteEntry{upstream: upstreamURL}, &atomic.Bool{})
	}()

	// net.Pipe is synchronous; write and read must run concurrently.
	go func() {
		_, _ = clientConn.Write([]byte("GET /test HTTP/1.1\r\nHost: a.example.com\r\n\r\n"))
	}()

	clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, _ := clientConn.Read(buf)
	_ = clientConn.Close()

	resp := string(buf[:n])
	if !strings.Contains(resp, "upstream-response") {
		t.Fatalf("response does not contain upstream body: %q", resp)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("reverseProxyConn error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reverseProxyConn timed out")
	}
}

func TestProxyErrorHandler(t *testing.T) {
	proxyErrors = newProxyErrorSink()
	var logged strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	upstream, _ := url.Parse("http://127.0.0.1:9081")
	req := httptest.NewRequest(http.MethodGet, "https://gateway.example.com/browser/wss", nil)
	req.RemoteAddr = "203.0.113.5:54321"
	rec := httptest.NewRecorder()

	proxyErrorHandler(upstream)(rec, req, errors.New("dial tcp 127.0.0.1:9081: connect: connection refused"))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if !strings.Contains(rec.Body.String(), "bad gateway") {
		t.Fatalf("body = %q, want a bad gateway marker", rec.Body.String())
	}

	out := logged.String()
	for _, want := range []string{
		"proxy upstream error",
		"dial tcp 127.0.0.1:9081",
		"gateway.example.com",
		"/browser/wss",
		"203.0.113.5",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("log %q does not contain %q", out, want)
		}
	}
}

func TestReverseProxyConnUpstreamUnreachable(t *testing.T) {
	// Bind and release a port so the upstream dial is refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	upstream, _ := url.Parse("http://" + ln.Addr().String())
	_ = ln.Close()

	serverConn, clientConn := net.Pipe()

	errCh := make(chan error, 1)
	go func() {
		errCh <- reverseProxyConn(serverConn, &siteEntry{upstream: upstream}, &atomic.Bool{})
	}()

	// net.Pipe is synchronous; write and read must run concurrently.
	go func() {
		_, _ = clientConn.Write([]byte("GET /test HTTP/1.1\r\nHost: a.example.com\r\n\r\n"))
	}()

	_ = clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4096)
	n, _ := clientConn.Read(buf)
	_ = clientConn.Close()

	resp := string(buf[:n])
	if !strings.Contains(resp, "502 Bad Gateway") || !strings.Contains(resp, "bad gateway") {
		t.Fatalf("response is not a proxy error: %q", resp)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("reverseProxyConn error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reverseProxyConn timed out")
	}
}

type connWithRemoteAddr struct {
	net.Conn
	addr net.Addr
}

func (c connWithRemoteAddr) RemoteAddr() net.Addr { return c.addr }

func TestReverseProxyConnForwardingHeaders(t *testing.T) {
	const clientIP = "203.0.113.10"
	gotCh := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- r.Clone(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	upstreamURL, _ := url.Parse(upstream.URL)
	rawServer, clientConn := net.Pipe()
	serverConn := connWithRemoteAddr{
		Conn: rawServer,
		addr: &net.TCPAddr{IP: net.ParseIP(clientIP), Port: 54321},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- reverseProxyConn(serverConn, &siteEntry{upstream: upstreamURL}, &atomic.Bool{})
	}()
	go func() {
		_, _ = clientConn.Write([]byte(
			"GET /test HTTP/1.1\r\n" +
				"Host: a.example.com\r\n" +
				"X-Forwarded-For: 1.2.3.4\r\n" +
				"X-Forwarded-Proto: http\r\n" +
				"X-Forwarded-Host: spoofed.example\r\n" +
				"X-Forwarded-Port: 80\r\n" +
				"X-Real-IP: 1.2.3.4\r\n\r\n"))
	}()

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	_, _ = clientConn.Read(buf)
	_ = clientConn.Close()

	select {
	case got := <-gotCh:
		if got.Host != upstreamURL.Host {
			t.Errorf("Host = %q, want upstream %q", got.Host, upstreamURL.Host)
		}
		if got.Header.Get("X-Forwarded-For") != clientIP {
			t.Errorf("X-Forwarded-For = %q, want %q", got.Header.Get("X-Forwarded-For"), clientIP)
		}
		if got.Header.Get("X-Real-IP") != clientIP {
			t.Errorf("X-Real-IP = %q, want %q", got.Header.Get("X-Real-IP"), clientIP)
		}
		if got.Header.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("X-Forwarded-Proto = %q, want https", got.Header.Get("X-Forwarded-Proto"))
		}
		if got.Header.Get("X-Forwarded-Host") != "a.example.com" {
			t.Errorf("X-Forwarded-Host = %q, want a.example.com", got.Header.Get("X-Forwarded-Host"))
		}
		if got.Header.Get("X-Forwarded-Port") != "" {
			t.Errorf("X-Forwarded-Port = %q, want empty", got.Header.Get("X-Forwarded-Port"))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive request")
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("reverseProxyConn error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reverseProxyConn timed out")
	}
}

func TestReverseProxyConnPreserveHost(t *testing.T) {
	gotCh := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	upstreamURL, _ := url.Parse(upstream.URL)
	serverConn, clientConn := net.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- reverseProxyConn(serverConn, &siteEntry{upstream: upstreamURL, preserveHost: true}, &atomic.Bool{})
	}()
	go func() {
		_, _ = clientConn.Write([]byte("GET / HTTP/1.1\r\nHost: miss.example.com\r\n\r\n"))
	}()

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	_, _ = clientConn.Read(buf)
	_ = clientConn.Close()

	select {
	case got := <-gotCh:
		if got != "miss.example.com" {
			t.Fatalf("Host = %q, want miss.example.com", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive request")
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("reverseProxyConn error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reverseProxyConn timed out")
	}
}

func TestHandleConnRoutesFallbackBySNI(t *testing.T) {
	var upstreamHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != upstreamHost {
			t.Errorf("upstream Host = %q, want %q", r.Host, upstreamHost)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("sni-routed"))
	}))
	defer upstream.Close()

	upstreamURL, _ := url.Parse(upstream.URL)
	upstreamHost = upstreamURL.Host
	router := newSiteRouter([]config.SiteRoute{
		{Domains: []string{"route.example.com"}, Upstream: upstream.URL},
	})

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	certServer.Close()

	serverRaw, clientRaw := net.Pipe()
	serverTLS := tls.Server(serverRaw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	clientTLS := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "route.example.com",
		NextProtos:         []string{"http/1.1"},
	})
	defer clientTLS.Close()

	go handleConn(serverTLS, "127.0.0.1:1", router, []proxyProtocolHandler{newSowerProtocolHandler(transportSower.New("secret"))})

	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("tls handshake: %v", err)
	}
	if state := clientTLS.ConnectionState(); state.NegotiatedProtocol != "http/1.1" {
		t.Fatalf("negotiated protocol = %q, want http/1.1", state.NegotiatedProtocol)
	}

	padding := strings.Repeat("x", 512)
	_, _ = clientTLS.Write([]byte("GET /route HTTP/1.1\r\nHost: route.example.com\r\nX-Pad: " + padding + "\r\n\r\n"))

	_ = clientTLS.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, err := clientTLS.Read(buf)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	resp := string(buf[:n])
	if !strings.Contains(resp, "sni-routed") {
		t.Fatalf("response does not contain routed upstream body: %q", resp)
	}
}

// TestHandleConnWaitsForALateFirstRecord pins the probe window: a client whose
// first request record arrives late — one TCP retransmit on a lossy path is
// enough — must still be served. Expiring the probe deadline closes the
// connection with no response at all, which a client cannot tell apart from a
// broken server, and leaves nothing in the upstream's log because the request
// never got there.
func TestHandleConnWaitsForALateFirstRecord(t *testing.T) {
	var upstreamHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != upstreamHost {
			t.Errorf("upstream Host = %q, want %q", r.Host, upstreamHost)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("late-record"))
	}))
	defer upstream.Close()

	upstreamURL, _ := url.Parse(upstream.URL)
	upstreamHost = upstreamURL.Host
	router := newSiteRouter([]config.SiteRoute{
		{Domains: []string{"late.example.com"}, Upstream: upstream.URL},
	})

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	certServer.Close()

	serverRaw, clientRaw := net.Pipe()
	serverTLS := tls.Server(serverRaw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	clientTLS := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "late.example.com",
		NextProtos:         []string{"http/1.1"},
	})
	defer clientTLS.Close()

	go handleConn(serverTLS, "127.0.0.1:1", router, []proxyProtocolHandler{newSowerProtocolHandler(transportSower.New("secret"))})

	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("tls handshake: %v", err)
	}

	// Longer than the pre-fix one-second probe window, well inside the current
	// one: the point is that a stall must not be read as a protocol mismatch.
	time.Sleep(1500 * time.Millisecond)

	padding := strings.Repeat("x", 512)
	if _, err := clientTLS.Write([]byte("GET /late HTTP/1.1\r\nHost: late.example.com\r\nX-Pad: " + padding + "\r\n\r\n")); err != nil {
		t.Fatalf("write request after the stall: %v", err)
	}

	_ = clientTLS.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	n, err := clientTLS.Read(buf)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp := string(buf[:n]); !strings.Contains(resp, "late-record") {
		t.Fatalf("response does not contain routed upstream body: %q", resp)
	}
}

// TestHandleConnPreservesHostForOptedInRoute pins the whole chain: the route
// mapping for both authority values, then the wire, where an opted-in route
// must reach its upstream with the client's authority. An upstream that
// compares Origin against the Host header rejects the rewritten host, and that
// failure only shows up at request time.
func TestHandleConnPreservesHostForOptedInRoute(t *testing.T) {
	const authority = "keep.example.com"
	gotCh := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	router := newSiteRouter([]config.SiteRoute{
		{Domains: []string{authority}, Upstream: upstream.URL, Authority: config.AuthorityClient},
		{Domains: []string{"rewrite.example.com"}, Upstream: "http://127.0.0.1:9001"},
	})
	if entry := router.lookup(authority); entry == nil {
		t.Fatal("lookup returned no entry for the opted-in route")
	} else if !entry.preserveHost {
		t.Error("opted-in route does not forward the client's Host")
	}
	if entry := router.lookup("rewrite.example.com"); entry == nil {
		t.Fatal("lookup returned no entry for the default route")
	} else if entry.preserveHost {
		t.Error("default route forwards the client's Host, want the upstream host")
	}

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	certServer.Close()

	serverRaw, clientRaw := net.Pipe()
	serverTLS := tls.Server(serverRaw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	clientTLS := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         authority,
		NextProtos:         []string{"http/1.1"},
	})
	defer clientTLS.Close()

	go handleConn(serverTLS, "127.0.0.1:1", router, []proxyProtocolHandler{newSowerProtocolHandler(transportSower.New("secret"))})

	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("tls handshake: %v", err)
	}
	_, _ = clientTLS.Write([]byte("GET / HTTP/1.1\r\nHost: " + authority + "\r\n\r\n"))

	select {
	case got := <-gotCh:
		if got != authority {
			t.Fatalf("upstream Host = %q, want %q", got, authority)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive request")
	}
}

func TestSiteRouterResolvePathRoutes(t *testing.T) {
	router := newSiteRouter([]config.SiteRoute{
		{
			Domains:  []string{"site.example.com"},
			Upstream: "http://127.0.0.1:8080",
			Routes: map[string]string{
				"/ws":   "http://127.0.0.1:8082",
				"/wss/": "http://127.0.0.1:8083",
				"/":     "http://127.0.0.1:8084",
			},
		},
		{Domains: []string{"plain.example.com"}, Upstream: "http://127.0.0.1:8080"},
	})

	entry := router.lookup("SITE.example.com")
	if entry == nil {
		t.Fatal("lookup returned nil for routed domain")
	}

	tests := []struct {
		path     string
		wantHost string
	}{
		{"/ws", "127.0.0.1:8082"},
		{"/ws/", "127.0.0.1:8082"},
		{"/ws/extra", "127.0.0.1:8082"},
		{"/wss/other", "127.0.0.1:8083"},
		{"/wsish", "127.0.0.1:8084"}, // longest prefix match, not substring
		{"/other", "127.0.0.1:8084"},
		{"/", "127.0.0.1:8084"},
	}
	for _, tt := range tests {
		got, gotTimeout := entry.resolve(tt.path)
		if got.Host != tt.wantHost {
			t.Errorf("resolve(%q) host = %q, want %q", tt.path, got.Host, tt.wantHost)
		}
		if gotTimeout != defaultResponseHeaderTimeout {
			t.Errorf("resolve(%q) timeout = %s, want %s", tt.path, gotTimeout, defaultResponseHeaderTimeout)
		}
	}

	plain := router.lookup("plain.example.com")
	if plain == nil {
		t.Fatal("lookup returned nil for plain domain")
	}
	if got, gotTimeout := plain.resolve("/anything"); got.Host != "127.0.0.1:8080" || gotTimeout != defaultResponseHeaderTimeout {
		t.Errorf("plain resolve = (%q, %s), want (127.0.0.1:8080, %s)", got.Host, gotTimeout, defaultResponseHeaderTimeout)
	}

	if entry := router.lookup("unknown.example.com"); entry != nil {
		t.Error("lookup returned entry for unrouted domain")
	}
}

func TestSiteRouterResponseHeaderTimeouts(t *testing.T) {
	router := newSiteRouter([]config.SiteRoute{{
		Domains:  []string{"winggate.example.com"},
		Upstream: "http://127.0.0.1:9080",
		Routes: map[string]string{
			"/mcp":         "http://127.0.0.1:9081",
			"/browser/wss": "http://127.0.0.1:9081",
		},
		Timeouts: map[string]time.Duration{
			"/mcp":     11 * time.Minute,
			"/mcp/sub": 2 * time.Minute,
		},
	}})

	entry := router.lookup("winggate.example.com")
	if entry == nil {
		t.Fatal("lookup returned nil")
	}
	for _, tt := range []struct {
		path        string
		wantHost    string
		wantTimeout time.Duration
	}{
		{"/mcp", "127.0.0.1:9081", 11 * time.Minute},
		{"/mcp/", "127.0.0.1:9081", 11 * time.Minute},
		{"/mcp/sub/call", "127.0.0.1:9081", 2 * time.Minute},
		{"/mcpish", "127.0.0.1:9080", defaultResponseHeaderTimeout},
		{"/browser/wss", "127.0.0.1:9081", defaultResponseHeaderTimeout},
		{"/api/v1/health", "127.0.0.1:9080", defaultResponseHeaderTimeout},
	} {
		gotHost, gotTimeout := entry.resolve(tt.path)
		if gotHost.Host != tt.wantHost || gotTimeout != tt.wantTimeout {
			t.Errorf("resolve(%q) = (%q, %s), want (%q, %s)", tt.path, gotHost.Host, gotTimeout, tt.wantHost, tt.wantTimeout)
		}
	}
}

func TestReverseProxyConnIsolatesResponseHeaderTimeoutPerPath(t *testing.T) {
	sharedUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	}))
	defer sharedUpstream.Close()

	upstreamURL, _ := url.Parse(sharedUpstream.URL)
	entry := &siteEntry{
		upstream: upstreamURL,
		timeouts: []pathTimeout{
			{path: "/mcp", responseHeaderTimeout: 500 * time.Millisecond},
			{path: "/fast", responseHeaderTimeout: 30 * time.Millisecond},
		},
	}

	// Drive both paths over the SAME reverseProxyConn and SAME upstream URL to
	// verify proxies/transports are not shared across distinct timeouts.
	serverConn, clientConn := net.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- reverseProxyConn(serverConn, entry, &atomic.Bool{})
	}()

	reader := bufio.NewReader(clientConn)
	sendAndRead := func(path string) *http.Response {
		_ = clientConn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := clientConn.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: winggate.example.com\r\n\r\n")); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatalf("read response %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp
	}

	// First: /mcp gets its 500ms budget and succeeds after the 120ms upstream delay.
	if resp := sendAndRead("/mcp"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp status = %d, want 200", resp.StatusCode)
	}
	// Second: /fast shares the exact same upstream URL yet keeps its 30ms budget -> 502.
	if resp := sendAndRead("/fast"); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("GET /fast status = %d, want 502", resp.StatusCode)
	}
	// Third: /mcp again still keeps 500ms -> 200.
	if resp := sendAndRead("/mcp"); resp.StatusCode != http.StatusOK {
		t.Fatalf("second GET /mcp status = %d, want 200", resp.StatusCode)
	}

	_ = clientConn.Close()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			t.Fatalf("reverseProxyConn error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reverseProxyConn timed out")
	}
}

func TestReverseProxyConnPathRouting(t *testing.T) {
	defaultUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("default-upstream"))
	}))
	defer defaultUpstream.Close()

	wsUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ws-upstream"))
	}))
	defer wsUpstream.Close()

	defaultURL, _ := url.Parse(defaultUpstream.URL)
	wsURL, _ := url.Parse(wsUpstream.URL)
	entry := &siteEntry{
		upstream: defaultURL,
		paths:    []pathRoute{{path: "/ws", upstream: wsURL}},
	}

	for _, tt := range []struct {
		path string
		want string
	}{
		{"/ws", "ws-upstream"},
		{"/ws/extra", "ws-upstream"},
		{"/other", "default-upstream"},
	} {
		serverConn, clientConn := net.Pipe()
		errCh := make(chan error, 1)
		go func() {
			errCh <- reverseProxyConn(serverConn, entry, &atomic.Bool{})
		}()
		go func() {
			_, _ = clientConn.Write([]byte("GET " + tt.path + " HTTP/1.1\r\nHost: a.example.com\r\n\r\n"))
		}()

		_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 4096)
		n, _ := clientConn.Read(buf)
		_ = clientConn.Close()

		if resp := string(buf[:n]); !strings.Contains(resp, tt.want) {
			t.Errorf("GET %s response %q does not contain %q", tt.path, resp, tt.want)
		}

		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, net.ErrClosed) {
				t.Fatalf("reverseProxyConn error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("reverseProxyConn timed out")
		}
	}
}

func TestReverseProxyConnPathRoutedWebSocket(t *testing.T) {
	upstreamHit := make(chan string, 1)
	wsUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit <- r.URL.Path
		key := r.Header.Get("Sec-WebSocket-Key")
		if key == "" {
			t.Errorf("missing Sec-WebSocket-Key")
			return
		}
		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Sec-WebSocket-Accept", websocketAcceptKey(key))
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	defer wsUpstream.Close()

	defaultURL, _ := url.Parse("http://127.0.0.1:1") // must never be dialed
	wsURL, _ := url.Parse(wsUpstream.URL)
	entry := &siteEntry{
		upstream: defaultURL,
		paths:    []pathRoute{{path: "/ws", upstream: wsURL}},
	}

	serverConn, clientConn := net.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- reverseProxyConn(serverConn, entry, &atomic.Bool{})
	}()

	go func() {
		req := "GET /ws HTTP/1.1\r\n" +
			"Host: a.example.com\r\n" +
			"Connection: Upgrade\r\n" +
			"Upgrade: websocket\r\n" +
			"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
			"Sec-WebSocket-Version: 13\r\n\r\n"
		_, _ = clientConn.Write([]byte(req))
	}()

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, _ := clientConn.Read(buf)
	_ = clientConn.Close()

	resp := string(buf[:n])
	if !strings.Contains(resp, "101 Switching Protocols") {
		t.Fatalf("upgrade response = %q, want 101 Switching Protocols", resp)
	}

	select {
	case path := <-upstreamHit:
		if path != "/ws" {
			t.Fatalf("upstream path = %q, want /ws", path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive upgrade request")
	}

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			t.Fatalf("reverseProxyConn error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reverseProxyConn timed out")
	}
}

func TestReverseProxyConnWebSocket(t *testing.T) {
	upstreamHit := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit <- r

		if r.Header.Get("Upgrade") != "websocket" {
			t.Errorf("Upgrade header = %q, want websocket", r.Header.Get("Upgrade"))
		}
		if !strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
			t.Errorf("Connection header = %q, want contains upgrade", r.Header.Get("Connection"))
		}

		key := r.Header.Get("Sec-WebSocket-Key")
		if key == "" {
			// The handler runs on the httptest server goroutine, not the test
			// goroutine: t.Fatal would Goexit only this goroutine and can hang
			// the test server, so report the failure and abort the handler.
			t.Errorf("missing Sec-WebSocket-Key")
			return
		}

		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Sec-WebSocket-Accept", websocketAcceptKey(key))
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	defer upstream.Close()

	upstreamURL, _ := url.Parse(upstream.URL)
	serverConn, clientConn := net.Pipe()

	errCh := make(chan error, 1)
	go func() {
		errCh <- reverseProxyConn(serverConn, &siteEntry{upstream: upstreamURL}, &atomic.Bool{})
	}()

	go func() {
		req := "GET /ws HTTP/1.1\r\n" +
			"Host: a.example.com\r\n" +
			"Connection: Upgrade\r\n" +
			"Upgrade: websocket\r\n" +
			"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
			"Sec-WebSocket-Version: 13\r\n\r\n"
		_, _ = clientConn.Write([]byte(req))
	}()

	clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, _ := clientConn.Read(buf)
	_ = clientConn.Close()

	resp := string(buf[:n])
	if !strings.Contains(resp, "101 Switching Protocols") {
		t.Fatalf("upgrade response = %q, want 101 Switching Protocols", resp)
	}
	wantAccept := websocketAcceptKey("dGhlIHNhbXBsZSBub25jZQ==")
	if !strings.Contains(resp, "Sec-Websocket-Accept: "+wantAccept) {
		t.Fatalf("response missing accept key %q: %q", wantAccept, resp)
	}

	select {
	case <-upstreamHit:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive upgrade request")
	}

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			t.Fatalf("reverseProxyConn error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reverseProxyConn timed out")
	}
}

func websocketAcceptKey(key string) string {
	const magic = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	h := sha1.New()
	_, _ = h.Write([]byte(key + magic))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// proxyRoundTrip drives one HTTP request through reverseProxyConn over an
// in-memory connection and returns the parsed response. Reverse proxies keep
// the connection alive, so the response is parsed instead of read as raw
// bytes: a 401 body may arrive after the headers.
func proxyRoundTrip(t *testing.T, entry *siteEntry, raw string) *http.Response {
	t.Helper()

	serverConn, clientConn := net.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- reverseProxyConn(serverConn, entry, &atomic.Bool{})
	}()

	go func() {
		_, _ = clientConn.Write([]byte(raw))
	}()

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	t.Cleanup(func() {
		_ = resp.Body.Close()
		_ = clientConn.Close()
		select {
		case <-errCh:
		case <-time.After(2 * time.Second):
		}
	})
	return resp
}

// startCapturingUpstream starts an HTTP server that records the Authorization
// header of every request and answers with body. It uses a bare http.Server
// rather than httptest.NewServer because httptest.Server.Close waits for
// in-flight handlers: a failed assertion that leaves the capture channel
// unread would wedge the test instead of failing it.
func startCapturingUpstream(t *testing.T, body string) (*url.URL, chan string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	authCh := make(chan string, 8)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCh <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(body))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	return &url.URL{Scheme: "http", Host: ln.Addr().String()}, authCh
}

func TestReverseProxyConnBasicAuthGate(t *testing.T) {
	t.Parallel()

	upstream, upstreamAuth := startCapturingUpstream(t, "gated-upstream")

	router := newSiteRouter([]config.SiteRoute{{
		Domains:  []string{"gated.example.com"},
		Upstream: upstream.String(),
		Auth:     config.SiteRouteAuth{Username: "alice", Password: "s3cret"},
	}})
	entry := router.lookup("gated.example.com")
	if entry == nil {
		t.Fatal("gated route not found")
	}

	t.Run("missing credentials", func(t *testing.T) {
		resp := proxyRoundTrip(t, entry, "GET / HTTP/1.1\r\nHost: gated.example.com\r\n\r\n")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
		}
		if got := resp.Header.Get("WWW-Authenticate"); !strings.HasPrefix(got, "Basic ") {
			t.Fatalf("WWW-Authenticate = %q, want a Basic challenge", got)
		}
		select {
		case got := <-upstreamAuth:
			t.Fatalf("upstream was reached with Authorization %q", got)
		default:
		}
	})

	t.Run("wrong credentials", func(t *testing.T) {
		resp := proxyRoundTrip(t, entry,
			"GET / HTTP/1.1\r\nHost: gated.example.com\r\n"+
				"Authorization: "+basicAuthHeader("alice", "wrong")+"\r\n\r\n")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
		}
		select {
		case got := <-upstreamAuth:
			t.Fatalf("upstream was reached with Authorization %q", got)
		default:
		}
	})

	t.Run("valid credentials are consumed by the edge", func(t *testing.T) {
		resp := proxyRoundTrip(t, entry,
			"GET / HTTP/1.1\r\nHost: gated.example.com\r\n"+
				"Authorization: "+basicAuthHeader("alice", "s3cret")+"\r\n\r\n")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
		}
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "gated-upstream" {
			t.Fatalf("body = %q, want gated-upstream", body)
		}
		select {
		case got := <-upstreamAuth:
			if got != "" {
				t.Fatalf("upstream saw Authorization %q, want the edge credential stripped", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("upstream did not receive the gated request")
		}
	})
}

func TestReverseProxyConnUngatedRouteKeepsAuthorization(t *testing.T) {
	t.Parallel()

	upstream, upstreamAuth := startCapturingUpstream(t, "open-upstream")

	router := newSiteRouter([]config.SiteRoute{{
		Domains:  []string{"open.example.com"},
		Upstream: upstream.String(),
	}})
	entry := router.lookup("open.example.com")
	if entry == nil {
		t.Fatal("ungated route not found")
	}

	resp := proxyRoundTrip(t, entry,
		"GET / HTTP/1.1\r\nHost: open.example.com\r\nAuthorization: Bearer upstream-token\r\n\r\n")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	select {
	case got := <-upstreamAuth:
		// A route without a gate must stay byte-compatible with the previous
		// behavior: the client's own credentials belong to the upstream.
		if got != "Bearer upstream-token" {
			t.Fatalf("upstream saw Authorization %q, want the client header untouched", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive the request")
	}
}

func TestReverseProxyConnUpstreamUserinfoSendsBasicAuth(t *testing.T) {
	t.Parallel()

	upstream, upstreamAuth := startCapturingUpstream(t, "upstream-authed")
	upstream.User = url.UserPassword("upuser", "uppass")

	resp := proxyRoundTrip(t, &siteEntry{upstream: upstream},
		"GET / HTTP/1.1\r\nHost: a.example.com\r\n\r\n")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	// httputil.ReverseProxy sends the request through a Transport, which drops
	// URL userinfo: net/http only turns it into Basic credentials in
	// http.Client. The proxy must set the header itself.
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("upuser:uppass"))
	select {
	case got := <-upstreamAuth:
		if got != want {
			t.Fatalf("upstream saw Authorization %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive the request")
	}
}

func TestProxyErrorHandlerRedactsUpstreamCredentials(t *testing.T) {
	proxyErrors = newProxyErrorSink()
	var logged strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	upstream, _ := url.Parse("http://alice:s3cret@127.0.0.1:9081")
	req := httptest.NewRequest(http.MethodGet, "https://gateway.example.com/", nil)
	rec := httptest.NewRecorder()

	proxyErrorHandler(upstream)(rec, req, errors.New("dial tcp 127.0.0.1:9081: connect: connection refused"))

	out := logged.String()
	if strings.Contains(out, "s3cret") {
		t.Fatalf("log leaks the upstream password: %q", out)
	}
	if !strings.Contains(out, "alice:xxxxx@127.0.0.1:9081") {
		t.Fatalf("log does not identify the upstream: %q", out)
	}
}

func TestHandleConnFallsBackToFakeSiteWhenSNIMisses(t *testing.T) {
	gotCh := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- r.Clone(r.Context())
		_, _ = w.Write([]byte("fake-site-fallback"))
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	certServer.Close()

	serverRaw, clientRaw := net.Pipe()
	serverTLS := tls.Server(serverRaw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	clientTLS := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "miss.example.com",
		NextProtos:         []string{"http/1.1"},
	})
	defer clientTLS.Close()

	router := newSiteRouter([]config.SiteRoute{
		{Domains: []string{"route.example.com"}, Upstream: "http://127.0.0.1:1"},
	})
	go handleConn(serverTLS, upstreamURL.Host, router, []proxyProtocolHandler{newSowerProtocolHandler(transportSower.New("secret"))})

	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("tls handshake: %v", err)
	}

	padding := strings.Repeat("x", 512)
	_, _ = clientTLS.Write([]byte(
		"GET /fallback HTTP/1.1\r\n" +
			"Host: miss.example.com\r\n" +
			"X-Forwarded-For: 1.2.3.4\r\n" +
			"X-Forwarded-Proto: http\r\n" +
			"X-Forwarded-Host: spoofed.example\r\n" +
			"X-Real-IP: 1.2.3.4\r\n" +
			"X-Pad: " + padding + "\r\n\r\n"))

	_ = clientTLS.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, err := clientTLS.Read(buf)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	resp := string(buf[:n])
	if !strings.Contains(resp, "fake-site-fallback") {
		t.Fatalf("response does not contain fake site body: %q", resp)
	}

	select {
	case got := <-gotCh:
		if got.Host != "miss.example.com" {
			t.Errorf("Host = %q, want miss.example.com", got.Host)
		}
		if got.Header.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("X-Forwarded-Proto = %q, want https", got.Header.Get("X-Forwarded-Proto"))
		}
		if got.Header.Get("X-Forwarded-Host") != "miss.example.com" {
			t.Errorf("X-Forwarded-Host = %q, want miss.example.com", got.Header.Get("X-Forwarded-Host"))
		}
		if got.Header.Get("X-Forwarded-For") == "1.2.3.4" {
			t.Errorf("X-Forwarded-For still spoofed: %q", got.Header.Get("X-Forwarded-For"))
		}
		if got.Header.Get("X-Real-IP") == "1.2.3.4" {
			t.Errorf("X-Real-IP still spoofed: %q", got.Header.Get("X-Real-IP"))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive request")
	}
}

func TestHandleConnFakeSiteHTTPSplitRequestLineSetsProxyHeaders(t *testing.T) {
	gotCh := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- r.Clone(r.Context())
		_, _ = w.Write([]byte("split-fallback"))
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	certServer.Close()

	serverRaw, clientRaw := net.Pipe()
	serverTLS := tls.Server(serverRaw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	clientTLS := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "miss.example.com",
		NextProtos:         []string{"http/1.1"},
	})
	defer clientTLS.Close()

	go handleConn(serverTLS, upstreamURL.Host, siteRouter{}, []proxyProtocolHandler{newSowerProtocolHandler(transportSower.New("secret"))})

	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("tls handshake: %v", err)
	}

	_, _ = clientTLS.Write([]byte("GET /fall"))
	_, _ = clientTLS.Write([]byte("back HTTP/1.1\r\nHost: miss.example.com\r\n\r\n"))

	_ = clientTLS.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, err := clientTLS.Read(buf)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if !strings.Contains(string(buf[:n]), "split-fallback") {
		t.Fatalf("response does not contain fake site body: %q", buf[:n])
	}

	select {
	case got := <-gotCh:
		if got.Header.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("X-Forwarded-Proto = %q, want https", got.Header.Get("X-Forwarded-Proto"))
		}
		if got.Host != "miss.example.com" {
			t.Errorf("Host = %q, want miss.example.com", got.Host)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive request")
	}
}

func TestHandleConnRelaysNonHTTPFakeSiteWhenProbeMisses(t *testing.T) {
	fakeSite := startRawTCPServer(t, "raw-fallback")

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	certServer.Close()

	serverRaw, clientRaw := net.Pipe()
	serverTLS := tls.Server(serverRaw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	clientTLS := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "miss.example.com",
		NextProtos:         []string{"http/1.1"},
	})
	defer clientTLS.Close()

	go handleConn(serverTLS, fakeSite, siteRouter{}, []proxyProtocolHandler{newSowerProtocolHandler(transportSower.New("secret"))})

	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("tls handshake: %v", err)
	}
	_ = clientTLS.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := clientTLS.Write([]byte("not-http-payload")); err != nil {
		t.Fatalf("write non-http payload: %v", err)
	}

	buf := make([]byte, 4096)
	n, err := clientTLS.Read(buf)
	if err != nil {
		t.Fatalf("read fallback response: %v", err)
	}
	if !strings.Contains(string(buf[:n]), "raw-fallback") {
		t.Fatalf("response does not contain raw fallback body: %q", buf[:n])
	}
}

func TestHandleConnFallsBackAfterSowerAuthFailure(t *testing.T) {
	fakeSite := startRawTCPServer(t, "auth-fallback")

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	certServer.Close()

	serverRaw, clientRaw := net.Pipe()
	serverTLS := tls.Server(serverRaw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	clientTLS := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "miss.example.com",
		NextProtos:         []string{"http/1.1"},
	})
	defer clientTLS.Close()

	go handleConn(serverTLS, fakeSite, siteRouter{}, []proxyProtocolHandler{newSowerProtocolHandler(transportSower.New("secret"))})

	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("tls handshake: %v", err)
	}
	_ = clientTLS.SetDeadline(time.Now().Add(2 * time.Second))
	if err := transportSower.New("wrong-password").Wrap(clientTLS, "example.com", 443); err != nil {
		t.Fatalf("write invalid sower request: %v", err)
	}

	buf := make([]byte, 4096)
	n, err := clientTLS.Read(buf)
	if err != nil {
		t.Fatalf("read fallback response: %v", err)
	}
	resp := string(buf[:n])
	if !strings.Contains(resp, "auth-fallback") {
		t.Fatalf("response does not contain fallback body: %q", resp)
	}
}

// Positive control for transport dispatch: a frame authenticated with the
// configured password must be relayed to the target named inside the frame.
// TestHandleConnFallsBackAfterSowerAuthFailure is the negative arm (wrong
// password falls back to the website path), and the two fallback/target bodies
// differ so neither arm can pass as the other.
func TestHandleConnRelaysAfterSowerAuth(t *testing.T) {
	target := startRawTCPServer(t, "relay-target")
	fallback := startRawTCPServer(t, "wrong-path")

	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatalf("split target addr: %v", err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatalf("parse target port: %v", err)
	}

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	certServer.Close()

	serverRaw, clientRaw := net.Pipe()
	serverTLS := tls.Server(serverRaw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	clientTLS := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "relay.example.com",
		NextProtos:         []string{"http/1.1"},
	})
	defer clientTLS.Close()

	go handleConn(serverTLS, fallback, siteRouter{}, []proxyProtocolHandler{newSowerProtocolHandler(transportSower.New("secret"))})

	if err := clientTLS.Handshake(); err != nil {
		t.Fatalf("tls handshake: %v", err)
	}
	_ = clientTLS.SetDeadline(time.Now().Add(2 * time.Second))
	if err := transportSower.New("secret").Wrap(clientTLS, host, uint16(port)); err != nil {
		t.Fatalf("write sower request: %v", err)
	}
	if _, err := clientTLS.Write([]byte("ping")); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	buf := make([]byte, 4096)
	n, err := clientTLS.Read(buf)
	if err != nil {
		t.Fatalf("read relayed response: %v", err)
	}
	resp := string(buf[:n])
	if strings.Contains(resp, "wrong-path") {
		t.Fatalf("authenticated frame fell back to the website path: %q", resp)
	}
	if !strings.Contains(resp, "relay-target") {
		t.Fatalf("response is not from the framed target: %q", resp)
	}
}

func TestHTTPRequestLineProbe(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"GET / HTTP/1.1\r\nHost: x\r\n\r\n", true},
		{"POST /submit HTTP/1.0\r\n\r\n", true},
		{"CONNECT example.com:443 HTTP/1.1\r\n", true},
		{"GET / HTTP/1.1\nHost: x\n\n", true},
		{"GET / HTTP/1.1", true},
		{"GET / HTTP/1.1\r", true},
		{"GET / HTTP/1.10\r\n", false},
		{"GET / HTTP/1.1 extra\r\n", false},
		{"GET /fall", false},
		{"hello", false},
		{"\x80xxxx", false},
		{"GETX / HTTP/1.1\r\n", false},
	}
	for _, tt := range tests {
		if got := httpRequestLineProbe([]byte(tt.in)); got != tt.want {
			t.Errorf("httpRequestLineProbe(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestCouldBeHTTPRequestLine(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"G", true},
		{"GET", true},
		{"GET /fall", true},
		{"GET / HTTP/1.", true},
		{"GET / HTTP/1.1\r", true},
		{"GET / HTTP/1.1\r\n", false},
		{"hello", false},
		{"\x80", false},
		{"GET / HTTP/1.10", false},
	}
	for _, tt := range tests {
		if got := couldBeHTTPRequestLine([]byte(tt.in)); got != tt.want {
			t.Errorf("couldBeHTTPRequestLine(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// The fake-site decoy answers unknown SNI and must stay open: it is what a
// prober sees, and a gate there would protect the wrong thing. A real site
// that needs a visitor gate belongs in site_routes.
func TestFakeSiteEntryIsNeverGated(t *testing.T) {
	t.Parallel()

	if entry := newFakeSiteEntry("127.0.0.1:80"); entry.basicAuth != nil {
		t.Fatal("fake-site fallback must not be gated")
	}
}

func TestNewFakeSiteEntry(t *testing.T) {
	e := newFakeSiteEntry("127.0.0.1:9080")
	if e.upstream.String() != "http://127.0.0.1:9080" {
		t.Fatalf("upstream = %q, want http://127.0.0.1:9080", e.upstream.String())
	}
	if !e.preserveHost {
		t.Fatal("preserveHost = false, want true")
	}
	v6 := newFakeSiteEntry("[::1]:8080")
	if v6.upstream.Host != "[::1]:8080" {
		t.Fatalf("ipv6 host = %q, want [::1]:8080", v6.upstream.Host)
	}
}

func TestExtendHTTPRequestProbeReadsSplitRequestLine(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	go func() {
		_, _ = client.Write([]byte("GET /fall"))
		_, _ = client.Write([]byte("back HTTP/1.1\r\nHost: x\r\n\r\n"))
	}()

	_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
	first := make([]byte, protocolProbeMaxBytes)
	n, err := server.Read(first)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	got := extendHTTPRequestProbe(server, first[:n])
	if !httpRequestLineProbe(got) {
		t.Fatalf("extended probe not HTTP request line: %q", got)
	}
}

func TestExtendHTTPRequestProbeSkipsNonHTTP(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	got := extendHTTPRequestProbe(server, []byte("not-http"))
	if string(got) != "not-http" {
		t.Fatalf("probe = %q, want not-http", got)
	}
}

func startRawTCPServer(t *testing.T, body string) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen raw server: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		buf := make([]byte, 1024)
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte(body))
	}()

	return ln.Addr().String()
}

// testCertBlob builds an autocert-format cache entry (private key PEM first,
// certificate PEM second) for a self-signed certificate of the given name.
// The key type is caller-chosen: autocert keys its cache by client
// capabilities, so a zero-value ClientHelloInfo (non-ECDSA) resolves to the
// "domain+rsa" key while an ECDSA-capable hello resolves to the bare domain.
func testCertBlob(t *testing.T, name string, key crypto.Signer) ([]byte, tls.Certificate) {
	t.Helper()

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		DNSNames:              []string{name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}

	var keyBlock *pem.Block
	switch k := key.(type) {
	case *rsa.PrivateKey:
		keyBlock = &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}
	case *ecdsa.PrivateKey:
		keyDER, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			t.Fatalf("marshal ECDSA key: %v", err)
		}
		keyBlock = &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}
	default:
		t.Fatalf("unsupported key type %T", key)
	}
	blob := append(pem.EncodeToMemory(keyBlock),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	return blob, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// stubAutocertCache serves ECDSA and RSA certificate blobs under autocert's
// capability-derived keys and reports a cache miss otherwise, so autocert
// falls through to issuance.
type stubAutocertCache struct {
	ecdsaBlob []byte // bare-domain key
	rsaBlob   []byte // "domain+rsa" key
}

func (c stubAutocertCache) Get(_ context.Context, name string) ([]byte, error) {
	switch name {
	case "primary.example.com":
		if c.ecdsaBlob != nil {
			return c.ecdsaBlob, nil
		}
	case "primary.example.com+rsa":
		if c.rsaBlob != nil {
			return c.rsaBlob, nil
		}
	}
	return nil, autocert.ErrCacheMiss
}

func (stubAutocertCache) Put(context.Context, string, []byte) error { return nil }

func (stubAutocertCache) Delete(context.Context, string) error { return nil }

func TestGetCertificateFallbackForUnknownSNI(t *testing.T) {
	t.Parallel()

	rsaBlob, rsaCert := testCertBlob(t, "primary.example.com", mustRSAKey(t))
	ecdsaBlob, ecdsaCert := testCertBlob(t, "primary.example.com", mustECDSAKey(t))
	manager := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		Cache:      stubAutocertCache{ecdsaBlob: ecdsaBlob, rsaBlob: rsaBlob},
		HostPolicy: autocert.HostWhitelist("primary.example.com"),
		// Keep the test hermetic even if the cache lookup misses.
		Client: &acme.Client{DirectoryURL: "https://127.0.0.1:1/directory"},
	}

	var cfg config.SowerdConfig
	cfg.LogLevel = slog.LevelDebug
	cfg.ServeIP = "0.0.0.0"
	cfg.Password = "secret"
	cfg.FakeSite = "127.0.0.1:8080"
	cfg.Cert.Domains = []string{"primary.example.com"}

	getCert := getCertificateWithFallback(manager, cfg)

	// An ECDSA-capable hello must be answered with the ECDSA certificate: the
	// fallback carries the client's capabilities over to autocert, and a
	// regression to a bare ServerName hello would silently serve the RSA one.
	ecdsaHello := &tls.ClientHelloInfo{
		ServerName:       "prober.example.org",
		SignatureSchemes: []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256},
		SupportedCurves:  []tls.CurveID{tls.CurveP256},
		CipherSuites:     []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
	}

	tests := []struct {
		name  string
		hello *tls.ClientHelloInfo
		want  tls.Certificate
	}{
		// Active probers use arbitrary or empty SNI; the handshake must be
		// answered with the primary domain's certificate, like a real site's
		// default vhost, instead of failing at the TLS layer. Zero-value
		// hellos resolve to autocert's "domain+rsa" cache key.
		{name: "unknown SNI gets fallback cert", hello: &tls.ClientHelloInfo{ServerName: "prober.example.org"}, want: rsaCert},
		{name: "empty SNI gets fallback cert", hello: &tls.ClientHelloInfo{}, want: rsaCert},
		{name: "whitelisted SNI gets its cert", hello: &tls.ClientHelloInfo{ServerName: "primary.example.com"}, want: rsaCert},
		{name: "unknown SNI with ECDSA-capable hello gets ECDSA cert", hello: ecdsaHello, want: ecdsaCert},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := getCert(tt.hello)
			if err != nil {
				t.Fatalf("GetCertificate(%q): %v", tt.hello.ServerName, err)
			}
			if len(got.Certificate) != 1 || !bytes.Equal(got.Certificate[0], tt.want.Certificate[0]) {
				t.Fatalf("GetCertificate(%q) returned an unexpected certificate", tt.hello.ServerName)
			}
		})
	}
}

func mustRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	return key
}

func mustECDSAKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	return key
}

func TestGetCertificateFallbackNeverMasksIssuanceErrors(t *testing.T) {
	t.Parallel()

	// Empty cache + a dead ACME directory: any whitelisted name falls through
	// to issuance and fails. The error must surface as-is, not be masked by a
	// wrong-name fallback certificate.
	manager := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		Cache:      stubAutocertCache{},
		HostPolicy: autocert.HostWhitelist("primary.example.com"),
		Client:     &acme.Client{DirectoryURL: "https://127.0.0.1:1/directory"},
	}

	var cfg config.SowerdConfig
	cfg.LogLevel = slog.LevelDebug
	cfg.ServeIP = "0.0.0.0"
	cfg.Password = "secret"
	cfg.FakeSite = "127.0.0.1:8080"
	cfg.Cert.Domains = []string{"primary.example.com"}

	getCert := getCertificateWithFallback(manager, cfg)

	got, err := getCert(&tls.ClientHelloInfo{ServerName: "primary.example.com"})
	if err == nil {
		t.Fatal("issuance error was masked by a fallback certificate")
	}
	if got != nil {
		t.Fatalf("expected no certificate on issuance failure, got %v", got)
	}
}

// The plain-HTTP listener serves the whole internet. Every timeout must stay
// set: without them one connection that never finishes a request pins a
// goroutine, a socket and its buffers for as long as the peer keeps the
// connection open, which is the unbounded hold the 2026-10-12 OOM investigation
// pointed at.
func TestRedirectServerBoundsEveryConnection(t *testing.T) {
	t.Parallel()

	srv := newRedirectServer("127.0.0.1:0", http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 {
		t.Error("ReadHeaderTimeout is unset: a peer can hold a connection by sending a partial request head")
	}
	if srv.ReadTimeout <= 0 {
		t.Error("ReadTimeout is unset: a peer can hold a connection by trickling a body")
	}
	if srv.WriteTimeout <= 0 {
		t.Error("WriteTimeout is unset: a peer that stops reading keeps the connection and its buffers")
	}
	if srv.IdleTimeout <= 0 {
		t.Error("IdleTimeout is unset: a keep-alive connection is never reclaimed")
	}
}

func TestConnLimiter(t *testing.T) {
	t.Parallel()

	limiter := newConnLimiter(2)
	if !limiter.acquire() || !limiter.acquire() {
		t.Fatal("acquire within the cap failed")
	}
	if limiter.acquire() {
		t.Fatal("acquire beyond the cap succeeded")
	}

	limiter.release()
	if !limiter.acquire() {
		t.Fatal("acquire after release failed")
	}

	limiter.release()
	limiter.release()
}

// scriptedListener hands out canned connections in order, standing in for the
// TLS listener so the accept path can be driven without a handshake.
type scriptedListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newScriptedListener(conns ...net.Conn) *scriptedListener {
	queued := make(chan net.Conn, len(conns))
	for _, conn := range conns {
		queued <- conn
	}
	return &scriptedListener{conns: queued, done: make(chan struct{})}
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *scriptedListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *scriptedListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

func TestServe443DropsConnectionsBeyondLimit(t *testing.T) {
	t.Parallel()

	// The first connection occupies the only slot until its probe deadline
	// expires, so the second must be refused instead of queued.
	heldServer, heldClient := net.Pipe()
	t.Cleanup(func() { _ = heldClient.Close() })
	refusedServer, refusedClient := net.Pipe()
	t.Cleanup(func() { _ = refusedClient.Close() })

	ln := newScriptedListener(heldServer, refusedServer)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		// Port 1 refuses immediately, so the held connection is released
		// without waiting for a real upstream.
		_ = serve443(context.Background(), ln, "127.0.0.1:1", siteRouter{routes: map[string]*siteEntry{}}, nil, newConnLimiter(1))
	}()

	_ = refusedClient.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := refusedClient.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection beyond the cap was served, want it closed on accept")
	} else if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("connection beyond the cap stayed open until the client gave up")
	}
}

func TestDumpHeapProfileWritesReadableProfile(t *testing.T) {
	t.Parallel()

	path, err := dumpHeapProfile(t.TempDir())
	if err != nil {
		t.Fatalf("dump heap profile: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read heap profile: %v", err)
	}
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		t.Fatalf("heap profile %s is not a gzip-compressed pprof profile (%d bytes)", path, len(data))
	}
}

// relay.Relay only arms read deadlines, so a peer that stops reading used to
// block its writer forever and leak the connection pair. The stall wrapper is
// what makes that write fail instead.
func TestWriteStallConnFailsAStalledWrite(t *testing.T) {
	t.Parallel()

	peer, stalled := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	t.Cleanup(func() { _ = stalled.Close() })

	conn := &writeStallConn{Conn: stalled, stall: 50 * time.Millisecond}
	done := make(chan error, 1)
	go func() {
		// The peer never reads, so this write can only end on the deadline.
		_, err := conn.Write(make([]byte, 1<<16))
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("write to a peer that never reads succeeded, want a deadline error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write to a peer that never reads blocked past the stall deadline")
	}
}

func TestProxyErrorSinkCollapsesBurstsIntoOneLine(t *testing.T) {
	sink := newProxyErrorSink()
	start := time.Unix(1_700_000_000, 0)
	key := "http://127.0.0.1:9080|connection_refused"

	// First failure in the window logs immediately.
	if suppressed, log := sink.record(key, start); !log || suppressed != 0 {
		t.Fatalf("first failure = (suppressed=%d, log=%v), want (0, true)", suppressed, log)
	}
	// The rest of the burst is counted, not logged.
	for i := 1; i <= 11; i++ {
		if suppressed, log := sink.record(key, start.Add(time.Duration(i)*time.Second)); log {
			t.Fatalf("failure %d was logged inside the window", i)
		} else if suppressed != 0 {
			t.Fatalf("failure %d reported suppressed=%d inside the window", i, suppressed)
		}
	}
	// The next window's first line stands for the previous burst.
	if suppressed, log := sink.record(key, start.Add(proxyErrorWindow)); !log || suppressed != 11 {
		t.Fatalf("next window = (suppressed=%d, log=%v), want (11, true)", suppressed, log)
	}
}

func TestProxyErrorSinkKeysOnUpstreamAndClass(t *testing.T) {
	sink := newProxyErrorSink()
	now := time.Unix(1_700_000_000, 0)
	if _, log := sink.record("a|connection_refused", now); !log {
		t.Fatal("first failure of a new key must log")
	}
	// A different upstream, and a different class on the same upstream, are
	// separate bursts: one dead route must not silence another's first line.
	for _, key := range []string{"b|connection_refused", "a|timeout"} {
		if suppressed, log := sink.record(key, now); !log || suppressed != 0 {
			t.Fatalf("%s = (suppressed=%d, log=%v), want (0, true)", key, suppressed, log)
		}
	}
}

func TestProxyErrorClass(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", fmt.Errorf("dial tcp 127.0.0.1:9080: %w", syscall.ECONNREFUSED), "connection_refused"},
		{"timeout", timeoutError{}, "timeout"},
		{"connect probe", errors.New("client sent unsupported CONNECT request"), "unsupported_connect"},
		{"other", errors.New("http: server closed idle connection"), "error"},
	} {
		if got := proxyErrorClass(tt.err); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// timeoutError is a net.Error that reports a timeout without a real socket.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }
