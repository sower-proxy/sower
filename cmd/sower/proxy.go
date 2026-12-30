package main

import (
	"bufio"
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
	"github.com/sower-proxy/conns/relay"
	"github.com/sower-proxy/conns/reread"
	"github.com/sower-proxy/sower/internal/admin"
	"github.com/sower-proxy/sower/pkg/upstreamtls"
	"github.com/sower-proxy/sower/router"
	"github.com/sower-proxy/sower/transport"
	"github.com/sower-proxy/sower/transport/socks5"
	"github.com/sower-proxy/sower/transport/sower"
)

const (
	proxyDialTimeout = 10 * time.Second
	proxyReadTimeout = 15 * time.Second

	tlsRecordHeaderLen       = 5
	tlsRecordTypeHandshake   = 22
	tlsHandshakeTypeHello    = 1
	maxTLSPlaintextRecordLen = 64 * 1024
	socks5SNISniffTimeout    = 3 * time.Second
)

func GenProxyDial(proxyType, proxyHost, proxyPassword, dns string, tlsOptions upstreamtls.Options, stats *admin.Stats) (router.ProxyDialFn, error) {
	var proxy transport.Transport
	var dialFn func() (net.Conn, error)

	dialer := &net.Dialer{
		Timeout:   proxyDialTimeout,
		KeepAlive: 30 * time.Second,
		Resolver: &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				d := net.Dialer{Timeout: proxyDialTimeout}
				c, err := d.DialContext(ctx, "udp", net.JoinHostPort(dns, "53"))
				if err != nil {
					slog.Warn("dial fallback dns failed, use default dns setting", "error", err)
					if stats != nil {
						stats.RecordProxyError("dns", fmt.Sprintf("fallback dial %s: %v", dns, err))
					}
					c, err = d.DialContext(ctx, network, address)
				}
				return c, err
			},
		},
	}

	switch proxyType {
	case "sower":
		tlsDialFn, err := newTLSDialFn(dialer, proxyHost, tlsOptions)
		if err != nil {
			return nil, err
		}
		proxy = sower.New(proxyPassword)
		dialFn = tlsDialFn
	case "socks5":
		proxy = socks5.New()
		dialFn = func() (net.Conn, error) {
			return dialer.Dial("tcp", proxyHost)
		}
	default:
		return nil, fmt.Errorf("unknown proxy type %q", proxyType)
	}

	return func(network, host string, port uint16) (net.Conn, error) {
		if host == "" || port == 0 {
			return nil, fmt.Errorf("invalid addr(%s:%d)", host, port)
		}

		conn, err := dialFn()
		if err != nil {
			return nil, err
		}

		if err := proxy.Wrap(conn, host, port); err != nil {
			conn.Close()
			return nil, err
		}

		return conn, nil
	}, nil
}

func newTLSDialFn(dialer *net.Dialer, proxyHost string, tlsOptions upstreamtls.Options) (func() (net.Conn, error), error) {
	dialAddr, err := upstreamDialAddr(proxyHost, "443")
	if err != nil {
		return nil, err
	}
	if tlsOptions.ClientHello != "" {
		if err := upstreamtls.ValidateClientHello(tlsOptions.ClientHello); err != nil {
			return nil, err
		}
	}

	return func() (net.Conn, error) {
		return upstreamtls.Dial(dialer, "tcp", dialAddr, tlsOptions)
	}, nil
}

// hostOnly strips the port from a host:port string, returning the input
// unchanged when it has no port.
func hostOnly(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// splitHostPort splits host:port, falling back to defPort when addr has no
// port or the port is invalid.
func splitHostPort(addr string, defPort uint16) (string, uint16) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return addr, defPort
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return host, defPort
	}
	return host, uint16(p)
}

// isPolicyRefusal reports whether a dial error is the proxy answering a policy
// refusal rather than failing to reach a target: a blocked target, or one that
// resolves into this client's own listener and would re-enter the proxy. Both
// are deliberate routing decisions, so they must not feed the proxy-error
// statistics or the console's service alert.
func isPolicyRefusal(err error) bool {
	return stderrors.Is(err, router.ErrBlocked) || stderrors.Is(err, router.ErrSelfProxyTarget)
}

// recordDialFailure classifies one failed proxy dial. A policy refusal — a
// blocked target, or one that resolves into this client's own listener — is
// the proxy's intended answer: it is logged at debug level, kept out of the
// error counters and the console alert, and a refused self-target additionally
// feeds the dedicated refusal metric so the loop stays observable. A real dial
// failure stays an error so an outage remains visible.
func recordDialFailure(stats *admin.Stats, protocol, host string, err error, attrs ...any) {
	args := append([]any{"protocol", protocol, "error", err, "host", host}, attrs...)
	if !isPolicyRefusal(err) {
		slog.Error("dial proxy", args...)
		stats.RecordProxyError("dial", fmt.Sprintf("%s: %v", host, err))
		return
	}
	slog.Debug("dial refused", args...)
	if stderrors.Is(err, router.ErrSelfProxyTarget) {
		stats.RecordSelfRefusal(protocol)
	}
}

func upstreamDialAddr(addr, defaultPort string) (string, error) {
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if host == "" || port == "" {
			return "", fmt.Errorf("invalid remote address %q", addr)
		}
		return net.JoinHostPort(host, port), nil
	}

	if addr == "" {
		return "", fmt.Errorf("empty remote address")
	}
	if strings.HasPrefix(addr, "[") || strings.HasSuffix(addr, "]") {
		return "", fmt.Errorf("invalid remote address %q", addr)
	}
	if strings.Count(addr, ":") == 1 {
		return "", fmt.Errorf("missing or invalid port in %q", addr)
	}
	return net.JoinHostPort(addr, defaultPort), nil
}

func ServeHTTP(ctx context.Context, ln net.Listener, r *router.Router, stats *admin.Stats) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if shouldRetryAccept(ctx, "http", err, stats) {
				continue
			}
			return wrapAcceptErr(ctx, "http", err)
		}
		go handleHTTPConn(conn, r, stats)
	}
}

func ServeHTTPS(ctx context.Context, ln net.Listener, r *router.Router, stats *admin.Stats) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if shouldRetryAccept(ctx, "https", err, stats) {
				continue
			}
			return wrapAcceptErr(ctx, "https", err)
		}
		go handleHTTPSConn(conn, r, stats)
	}
}

func ServeSocks5(ctx context.Context, ln net.Listener, r *router.Router, stats *admin.Stats) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if shouldRetryAccept(ctx, "socks5", err, stats) {
				continue
			}
			return wrapAcceptErr(ctx, "socks5", err)
		}
		go handleSocks5Conn(conn, r, stats)
	}
}

func handleHTTPConn(conn net.Conn, r *router.Router, stats *admin.Stats) {
	start := time.Now()
	conn = stats.WrapConn(conn, "http")
	rereadConn := reread.New(conn)
	defer rereadConn.Close()

	_ = rereadConn.SetDeadline(time.Now().Add(proxyReadTimeout))
	br := bufio.NewReader(rereadConn)
	req, err := http.ReadRequest(br)
	if err != nil {
		// Malformed or aborted requests are client noise, not service
		// failures; error level here would drown real outages.
		slog.Debug("read http request", "error", err)
		return
	}
	_ = rereadConn.SetDeadline(time.Time{})

	stats.BindConn(conn, hostOnly(req.Host))
	defPort := uint16(80)
	if req.Method == http.MethodConnect {
		// CONNECT targets use the port from the request line, defaulting to 443.
		defPort = 443
	}
	host, port := splitHostPort(req.Host, defPort)
	rc, err := r.DialProxyOnly("tcp", host, port)
	if err != nil {
		// The path, not the URL: a query string can carry credentials.
		recordDialFailure(stats, "http", hostOnly(req.Host), err, "path", req.URL.Path)
		// Answer the refusal: a client that only sees the connection close cannot
		// tell a policy refusal (blocked target, this proxy's own listener) from
		// a broken proxy.
		writeHTTPProxyError(rereadConn.Stop(), err)
		return
	}
	defer rc.Close()

	if req.Method == http.MethodConnect {
		// Acknowledge CONNECT before tunneling raw bytes; the request head
		// must not be replayed to the target, which expects TLS data.
		rereadConn.Stop().Reset()
		// The bufio reader may already have pulled bytes past the request
		// head (a client that pipelines tunnel data without waiting for the
		// 200). Replay those before relaying, or the tunnel's first bytes
		// would be lost and the target would see a truncated TLS stream.
		if buffered := br.Buffered(); buffered > 0 {
			if _, err := io.CopyN(rc, br, int64(buffered)); err != nil {
				slog.Debug("flush pipelined connect bytes", "error", err, "host", host, "port", port)
				return
			}
		}
		if _, err := rereadConn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			slog.Debug("write connect response", "error", err, "host", host, "port", port)
			return
		}
	} else {
		rereadConn.Stop().Reread()
	}
	err = relay.Relay(rereadConn, rc)
	if err != nil {
		slog.Debug("serve http", "error", err, "host", req.Host, "spend", time.Since(start))
	}
}

func handleHTTPSConn(conn net.Conn, r *router.Router, stats *admin.Stats) {
	start := time.Now()
	conn = stats.WrapConn(conn, "https")
	rereadConn := reread.New(conn)
	defer rereadConn.Close()

	_ = rereadConn.SetDeadline(time.Now().Add(proxyReadTimeout))
	domain, err := peekTLSClientHelloServerName(rereadConn)
	if err != nil {
		slog.Debug("read tls client hello", "error", err)
		return
	}
	if domain == "" {
		slog.Debug("tls client hello missing server name")
		return
	}
	_ = rereadConn.SetDeadline(time.Time{})

	stats.BindConn(conn, domain)
	rc, err := r.DialProxyOnly("tcp", domain, 443)
	if err != nil {
		recordDialFailure(stats, "https", domain, err)
		return
	}
	defer rc.Close()

	rereadConn.Stop().Reread()
	err = relay.Relay(rereadConn, rc)
	if err != nil {
		slog.Debug("serve https", "error", err, "host", domain, "spend", time.Since(start))
	}
}

// replayConn serves bytes recorded before returning from a probe with a nil
// error, then reads through to the underlying connection. It does not use
// reread.Conn because reread returns its sticky error from the failed probe on
// replay, which would abort a relay after a mid-ClientHello sniff timeout.
type replayConn struct {
	net.Conn
	buf    []byte
	offset int
}

func (c *replayConn) Read(b []byte) (int, error) {
	if c.offset < len(c.buf) {
		n := copy(b, c.buf[c.offset:])
		c.offset += n
		if c.offset == len(c.buf) {
			c.buf = nil
			c.offset = 0
		}
		return n, nil
	}
	return c.Conn.Read(b)
}

// sniffTLSServerName extracts a non-IP TLS SNI within timeout. It always returns
// a replay connection holding every byte consumed during the probe, whether the
// probe succeeded, saw non-TLS data, or timed out partway through a record.
func sniffTLSServerName(conn net.Conn, timeout time.Duration) (string, net.Conn) {
	var recorded bytes.Buffer
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	domain, err := peekTLSClientHelloServerName(io.TeeReader(conn, &recorded))
	_ = conn.SetReadDeadline(time.Time{})

	replay := &replayConn{Conn: conn, buf: recorded.Bytes()}
	if err != nil || domain == "" || net.ParseIP(domain) != nil {
		return "", replay
	}
	return domain, replay
}

func peekTLSClientHelloServerName(conn io.Reader) (string, error) {
	clientHello, err := readTLSClientHello(conn)
	if err != nil {
		return "", err
	}

	hello := utls.UnmarshalClientHello(clientHello)
	if hello == nil {
		return "", fmt.Errorf("parse tls client hello")
	}
	return hello.ServerName, nil
}

func readTLSClientHello(conn io.Reader) ([]byte, error) {
	clientHello := make([]byte, 0, 1024)

	for {
		header := make([]byte, tlsRecordHeaderLen)
		if _, err := io.ReadFull(conn, header); err != nil {
			return nil, fmt.Errorf("read tls record header: %w", err)
		}
		if header[0] != tlsRecordTypeHandshake {
			return nil, fmt.Errorf("unexpected tls record type %d", header[0])
		}

		recordLen := int(header[3])<<8 | int(header[4])
		if recordLen <= 0 || recordLen > maxTLSPlaintextRecordLen {
			return nil, fmt.Errorf("invalid tls record length %d", recordLen)
		}

		recordBody := make([]byte, recordLen)
		if _, err := io.ReadFull(conn, recordBody); err != nil {
			return nil, fmt.Errorf("read tls record body: %w", err)
		}
		clientHello = append(clientHello, recordBody...)

		if len(clientHello) < 4 {
			continue
		}
		if clientHello[0] != tlsHandshakeTypeHello {
			return nil, fmt.Errorf("unexpected tls handshake type %d", clientHello[0])
		}

		helloLen := int(clientHello[1])<<16 | int(clientHello[2])<<8 | int(clientHello[3])
		if helloLen == 0 {
			return nil, fmt.Errorf("empty tls client hello")
		}
		if len(clientHello) < 4+helloLen {
			continue
		}

		return clientHello[:4+helloLen], nil
	}
}

func handleSocks5Conn(conn net.Conn, r *router.Router, stats *admin.Stats) {
	conn = stats.WrapConn(conn, "socks5")
	defer conn.Close()

	rereadConn := reread.New(conn)
	_ = rereadConn.SetDeadline(time.Now().Add(proxyReadTimeout))

	byte1 := make([]byte, 1)
	if n, err := rereadConn.Read(byte1); err != nil || n != 1 {
		slog.Debug("read first byte", "error", err)
		return
	}
	rereadConn.Reread()

	if byte1[0] == 5 {
		rereadConn.Stop()
		server := socks5.New()
		addr, err := server.ReadRequest(rereadConn)
		if err != nil {
			// Probes and clients that hang up mid-handshake are routine on a
			// listener that is reachable from the LAN and the tailnet.
			slog.Debug("read socks5 request", "error", err)
			return
		}
		// The handshake is complete: clear the deadline before dialing and
		// relaying. Keeping it through the handshake bounds slowloris
		// clients that stall mid-negotiation.
		_ = rereadConn.SetDeadline(time.Time{})

		host, port := addr.(*socks5.AddrHead).Addr()

		// Literal-IP CONNECTs on 443 can carry a locally poisoned DNS answer that
		// domain rules never match. Sniff SNI after RepSucceeded and dial the
		// domain when proxy rules claim it, so the exit resolves that name instead
		// of dialing the bad IP; other SNI (pinned IP, LAN, ECH public name) keep
		// the client's original target.
		if port == 443 && net.ParseIP(host) != nil {
			if err := r.Refusal(host, port); err != nil {
				recordDialFailure(stats, "socks5", host, err, "port", port)
				if replyErr := server.WriteReply(rereadConn, routeSocks5ReplyCode(err)); replyErr != nil {
					slog.Debug("write socks5 failure reply", "error", replyErr, "host", host, "port", port)
				}
				return
			}
			if err := server.WriteReply(rereadConn, socks5.RepSucceeded); err != nil {
				slog.Debug("write socks5 success reply", "error", err, "host", host, "port", port)
				return
			}

			sni, replay := sniffTLSServerName(conn, socks5SNISniffTimeout)
			dialHost := host
			if sni != "" && !r.DirectRule.Match(sni) && r.ProxyRule.Match(sni) {
				dialHost = sni
			}
			stats.BindConn(conn, dialHost)

			rc, err := r.DialSmart("tcp", dialHost, port)
			if err != nil {
				// RepSucceeded is already sent, so closing is the only signal.
				recordDialFailure(stats, "socks5", dialHost, err, "port", port)
				return
			}
			defer func() { _ = rc.Close() }()

			_ = relay.Relay(replay, rc)
			return
		}

		stats.BindConn(conn, host)
		rc, err := r.DialSmart("tcp", host, port)
		if err != nil {
			recordDialFailure(stats, "socks5", host, err, "port", port)
			if replyErr := server.WriteReply(rereadConn, routeSocks5ReplyCode(err)); replyErr != nil {
				slog.Debug("write socks5 failure reply", "error", replyErr, "host", host, "port", port)
			}
			return
		}
		defer rc.Close()

		if err := server.WriteReply(rereadConn, socks5.RepSucceeded); err != nil {
			slog.Debug("write socks5 success reply", "error", err, "host", host, "port", port)
			return
		}
		_ = relay.Relay(rereadConn, rc)
		return
	}

	br := bufio.NewReader(rereadConn)
	req, err := http.ReadRequest(br)
	if err != nil {
		slog.Debug("read http request", "error", err)
		return
	}
	// Handshake complete; clear the deadline before dialing.
	_ = rereadConn.SetDeadline(time.Time{})

	host, port, err := router.ParseHostPort(req.Host, req.URL)
	if err != nil {
		rereadConn.Stop().Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
		return
	}

	stats.BindConn(conn, host)
	rc, err := r.DialSmart("tcp", host, port)
	if err != nil {
		recordDialFailure(stats, "socks5", host, err, "port", port)
		writeHTTPProxyError(rereadConn.Stop(), err)
		return
	}
	defer rc.Close()

	if req.Method == http.MethodConnect {
		rereadConn.Stop().Reset()
		// Replay bytes the bufio reader already pulled past the request
		// head (pipelined tunnel data) before relaying raw bytes.
		if buffered := br.Buffered(); buffered > 0 {
			if _, err := io.CopyN(rc, br, int64(buffered)); err != nil {
				slog.Debug("flush pipelined connect bytes", "error", err, "host", host, "port", port)
				return
			}
		}
		if _, err := rereadConn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			slog.Debug("write connect response", "error", err, "host", host, "port", port)
			return
		}
	} else {
		rereadConn.Stop().Reread()
	}

	if err := relay.Relay(rereadConn, rc); err != nil {
		slog.Debug("serve proxy request", "error", err, "host", host, "port", port, "method", req.Method)
	}
}

func shouldRetryAccept(ctx context.Context, protocol string, err error, stats *admin.Stats) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if ne, ok := err.(net.Error); ok && ne.Temporary() {
		slog.Warn("temporary accept failed", "protocol", protocol, "error", err)
		if stats != nil {
			stats.RecordProxyError("accept", fmt.Sprintf("%s listener: %v", protocol, err))
		}
		time.Sleep(200 * time.Millisecond)
		return true
	}
	return false
}

func wrapAcceptErr(ctx context.Context, protocol string, err error) error {
	if err == nil || ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("accept %s connection: %w", protocol, err)
}

func writeHTTPProxyError(conn net.Conn, err error) {
	status := "502 Bad Gateway"
	if isPolicyRefusal(err) {
		// A refused request: blocked by a rule, or aimed at a name this proxy
		// itself serves, which cannot be forwarded without re-entering it.
		status = "403 Forbidden"
	}
	if _, writeErr := conn.Write([]byte("HTTP/1.1 " + status + "\r\n\r\n")); writeErr != nil {
		slog.Debug("write http proxy error", "error", writeErr, "status", status)
	}
}

func routeSocks5ReplyCode(err error) byte {
	if isPolicyRefusal(err) {
		return socks5.RepConnectionNotAllowed
	}
	return socks5.RepGeneralFailure
}
