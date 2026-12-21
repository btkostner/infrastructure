package notifications

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var ErrCallback = errors.New("notification callback is not allowed")
var blockedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"), netip.MustParsePrefix("::1/128"), netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("100::/64"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("ff00::/8"),
}

type resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}
type dialer interface {
	DialContext(context.Context, string, string) (net.Conn, error)
}
type Relay struct {
	Origins         map[string]struct{}
	Resolver        resolver
	Dialer          dialer
	Timeout         time.Duration
	TLSClientConfig *tls.Config
}

func (r *Relay) validate(raw string) (*url.URL, error) {
	if len(raw) > 4096 {
		return nil, ErrCallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.Host == "" || u.String() != raw {
		return nil, ErrCallback
	}
	origin := u.Scheme + "://" + u.Host
	if _, ok := r.Origins[origin]; !ok || strings.ToLower(u.Host) != u.Host {
		return nil, ErrCallback
	}
	if u.Path == "/" || strings.Contains(u.Path, "\\") || strings.Contains(u.Path, "%") {
		return nil, ErrCallback
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 4 || (parts[1] != "v1" && parts[1] != "v2") || parts[2] != "notify" || parts[3] == "" {
		return nil, ErrCallback
	}
	for _, c := range parts[3] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return nil, ErrCallback
		}
	}
	return u, nil
}
func blockedIP(ip netip.Addr) bool {
	if ip.Is4In6() {
		ip = ip.Unmap()
	}
	if !ip.IsGlobalUnicast() {
		return true
	}
	for _, network := range blockedNetworks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
func (r *Relay) addresses(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if blockedIP(ip) {
			return nil, ErrCallback
		}
		return []netip.Addr{ip}, nil
	}
	res := r.Resolver
	if res == nil {
		res = net.DefaultResolver
	}
	ips, err := res.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, ErrCallback
	}
	for _, ip := range ips {
		if blockedIP(ip) {
			return nil, ErrCallback
		}
	}
	return ips, nil
}
func (r *Relay) Post(ctx context.Context, raw string, body []byte) (int, error) {
	u, err := r.validate(raw)
	if err != nil {
		return 0, err
	}
	if len(body) > 8192 {
		return 0, errors.New("notification relay body too large")
	}
	timeout := r.Timeout
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ips, err := r.addresses(ctx, u.Hostname())
	if err != nil {
		return 0, err
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	transport := &http.Transport{Proxy: nil, ForceAttemptHTTP2: false, TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: timeout, DisableKeepAlives: true, TLSClientConfig: r.TLSClientConfig}
	dialer := r.Dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 3 * time.Second}
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, requestedPort, err := net.SplitHostPort(address)
		if err != nil || requestedPort != port || host != u.Hostname() {
			return nil, ErrCallback
		}
		var last error
		for _, ip := range ips {
			conn, e := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
			if e == nil {
				return conn, nil
			}
			last = e
		}
		return nil, last
	}
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, raw, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, fmt.Errorf("notification relay redirect refused")
	}
	return resp.StatusCode, nil
}
