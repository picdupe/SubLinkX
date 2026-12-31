package utils

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseUpstreamProxy(t *testing.T) {
	for _, raw := range []string{"", "http://127.0.0.1:7897", "https://user:pass@proxy.example:443", "socks5://127.0.0.1:1080", "socks5h://user:pass@proxy.example:1080"} {
		if _, err := ParseUpstreamProxy(raw); err != nil {
			t.Errorf("valid proxy rejected: %v", err)
		}
	}
	for _, raw := range []string{"localhost:7897", "http://", "http://proxy.example/path", "http://proxy.example?x=1", "socks5://proxy.example"} {
		if _, err := ParseUpstreamProxy(raw); err == nil {
			t.Errorf("invalid proxy accepted: %q", raw)
		}
	}
}

func TestParseProxyTestIP(t *testing.T) {
	for input, want := range map[string]string{
		" 47.83.133.18\n":        "47.83.133.18",
		"2001:4860:4860::8888\n": "2001:4860:4860::8888",
	} {
		got, err := parseProxyTestIP([]byte(input))
		if err != nil || got != want {
			t.Errorf("parseProxyTestIP(%q) = %q, %v, want %q", input, got, err, want)
		}
	}
	if _, err := parseProxyTestIP([]byte("not an IP")); err == nil {
		t.Fatal("invalid IP response accepted")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type closeTrackingTransport struct{ closed bool }

func (t *closeTrackingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected RoundTrip")
}

func (t *closeTrackingTransport) CloseIdleConnections() { t.closed = true }

func TestProxyFallbackRoundTripperClosesBothTransports(t *testing.T) {
	proxy := &closeTrackingTransport{}
	direct := &closeTrackingTransport{}
	(proxyFallbackRoundTripper{proxy: proxy, direct: direct}).CloseIdleConnections()
	if !proxy.closed || !direct.closed {
		t.Fatalf("idle connections not closed: proxy=%t direct=%t", proxy.closed, direct.closed)
	}
}

func TestFetchPublicHTTPReadFailureRetriesDirect(t *testing.T) {
	directCalled := false
	primary := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(errorReader{}),
			Request:    req,
		}, nil
	})}
	direct := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		directCalled = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"X-Source": []string{"direct"}},
			Body:       io.NopCloser(strings.NewReader("complete response")),
			Request:    req,
		}, nil
	})}
	body, headers, err := fetchPublicHTTPWithFallback(primary, direct, "https://example.com/subscription", 1024)
	if err != nil {
		t.Fatal(err)
	}
	if !directCalled || string(body) != "complete response" || headers.Get("X-Source") != "direct" {
		t.Fatalf("unexpected direct fallback result: called=%t body=%q headers=%v", directCalled, body, headers)
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) {
	return 0, fmt.Errorf("simulated response stream failure")
}

func TestProxyRoundTripFailureBeforeHeadersFallsBackDirect(t *testing.T) {
	directCalled := false
	body := "panel request body"
	request, err := http.NewRequest(http.MethodPost, "https://panel.example/api", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	roundTripper := proxyFallbackRoundTripper{
		proxy: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("proxy TLS handshake failed")
		}),
		direct: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			directCalled = true
			got, readErr := io.ReadAll(req.Body)
			if readErr != nil || string(got) != body {
				t.Fatalf("direct retry body %q, error %v", got, readErr)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
		}),
	}
	response, err := roundTripper.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if !directCalled {
		t.Fatal("direct retry was not attempted after pre-header proxy failure")
	}
}

func TestProxyRoundTripDoesNotRetryAfterRequestHeaders(t *testing.T) {
	directCalled := false
	roundTripper := proxyFallbackRoundTripper{
		proxy: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.WroteHeaders != nil {
				trace.WroteHeaders()
			}
			return nil, fmt.Errorf("connection failed after request write")
		}),
		direct: roundTripFunc(func(*http.Request) (*http.Response, error) {
			directCalled = true
			return nil, nil
		}),
	}
	_, err := roundTripper.RoundTrip(httptest.NewRequest(http.MethodPost, "https://panel.example/api", strings.NewReader("payload")))
	if err == nil {
		t.Fatal("expected proxy request error")
	}
	if directCalled {
		t.Fatal("request was retried after headers could have reached the panel")
	}
}

func TestProxyRoundTripRetriesSafeRequestAfterHeaders(t *testing.T) {
	directCalled := false
	roundTripper := proxyFallbackRoundTripper{
		proxy: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.WroteHeaders != nil {
				trace.WroteHeaders()
			}
			return nil, fmt.Errorf("connection failed after GET headers")
		}),
		direct: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			directCalled = true
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
		}),
	}
	response, err := roundTripper.RoundTrip(httptest.NewRequest(http.MethodGet, "https://panel.example/api", nil))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if !directCalled {
		t.Fatal("safe GET request was not retried directly")
	}
}

func TestProxyRoundTripDoesNotRetryAuthenticationFailure(t *testing.T) {
	directCalled := false
	roundTripper := proxyFallbackRoundTripper{
		proxy: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errUpstreamProxyAuthentication
		}),
		direct: roundTripFunc(func(*http.Request) (*http.Response, error) {
			directCalled = true
			return nil, nil
		}),
	}
	_, err := roundTripper.RoundTrip(httptest.NewRequest(http.MethodGet, "https://panel.example/api", nil))
	if err == nil || directCalled {
		t.Fatal("proxy authentication failure must not bypass the configured proxy")
	}
}

func TestPublicHTTPProxyConnect(t *testing.T) {
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(context.Background())
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\nhello")
	}))
	defer server.Close()
	proxy, _ := url.Parse(strings.Replace(server.URL, "://", "://user:pass@", 1))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialPublicHTTPProxy(ctx, "tcp", "8.8.8.8:443", proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	data, err := io.ReadAll(conn)
	if err != nil || string(data) != "hello" {
		t.Fatalf("tunnel data %q, error %v", data, err)
	}
	req := <-requests
	if req.Method != http.MethodConnect || req.Host != "8.8.8.8:443" {
		t.Fatalf("unexpected CONNECT: %s %s", req.Method, req.Host)
	}
	if req.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("user:pass")) {
		t.Fatal("proxy credentials were not sent on the initial CONNECT")
	}
	if _, err := dialPublicHTTPProxy(ctx, "tcp", "127.0.0.1:443", proxy); err == nil {
		t.Fatal("private destination accepted")
	}
}

func TestProxyTestTargetUsesHostnameForHTTPProxy(t *testing.T) {
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Host
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	}))
	defer server.Close()
	proxy, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialHTTPConnectProxy(ctx, "tcp", "api.ipify.org:443", proxy)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if got := <-requests; got != "api.ipify.org:443" {
		t.Fatalf("proxy did not receive the test target hostname: %q", got)
	}
}

func TestProxyTestAuthenticatesHTTPProxyOnInitialConnect(t *testing.T) {
	authHeaders := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders <- r.Header.Get("Proxy-Authorization")
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	}))
	defer server.Close()
	proxyURL, err := url.Parse(strings.Replace(server.URL, "://", "://user:pass@", 1))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialHTTPConnectProxyForTest(ctx, "tcp", "api.ipify.org:443", proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	if got := <-authHeaders; got != want {
		t.Fatalf("credentials missing from initial CONNECT: got %q, want %q", got, want)
	}
}

func TestProxyRuntimeAuthenticatesHTTPProxyOnInitialConnect(t *testing.T) {
	var attempts atomic.Int32
	requestHeaders := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		requestHeaders <- r.Header.Get("Proxy-Authorization")
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			defer conn.Close()
			_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		}
	}))
	defer server.Close()
	proxyURL, err := url.Parse(strings.Replace(server.URL, "://", "://user:pass@", 1))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialPublicHTTPProxy(ctx, "tcp", "8.8.8.8:443", proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if got := attempts.Load(); got != 1 {
		t.Fatalf("expected one authenticated CONNECT request, got %d", got)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	if got := <-requestHeaders; got != want {
		t.Fatalf("credentials missing from initial CONNECT: got %q, want %q", got, want)
	}
}

func TestProxyConnectErrorIncludesSanitizedSquidDiagnostic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Squid-Error", "ERR_DNS_FAIL 0\r\nignored")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = dialHTTPConnectProxyForTest(ctx, "tcp", "api.ipify.org:443", proxyURL)
	if err == nil || !strings.Contains(err.Error(), "ERR_DNS_FAIL 0") || strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "\r") {
		t.Fatalf("expected sanitized Squid diagnostic, got %v", err)
	}
}

func TestProxyTestTargetUsesHostnameForSOCKS5Proxy(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		greeting := make([]byte, 3)
		if _, err := io.ReadFull(reader, greeting); err != nil {
			serverErr <- err
			return
		}
		if string(greeting) != string([]byte{5, 1, 0}) {
			serverErr <- fmt.Errorf("unexpected SOCKS5 greeting %v", greeting)
			return
		}
		_, _ = conn.Write([]byte{5, 0})
		header := make([]byte, 5)
		if _, err := io.ReadFull(reader, header); err != nil {
			serverErr <- err
			return
		}
		if header[0] != 5 || header[1] != 1 || header[3] != 3 {
			serverErr <- fmt.Errorf("expected SOCKS5 domain request, got %v", header)
			return
		}
		domain := make([]byte, int(header[4]))
		if _, err := io.ReadFull(reader, domain); err != nil {
			serverErr <- err
			return
		}
		port := make([]byte, 2)
		if _, err := io.ReadFull(reader, port); err != nil {
			serverErr <- err
			return
		}
		if string(domain) != "api.ipify.org" || port[0] != 1 || port[1] != 187 {
			serverErr <- fmt.Errorf("unexpected SOCKS5 destination %q:%d", domain, int(port[0])<<8|int(port[1]))
			return
		}
		_, _ = conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0x12, 0x34})
		serverErr <- nil
	}()
	proxyURL, err := url.Parse("socks5://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialPublicSOCKS5(ctx, "tcp", []string{"api.ipify.org:443"}, proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestSOCKS5hRejectsPrivateTargetBeforeConnectingProxy(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	proxyURL, err := url.Parse("socks5h://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := dialPublicHTTPProxy(ctx, "tcp", "localhost:443", proxyURL); err == nil {
		t.Fatal("SOCKS5h private target was accepted")
	}
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(50 * time.Millisecond))
	if conn, err := listener.Accept(); err == nil {
		_ = conn.Close()
		t.Fatal("proxy was contacted for a private target")
	}
}
func TestSOCKS5RejectsInvalidAuthenticationReplyVersion(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		greeting := make([]byte, 3)
		if _, err := io.ReadFull(reader, greeting); err != nil {
			serverErr <- err
			return
		}
		if string(greeting) != string([]byte{5, 1, 2}) {
			serverErr <- fmt.Errorf("unexpected SOCKS5 auth methods %v", greeting)
			return
		}
		_, _ = conn.Write([]byte{5, 2})
		credentials := make([]byte, 11)
		if _, err := io.ReadFull(reader, credentials); err != nil {
			serverErr <- err
			return
		}
		_, _ = conn.Write([]byte{2, 0})
		serverErr <- nil
	}()
	proxyURL, err := url.Parse("socks5://user:pass@" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := dialPublicSOCKS5(ctx, "tcp", []string{"8.8.8.8:443"}, proxyURL); !errors.Is(err, errUpstreamProxyAuthentication) {
		t.Fatalf("expected malformed auth reply to fail authentication, got %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestProxyHostFallbackDNSOrder(t *testing.T) {
	var servers []string
	ips, err := lookupProxyHostWithFallback(context.Background(), "proxy.example", func(_ context.Context, host, server string) ([]net.IP, error) {
		if host != "proxy.example" {
			t.Fatalf("unexpected lookup host %q", host)
		}
		servers = append(servers, server)
		if server == "1.1.1.1:53" {
			return nil, fmt.Errorf("simulated resolver miss")
		}
		return []net.IP{net.ParseIP("203.0.113.10")}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 1 || ips[0].String() != "203.0.113.10" {
		t.Fatalf("unexpected fallback result: %v", ips)
	}
	if len(servers) != 2 || servers[0] != "1.1.1.1:53" || servers[1] != "8.8.8.8:53" {
		t.Fatalf("unexpected fallback DNS order: %v", servers)
	}
}

func TestProxyHostFallbackTriesSecondDNSAfterFirstTimesOut(t *testing.T) {
	var servers []string
	ips, err := lookupProxyHostWithFallback(context.Background(), "proxy.example", func(ctx context.Context, host, server string) ([]net.IP, error) {
		servers = append(servers, server)
		if server == "1.1.1.1:53" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []net.IP{net.ParseIP("203.0.113.11")}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 1 || ips[0].String() != "203.0.113.11" {
		t.Fatalf("unexpected fallback result: %v", ips)
	}
	if len(servers) != 2 || servers[0] != "1.1.1.1:53" || servers[1] != "8.8.8.8:53" {
		t.Fatalf("fallback did not try DNS servers in order: %v", servers)
	}
}

func TestProxyHostFallbackRunsAfterBoundedSystemDNS(t *testing.T) {
	fallbackCalled := false
	ips, err := lookupProxyHostWithSystemFallback(
		context.Background(),
		"proxy.example",
		func(ctx context.Context, _ string) ([]net.IP, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		func(_ context.Context, host, server string) ([]net.IP, error) {
			fallbackCalled = true
			if host != "proxy.example" || server != "1.1.1.1:53" {
				t.Fatalf("unexpected fallback lookup %q through %q", host, server)
			}
			return []net.IP{net.ParseIP("203.0.113.10")}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !fallbackCalled || len(ips) != 1 || ips[0].String() != "203.0.113.10" {
		t.Fatalf("fallback DNS did not return expected address: called=%t ips=%v", fallbackCalled, ips)
	}
}

func TestUpstreamProxyUsesHTTPSConnectWithoutLeakingCredentials(t *testing.T) {
	authHeaders := make(chan string, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders <- r.Header.Get("Proxy-Authorization")
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	}))
	defer server.Close()

	proxyURL, err := url.Parse(strings.Replace(server.URL, "://", "://user:pass@", 1))
	if err != nil {
		t.Fatal(err)
	}
	proxyTLS := server.Client().Transport.(*http.Transport).TLSClientConfig
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialHTTPConnectProxyForTestWithTLSConfig(ctx, "tcp", "api.ipify.org:443", proxyURL, proxyTLS)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	if got := <-authHeaders; got != want {
		t.Fatalf("credentials missing from initial TLS CONNECT: got %q, want %q", got, want)
	}
}

func TestPublicSOCKS5ProxyAuthenticationAndTunnel(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		greeting := make([]byte, 3)
		// Credentials are configured, so only username/password auth is offered.
		if _, err := io.ReadFull(reader, greeting); err != nil {
			serverErr <- err
			return
		}
		if string(greeting) != string([]byte{5, 1, 2}) {
			serverErr <- fmt.Errorf("unexpected SOCKS5 methods %v", greeting)
			return
		}
		_, _ = conn.Write([]byte{5, 2})
		version, err := reader.ReadByte()
		if err != nil {
			serverErr <- err
			return
		}
		usernameLength, err := reader.ReadByte()
		if err != nil {
			serverErr <- err
			return
		}
		username := make([]byte, int(usernameLength))
		if _, err := io.ReadFull(reader, username); err != nil {
			serverErr <- err
			return
		}
		passwordLength, err := reader.ReadByte()
		if err != nil {
			serverErr <- err
			return
		}
		password := make([]byte, int(passwordLength))
		if _, err := io.ReadFull(reader, password); err != nil {
			serverErr <- err
			return
		}
		if version != 1 || string(username) != "user" || string(password) != "pass" {
			serverErr <- fmt.Errorf("unexpected SOCKS5 credentials")
			return
		}
		_, _ = conn.Write([]byte{1, 0})
		request := make([]byte, 10)
		if _, err := io.ReadFull(reader, request); err != nil {
			serverErr <- err
			return
		}
		if string(request) != string([]byte{5, 1, 0, 1, 8, 8, 8, 8, 1, 187}) {
			serverErr <- fmt.Errorf("unexpected SOCKS5 connect request %v", request)
			return
		}
		_, _ = conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0x12, 0x34})
		_, _ = io.WriteString(conn, "hello")
		serverErr <- nil
	}()
	proxyURL, err := url.Parse("socks5://user:pass@" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialPublicHTTPProxy(ctx, "tcp", net.JoinHostPort("8.8.8.8", "443"), proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	data, err := io.ReadAll(conn)
	if err != nil || string(data) != "hello" {
		t.Fatalf("tunnel data %q, error %v", data, err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}
