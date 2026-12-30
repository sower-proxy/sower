package router

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maypok86/otter/v2"
	geoip2 "github.com/oschwald/geoip2-golang"
	"github.com/sower-proxy/conns/relay"
	"github.com/sower-proxy/deferlog/v2"
	"github.com/sower-proxy/sower/pkg/dhcp"
	"github.com/sower-proxy/sower/pkg/suffixtree"
)

type (
	ProxyDialFn func(network, host string, port uint16) (net.Conn, error)
	Router      struct {
		BlockRule  *RuleSet
		DirectRule *RuleSet
		ProxyRule  *RuleSet
		ProxyDial  ProxyDialFn

		routeObserver    RouteObserver
		ruleHitObserver  RuleHitObserver
		ruleMissObserver RuleMissObserver
		accessCache      *accessProbeCache

		// selfProxy holds the listener addresses this client forwards proxy
		// traffic on: a proxy dial that resolves to one of them is refused
		// instead of re-entering this proxy (see selfproxy.go).
		selfProxy       atomic.Pointer[selfProxyGuard]
		selfProxyCache  *otter.Cache[string, []net.IP]
		selfProxyLookup func(domain string) ([]net.IP, error)

		dns struct {
			upstreamDNS  string
			fallbackDNS  string
			serveIPs     []net.IP
			getDNSServer func() ([]string, error)

			sync.Mutex
			upstreamAddrs     []string
			upstreamIndex     int
			refreshAt         time.Time
			refreshInFlight   bool
			refreshGeneration uint64
			lastRefreshErr    error
			retryAt           time.Time
			probeInFlight     bool
			// generation invalidates in-flight refreshes after SetDNS: a refresh
			// started under the previous upstream config is discarded on finish.
			generation uint64
		}

		country struct {
			sync.RWMutex
			*geoip2.Reader
			cidrs []*net.IPNet
		}
	}
)

var ErrBlocked = errors.New("route blocked")

// RouteCategory identifies a connection routing decision.
type RouteCategory string

const (
	RouteBlock  RouteCategory = "block"
	RouteDirect RouteCategory = "direct"
	RouteProxy  RouteCategory = "proxy"
)

// RouteObserver receives every connection routing decision, exactly once per
// connection: block/direct decisions in DialSmart, proxy decisions in
// DialProxyOnly (which also covers the HTTP/HTTPS proxy paths).
type RouteObserver func(category RouteCategory, domain string)

// SetRouteObserver installs the routing-decision observer, or clears it with
// a nil argument.
func (r *Router) SetRouteObserver(fn RouteObserver) {
	r.routeObserver = fn
}

// RuleHitObserver receives every rule-based routing decision — a domain
// matched by a block, direct, or proxy rule — exactly once per connection.
// Detection-based and fallback decisions are not reported: they are not
// attributable to a rule.
type RuleHitObserver func(category RouteCategory, domain string)

// SetRuleHitObserver installs the rule-hit observer, or clears it with a nil
// argument.
func (r *Router) SetRuleHitObserver(fn RuleHitObserver) {
	r.ruleHitObserver = fn
}

// RuleMissObserver receives every routing decision that matched no block,
// direct, or proxy rule — detection-based direct and fallback proxy — once
// per connection. Rule-hit decisions are not reported here.
type RuleMissObserver func(domain string)

// SetRuleMissObserver installs the rule-miss observer, or clears it with a
// nil argument.
func (r *Router) SetRuleMissObserver(fn RuleMissObserver) {
	r.ruleMissObserver = fn
}

func (r *Router) observe(category RouteCategory, domain string) {
	if r.routeObserver != nil {
		r.routeObserver(category, domain)
	}
}

func (r *Router) observeRuleHit(category RouteCategory, domain string) {
	if r.ruleHitObserver != nil {
		r.ruleHitObserver(category, domain)
	}
}

func (r *Router) observeRuleMiss(domain string) {
	if r.ruleMissObserver != nil {
		r.ruleMissObserver(domain)
	}
}

func NewRouter(serveIPs []string, upstreamDNS, fallbackDNS, mmdbFile string, proxyDial ProxyDialFn) (*Router, error) {
	r := Router{
		BlockRule:   NewRuleSet(),
		DirectRule:  NewRuleSet(),
		ProxyRule:   NewRuleSet(),
		ProxyDial:   proxyDial,
		accessCache: newAccessCache(accessCacheTTL, httpPing),
		selfProxyCache: otter.Must(&otter.Options[string, []net.IP]{
			MaximumSize:      selfProxyCacheMaxNames,
			ExpiryCalculator: otter.ExpiryWriting[string, []net.IP](selfProxyLookupTTL),
		}),
	}
	// The guard resolves through the configured upstream resolvers, not the
	// system resolver: a deployed client answers its own DNS for every proxied
	// domain by design, so a system-resolver answer says nothing (selfproxy.go).
	r.selfProxyLookup = r.lookupUpstreamIPs

	r.dns.upstreamDNS = upstreamDNS
	r.dns.fallbackDNS = fallbackDNS
	r.dns.getDNSServer = dhcp.GetDNSServer
	for _, serveIP := range serveIPs {
		if ip := net.ParseIP(serveIP); ip != nil {
			r.dns.serveIPs = append(r.dns.serveIPs, ip)
		}
	}

	mmdbFile = strings.TrimSpace(mmdbFile)
	if mmdbFile != "" {
		var err error
		r.country.Reader, err = geoip2.Open(mmdbFile)
		if err != nil {
			return nil, fmt.Errorf("open geoip2 db %q: %w", mmdbFile, err)
		}
	}

	return &r, nil
}

func (r *Router) Close() error {
	r.country.Lock()
	defer r.country.Unlock()

	if r.country.Reader == nil {
		return nil
	}
	err := r.country.Reader.Close()
	r.country.Reader = nil
	return err
}

func (r *Router) AddCountryCIDRs(cidrs ...string) error {
	parsed := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		_, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			return fmt.Errorf("parse country CIDR %q: %w", cidr, err)
		}
		parsed = append(parsed, ipnet)
	}
	r.country.cidrs = append(r.country.cidrs, parsed...)
	r.country.cidrs = suffixtree.GCSlice(r.country.cidrs)
	return nil
}

func (r *Router) RouteHandle(conn net.Conn, domain string, port uint16) (err error) {
	start := time.Now()
	defer func() {
		deferlog.DebugWarn(err, "route handle", "domain", domain, "port", port, "took", time.Since(start))
	}()

	rc, err := r.DialSmart("tcp", domain, port)
	if err != nil {
		return err
	}
	defer rc.Close()

	if err := relay.Relay(conn, rc); err != nil {
		return fmt.Errorf("relay %s:%d: %w", domain, port, err)
	}
	return nil
}

func (r *Router) Dial(network, domain string, port uint16) (net.Conn, error) {
	return r.DialSmart(network, domain, port)
}

func (r *Router) DialSmart(network, domain string, port uint16) (net.Conn, error) {
	ctx := context.Background()

	// 1. rule_based( block > direct > proxy )
	// 2. detect_based( CN IP || access site )
	// 3. fallback( proxy )
	switch {
	case r.BlockRule.Match(domain):
		r.observe(RouteBlock, domain)
		r.observeRuleHit(RouteBlock, domain)
		return nil, ErrBlocked
	case r.DirectRule.Match(domain):
		r.observe(RouteDirect, domain)
		r.observeRuleHit(RouteDirect, domain)
		return r.directDial(ctx, network, domain, port)
	case r.ProxyRule.Match(domain):
		r.observeRuleHit(RouteProxy, domain)
		return r.DialProxyOnly(network, domain, port)
	case r.localSite(ctx, domain), r.isAccess(domain, port):
		r.observe(RouteDirect, domain)
		r.observeRuleMiss(domain)
		return r.directDial(ctx, network, domain, port)
	default:
		r.observeRuleMiss(domain)
		return r.DialProxyOnly(network, domain, port)
	}
}

// Refusal reports the block-rule or self-listener refusal for target without
// dialing, for listeners that must acknowledge a protocol handshake before
// replacing a literal IP with its sniffed SNI. Block-rule matches record their
// block observations here because the caller returns without entering DialSmart.
func (r *Router) Refusal(target string, port uint16) error {
	if r.BlockRule.Match(target) {
		r.observe(RouteBlock, target)
		r.observeRuleHit(RouteBlock, target)
		return ErrBlocked
	}
	if ip, self := r.selfTarget(target, port); self {
		return selfProxyError(target, port, ip)
	}
	return nil
}

func (r *Router) DialProxyOnly(network, domain string, port uint16) (net.Conn, error) {
	if r.ProxyDial == nil {
		return nil, fmt.Errorf("proxy dialer unavailable")
	}
	// A target that resolves to a listener this client forwards on would be
	// forwarded again, forever: the tunnel is one of the two dial exits.
	if ip, self := r.selfTarget(domain, port); self {
		return nil, selfProxyError(domain, port, ip)
	}
	r.observe(RouteProxy, domain)
	start := time.Now()
	rc, err := r.ProxyDial(network, domain, port)
	if err != nil {
		return nil, fmt.Errorf("proxy dial %s:%d, spend (%s): %w", domain, port, time.Since(start), err)
	}
	return rc, nil
}

// directDial is the other way into this client's own listeners: a rule or an
// access probe can classify a name that points at one of them as direct, and
// that connection re-enters the proxy just the same — locally, since no tunnel
// is involved. Both dial exits are therefore guarded, not just the tunnel.
func (r *Router) directDial(ctx context.Context, network, domain string, port uint16) (net.Conn, error) {
	if ip, self := r.selfTarget(domain, port); self {
		return nil, selfProxyError(domain, port, ip)
	}

	addr := net.JoinHostPort(domain, strconv.FormatUint(uint64(port), 10))
	start := time.Now()
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("direct dial %s, spend (%s): %w", addr, time.Since(start), err)
	}
	return conn, nil
}
