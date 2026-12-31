package utils

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var blockedHTTPNetworks = func() []netip.Prefix {
	blocks := []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
		"2002::/16", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
	}
	prefixes := make([]netip.Prefix, 0, len(blocks))
	for _, block := range blocks {
		prefixes = append(prefixes, netip.MustParsePrefix(block))
	}
	return prefixes
}()

func isPublicHTTPAddress(ip net.IP) bool {
	addr, err := netip.ParseAddr(ip.String())
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedHTTPNetworks {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func publicHTTPAddresses(ctx context.Context, address string) ([]string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		ips = []net.IP{net.ParseIP(addr.String())}
	} else {
		ips, err = net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("remote host cannot be resolved")
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("remote host cannot be resolved")
	}
	for _, ip := range ips {
		if !isPublicHTTPAddress(ip) {
			return nil, fmt.Errorf("remote host resolves to a non-public address")
		}
	}
	addresses := make([]string, 0, len(ips))
	for _, ip := range ips {
		addresses = append(addresses, net.JoinHostPort(ip.String(), port))
	}
	return addresses, nil
}

func publicHTTPDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	addresses, err := publicHTTPAddresses(ctx, address)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, target := range addresses {
		conn, dialErr := dialer.DialContext(ctx, network, target)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

// ParseUpstreamProxy validates an optional outbound HTTP CONNECT or SOCKS5 proxy.
func ParseUpstreamProxy(raw string) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Hostname() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("proxy URL must use HTTP, HTTPS, or SOCKS5")
	}
	if strings.HasPrefix(u.Scheme, "socks5") && u.Port() == "" {
		return nil, fmt.Errorf("SOCKS5 proxy URL must include a port")
	}
	return u, nil
}

type bufferedProxyConn struct {
	net.Conn
	reader *bufio.Reader
}

var errUpstreamProxyAuthentication = errors.New("upstream proxy authentication failed")

var upstreamProxyFallbackDNSServers = []string{"1.1.1.1:53", "8.8.8.8:53"}

const proxyHostSystemDNSTimeout = time.Second
const proxyHostFallbackDNSTimeout = time.Second

var upstreamProxyState = struct {
	sync.RWMutex
	raw string
}{}

func SetUpstreamProxy(raw string) error {
	if _, err := ParseUpstreamProxy(raw); err != nil {
		return err
	}
	upstreamProxyState.Lock()
	upstreamProxyState.raw = strings.TrimSpace(raw)
	upstreamProxyState.Unlock()
	return nil
}

const upstreamProxyTestURL = "https://api.ipify.org/"

// TestUpstreamProxy verifies a candidate directly without changing the active
// proxy and without falling back to a direct connection.
func TestUpstreamProxy(ctx context.Context, raw string) (string, time.Duration, error) {
	started := time.Now()
	proxy, err := ParseUpstreamProxy(raw)
	if err != nil || proxy == nil {
		return "", time.Since(started), fmt.Errorf("invalid proxy URL")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamProxyTestURL, nil)
	if err != nil {
		return "", time.Since(started), fmt.Errorf("create test request failed")
	}
	proxyTunnelEstablished := atomic.Bool{}
	transport := &http.Transport{
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "api.ipify.org:443" {
			return nil, fmt.Errorf("unexpected proxy test destination")
		}
		var conn net.Conn
		var dialErr error
		if strings.HasPrefix(proxy.Scheme, "socks5") {
			conn, dialErr = dialPublicSOCKS5(ctx, network, []string{address}, proxy)
		} else {
			conn, dialErr = dialHTTPConnectProxyForTest(ctx, network, address, proxy)
		}
		if dialErr == nil {
			proxyTunnelEstablished.Store(true)
			return conn, nil
		}
		return nil, dialErr
	}
	client := &http.Client{Transport: transport, Timeout: time.Until(deadlineOr(ctx, time.Now().Add(10*time.Second)))}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		if !proxyTunnelEstablished.Load() {
			return "", time.Since(started), fmt.Errorf("proxy tunnel setup failed: %w", err)
		}
		return "", time.Since(started), fmt.Errorf("proxy tunnel established but the test request failed: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 65))
	if err != nil {
		return "", time.Since(started), fmt.Errorf("read proxy test target response failed: %w", err)
	}
	if len(body) > 64 {
		return "", time.Since(started), fmt.Errorf("proxy test target returned an invalid IP response")
	}
	ip, err := parseProxyTestIP(body)
	if err != nil {
		return "", time.Since(started), fmt.Errorf("proxy test target returned an invalid IP response")
	}
	return ip, time.Since(started), nil
}

func parseProxyTestIP(body []byte) (string, error) {
	ip := net.ParseIP(strings.TrimSpace(string(body)))
	if ip == nil {
		return "", fmt.Errorf("invalid IP address")
	}
	return ip.String(), nil
}

func deadlineOr(ctx context.Context, fallback time.Time) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return fallback
}

func (c *bufferedProxyConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// Proxy destinations are locally resolved and validated before connecting.
// SOCKS5h still uses proxy-side DNS in the standalone proxy connectivity test,
// while application requests pin a validated public IP to preserve the
// public-destination restriction.
func dialPublicHTTPProxy(ctx context.Context, network, address string, proxy *url.URL) (net.Conn, error) {
	targets, err := publicHTTPAddresses(ctx, address)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(proxy.Scheme, "socks5") {
		return dialPublicSOCKS5(ctx, network, targets, proxy)
	}
	var lastErr error
	for _, target := range targets {
		conn, dialErr := dialHTTPConnectProxyForTest(ctx, network, target, proxy)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func dialHTTPConnectProxy(ctx context.Context, network, target string, proxy *url.URL) (net.Conn, error) {
	return dialHTTPConnectProxyWithTLSConfig(ctx, network, target, proxy, nil)
}

func dialHTTPConnectProxyWithTLSConfig(ctx context.Context, network, target string, proxy *url.URL, proxyTLSConfig *tls.Config) (net.Conn, error) {
	proxyAddress := proxy.Host
	if proxy.Port() == "" {
		port := "80"
		if proxy.Scheme == "https" {
			port = "443"
		}
		proxyAddress = net.JoinHostPort(proxy.Hostname(), port)
	}
	conn, err := dialProxyEndpoint(ctx, network, proxyAddress)
	if err != nil {
		return nil, fmt.Errorf("upstream proxy connection failed: %w", err)
	}
	if proxy.Scheme == "https" {
		tlsConfig := &tls.Config{ServerName: proxy.Hostname(), MinVersion: tls.VersionTLS12}
		if proxyTLSConfig != nil {
			tlsConfig = proxyTLSConfig.Clone()
			tlsConfig.ServerName = proxy.Hostname()
			if tlsConfig.MinVersion < tls.VersionTLS12 {
				tlsConfig.MinVersion = tls.VersionTLS12
			}
		}
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("upstream proxy TLS failed: %w", err)
		}
		conn = tlsConn
	}
	// Bound the CONNECT exchange and interrupt it when the request is canceled.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	deadline := time.Now().Add(10 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	request := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: http.Header{"Proxy-Connection": []string{"Keep-Alive"}}}
	if proxy.User != nil {
		password, _ := proxy.User.Password()
		auth := base64.StdEncoding.EncodeToString([]byte(proxy.User.Username() + ":" + password))
		request.Header.Set("Proxy-Authorization", "Basic "+auth)
	}
	err = request.Write(conn)
	reader := bufio.NewReader(conn)
	var response *http.Response
	if err == nil {
		response, err = http.ReadResponse(reader, request)
	}
	stopped := stop()
	if err == nil && response.StatusCode == http.StatusOK && stopped {
		_ = conn.SetDeadline(time.Time{})
		return &bufferedProxyConn{Conn: conn, reader: reader}, nil
	}
	conn.Close()
	if err != nil {
		return nil, fmt.Errorf("upstream proxy CONNECT failed: %w", err)
	}
	if response.StatusCode == http.StatusProxyAuthRequired {
		return nil, errUpstreamProxyAuthentication
	}
	if detail := safeProxyDiagnostic(response.Header.Get("X-Squid-Error")); detail != "" {
		return nil, fmt.Errorf("upstream proxy CONNECT returned HTTP %d: %s", response.StatusCode, detail)
	}
	return nil, fmt.Errorf("upstream proxy CONNECT returned HTTP %d", response.StatusCode)

}

// When credentials are configured, send them on the initial CONNECT request.
// Scheme-less auto-detection is handled before this code by the settings UI.
func safeProxyDiagnostic(value string) string {
	value = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(value))
	if len(value) > 160 {
		value = value[:160]
	}
	return value
}

func dialHTTPConnectProxyForTest(ctx context.Context, network, target string, proxy *url.URL) (net.Conn, error) {
	return dialHTTPConnectProxyForTestWithTLSConfig(ctx, network, target, proxy, nil)
}

func dialHTTPConnectProxyForTestWithTLSConfig(ctx context.Context, network, target string, proxy *url.URL, proxyTLSConfig *tls.Config) (net.Conn, error) {
	return dialHTTPConnectProxyWithTLSConfig(ctx, network, target, proxy, proxyTLSConfig)
}

func dialPublicSOCKS5(ctx context.Context, network string, targets []string, proxy *url.URL) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("SOCKS5 proxy supports TCP connections only")
	}
	conn, err := dialProxyEndpoint(ctx, "tcp", proxy.Host)
	if err != nil {
		return nil, fmt.Errorf("SOCKS5 proxy connection failed: %w", err)
	}
	failed := true
	defer func() {
		if failed {
			_ = conn.Close()
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	reader := bufio.NewReader(conn)
	methods := []byte{0}
	if proxy.User != nil {
		password, _ := proxy.User.Password()
		if len(proxy.User.Username()) > 255 || len(password) > 255 {
			return nil, fmt.Errorf("SOCKS5 credentials exceed protocol limits")
		}
		methods = []byte{2}
	}
	if _, err := conn.Write(append([]byte{5, byte(len(methods))}, methods...)); err != nil {
		return nil, err
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(reader, greeting); err != nil {
		return nil, fmt.Errorf("SOCKS5 proxy authentication negotiation failed: %w", err)
	}
	if greeting[0] != 5 || greeting[1] == 0xff {
		return nil, errUpstreamProxyAuthentication
	}
	if proxy.User != nil {
		if greeting[1] != 2 {
			return nil, errUpstreamProxyAuthentication
		}
		password, _ := proxy.User.Password()
		auth := append([]byte{1, byte(len(proxy.User.Username()))}, []byte(proxy.User.Username())...)
		auth = append(auth, byte(len(password)))
		auth = append(auth, []byte(password)...)
		if _, err := conn.Write(auth); err != nil {
			return nil, err
		}
		result := make([]byte, 2)
		if _, err := io.ReadFull(reader, result); err != nil {
			return nil, fmt.Errorf("SOCKS5 authentication response failed: %w", err)
		}
		if result[0] != 1 || result[1] != 0 {
			return nil, errUpstreamProxyAuthentication
		}
	} else if greeting[1] != 0 {
		return nil, errUpstreamProxyAuthentication
	}
	var lastErr error
	for _, target := range targets {
		host, port, splitErr := net.SplitHostPort(target)
		if splitErr != nil {
			return nil, splitErr
		}
		ip := net.ParseIP(host)
		portNumber, _ := net.LookupPort("tcp", port)
		request := []byte{5, 1, 0}
		if ipv4 := ip.To4(); ipv4 != nil {
			request = append(request, 1)
			request = append(request, ipv4...)
		} else if ipv6 := ip.To16(); ipv6 != nil {
			request = append(request, 4)
			request = append(request, ipv6...)
		} else if len(host) <= 255 {
			// SOCKS5 can carry a domain name in the request. Keep destination
			// resolution on the proxy so the client does not need target DNS.
			request = append(request, 3, byte(len(host)))
			request = append(request, []byte(host)...)
		} else {
			return nil, fmt.Errorf("SOCKS5 target is not a valid IP address")
		}
		request = append(request, byte(portNumber>>8), byte(portNumber))
		if _, err := conn.Write(request); err != nil {
			return nil, err
		}
		reply := make([]byte, 4)
		if _, err := io.ReadFull(reader, reply); err != nil {
			return nil, err
		}
		if reply[0] != 5 || reply[1] != 0 {
			lastErr = fmt.Errorf("SOCKS5 proxy connection failed with status %d", reply[1])
			return nil, lastErr
		}
		var addressLength int
		switch reply[3] {
		case 1:
			addressLength = 4
		case 4:
			addressLength = 16
		case 3:
			length, err := reader.ReadByte()
			if err != nil {
				return nil, err
			}
			addressLength = int(length)
		default:
			return nil, fmt.Errorf("SOCKS5 proxy returned an invalid address")
		}
		if _, err := io.CopyN(io.Discard, reader, int64(addressLength+2)); err != nil {
			return nil, err
		}
		_ = conn.SetDeadline(time.Time{})
		failed = false
		return &bufferedProxyConn{Conn: conn, reader: reader}, nil
	}
	return nil, lastErr
}

func dialProxyEndpoint(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	host, port, splitErr := net.SplitHostPort(address)
	if splitErr != nil {
		return nil, splitErr
	}
	if ip := net.ParseIP(host); ip != nil {
		return dialer.DialContext(ctx, network, address)
	}
	ips, lookupErr := lookupProxyHostWithSystemFallback(ctx, host, lookupProxyHostWithSystemDNS, lookupProxyHostAtServer)
	if lookupErr != nil {
		return nil, fmt.Errorf("proxy host DNS lookup failed using system DNS and fallback DNS: %w", lookupErr)
	}
	var lastErr error
	for _, ip := range ips {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("proxy host DNS lookup returned no addresses")
}

func lookupProxyHostWithSystemFallback(
	ctx context.Context,
	host string,
	systemLookup func(context.Context, string) ([]net.IP, error),
	fallbackLookup func(context.Context, string, string) ([]net.IP, error),
) ([]net.IP, error) {
	systemCtx, cancel := context.WithTimeout(ctx, proxyHostSystemDNSTimeout)
	ips, err := systemLookup(systemCtx, host)
	cancel()
	if err == nil && len(ips) > 0 {
		return ips, nil
	}
	return lookupProxyHostWithFallback(ctx, host, fallbackLookup)
}

func lookupProxyHostWithSystemDNS(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

func lookupProxyHostWithFallback(ctx context.Context, host string, lookup func(context.Context, string, string) ([]net.IP, error)) ([]net.IP, error) {
	var lastErr error
	for _, server := range upstreamProxyFallbackDNSServers {
		lookupCtx, cancel := context.WithTimeout(ctx, proxyHostFallbackDNSTimeout)
		ips, err := lookup(lookupCtx, host, server)
		cancel()
		if err == nil && len(ips) > 0 {
			return ips, nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("no IP addresses returned")
		}
	}
	return nil, lastErr
}

func lookupProxyHostAtServer(ctx context.Context, host, server string) ([]net.IP, error) {
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialer := &net.Dialer{Timeout: proxyHostFallbackDNSTimeout}
			return dialer.DialContext(ctx, network, server)
		},
	}
	return resolver.LookupIP(ctx, "ip", host)
}

func upstreamHTTPDialContext() (func(context.Context, string, string) (net.Conn, error), bool, error) {
	upstreamProxyState.RLock()
	raw := upstreamProxyState.raw
	upstreamProxyState.RUnlock()
	proxy, err := ParseUpstreamProxy(raw)
	if err != nil {
		return nil, false, err
	}
	if proxy == nil {
		return publicHTTPDialContext, false, nil
	}
	proxyDial := func(ctx context.Context, network, address string) (net.Conn, error) {
		proxyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return dialPublicHTTPProxy(proxyCtx, network, address, proxy)
	}
	return proxyDial, true, nil
}

type proxyFallbackRoundTripper struct {
	proxy  http.RoundTripper
	direct http.RoundTripper
}

func (t proxyFallbackRoundTripper) CloseIdleConnections() {
	if transport, ok := t.proxy.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}
	if transport, ok := t.direct.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}
}

func (t proxyFallbackRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var headersWritten atomic.Bool
	trace := &httptrace.ClientTrace{WroteHeaders: func() { headersWritten.Store(true) }}
	proxyReq := req.Clone(httptrace.WithClientTrace(req.Context(), trace))
	response, err := t.proxy.RoundTrip(proxyReq)
	safeMethod := req.Method == http.MethodGet || req.Method == http.MethodHead || req.Method == http.MethodOptions
	if err == nil || (headersWritten.Load() && !safeMethod) || errors.Is(err, errUpstreamProxyAuthentication) {
		return response, err
	}

	// Retry only when the proxy path failed before request headers were sent.
	// This avoids resubmitting panel mutations after a request might have arrived.
	directReq := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return nil, err
		}
		body, bodyErr := req.GetBody()
		if bodyErr != nil {
			return nil, err
		}
		directReq.Body = body
	}
	return t.direct.RoundTrip(directReq)
}

func fetchPublicHTTPResponse(client *http.Client, rawURL string, maxBytes int64) ([]byte, http.Header, bool, error) {
	resp, err := client.Get(rawURL)
	if err != nil {
		return nil, nil, false, fmt.Errorf("fetch remote URL failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, nil, false, fmt.Errorf("remote URL returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, nil, true, fmt.Errorf("read remote response failed")
	}
	if int64(len(body)) > maxBytes {
		return nil, nil, false, fmt.Errorf("remote response exceeds size limit")
	}
	return body, resp.Header.Clone(), false, nil
}

func fetchPublicHTTPWithFallback(client, directClient *http.Client, rawURL string, maxBytes int64) ([]byte, http.Header, error) {
	body, headers, retryReadFailure, err := fetchPublicHTTPResponse(client, rawURL, maxBytes)
	if err != nil && retryReadFailure && directClient != nil {
		return fetchPublicHTTPResponseWithoutRetry(directClient, rawURL, maxBytes)
	}
	return body, headers, err
}

func fetchPublicHTTPResponseWithoutRetry(client *http.Client, rawURL string, maxBytes int64) ([]byte, http.Header, error) {
	body, headers, _, err := fetchPublicHTTPResponse(client, rawURL, maxBytes)
	return body, headers, err
}

func validatePublicHTTPURL(u *url.URL) error {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("remote URL must use HTTP or HTTPS without credentials")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if strings.Contains(host, "%") {
		return fmt.Errorf("scoped IP addresses are not allowed")
	}
	if addr, err := netip.ParseAddr(host); err == nil && !isPublicHTTPAddress(net.ParseIP(addr.String())) {
		return fmt.Errorf("remote URL points to a non-public address")
	}
	return nil
}

// FetchPublicHTTP retrieves a bounded HTTP response from public IP addresses only.
// It resolves and validates each destination at dial time, including redirects.
func ValidatePublicHTTPURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid remote URL")
	}
	return validatePublicHTTPURL(u)
}

func FetchPublicHTTP(rawURL string, maxBytes int64) ([]byte, error) {
	body, _, err := FetchPublicHTTPWithHeaders(rawURL, maxBytes)
	return body, err
}

func FetchPublicHTTPWithHeaders(rawURL string, maxBytes int64) ([]byte, http.Header, error) {
	if maxBytes <= 0 || maxBytes == int64(^uint64(0)>>1) {
		return nil, nil, fmt.Errorf("response size limit must be positive")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid remote URL")
	}
	if err := validatePublicHTTPURL(u); err != nil {
		return nil, nil, err
	}
	dial, hasProxy, err := upstreamHTTPDialContext()
	if err != nil {
		return nil, nil, err
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dial,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	var roundTripper http.RoundTripper = transport
	var directClient *http.Client
	if hasProxy {
		directTransport := &http.Transport{DialContext: publicHTTPDialContext, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 10 * time.Second}
		roundTripper = proxyFallbackRoundTripper{proxy: transport, direct: directTransport}
		directClient = &http.Client{
			Timeout:   15 * time.Second,
			Transport: directTransport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return fmt.Errorf("too many redirects")
				}
				return validatePublicHTTPURL(req.URL)
			},
		}
	}
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: roundTripper,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			return validatePublicHTTPURL(req.URL)
		},
	}
	defer client.CloseIdleConnections()
	return fetchPublicHTTPWithFallback(client, directClient, u.String(), maxBytes)
}

func DoPublicPanelRequest(req *http.Request) (*http.Response, error) {
	if err := validatePublicHTTPURL(req.URL); err != nil {
		return nil, err
	}
	if req.URL.Scheme != "https" {
		return nil, fmt.Errorf("panel requests require HTTPS")
	}
	dial, hasProxy, err := upstreamHTTPDialContext()
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialContext:           dial,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	}
	var roundTripper http.RoundTripper = transport
	if hasProxy {
		directTransport := &http.Transport{DialContext: publicHTTPDialContext, DisableKeepAlives: true, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 5 * time.Second}
		roundTripper = proxyFallbackRoundTripper{proxy: transport, direct: directTransport}
	}
	client := &http.Client{
		Transport: roundTripper,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return client.Do(req)
}
