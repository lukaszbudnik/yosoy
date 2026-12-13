package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeTimeoutErr struct{ msg string }

func (e fakeTimeoutErr) Error() string   { return e.msg }
func (e fakeTimeoutErr) Timeout() bool   { return true }
func (e fakeTimeoutErr) Temporary() bool { return true }

func intPtr(v int) *int { return &v }

func TestClassifyDNSError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantRes  string
		wantHint string
	}{
		{
			name:     "not found",
			err:      &net.DNSError{Err: "no such host", Name: "missing.svc", IsNotFound: true},
			wantRes:  "dns_not_found",
			wantHint: "NXDOMAIN",
		},
		{
			name:     "dns timeout flag",
			err:      &net.DNSError{Err: "i/o timeout", Name: "db.svc", IsTimeout: true},
			wantRes:  "dns_timeout",
			wantHint: "CoreDNS",
		},
		{
			name:     "context deadline exceeded",
			err:      context.DeadlineExceeded,
			wantRes:  "dns_timeout",
			wantHint: "CoreDNS",
		},
		{
			name:     "generic net timeout",
			err:      fakeTimeoutErr{"dns read timed out"},
			wantRes:  "dns_timeout",
			wantHint: "CoreDNS",
		},
		{
			name:     "servfail / other dns error",
			err:      &net.DNSError{Err: "server misbehaving", Name: "db.svc"},
			wantRes:  "dns_error",
			wantHint: "CoreDNS",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, hint := classifyDNSError(tc.err)
			assert.Equal(t, tc.wantRes, res)
			assert.Contains(t, hint, tc.wantHint)
		})
	}
}

func TestClassifyConnectError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantRes  string
		wantHint string
	}{
		{
			name:     "unknown network",
			err:      net.UnknownNetworkError("qwq"),
			wantRes:  "invalid_network",
			wantHint: "Unsupported network",
		},
		{
			name:     "connection refused",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			wantRes:  "refused",
			wantHint: "nothing is listening",
		},
		{
			name:     "context deadline timeout",
			err:      context.DeadlineExceeded,
			wantRes:  "timeout",
			wantHint: "NetworkPolicy",
		},
		{
			name:     "net.Error timeout",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: fakeTimeoutErr{"i/o timeout"}},
			wantRes:  "timeout",
			wantHint: "security group",
		},
		{
			name:     "host unreachable",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH},
			wantRes:  "unreachable",
			wantHint: "unreachable",
		},
		{
			name:     "network unreachable",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ENETUNREACH},
			wantRes:  "unreachable",
			wantHint: "unreachable",
		},
		{
			name:     "connection reset",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNRESET},
			wantRes:  "reset",
			wantHint: "reset",
		},
		{
			name:     "permission denied EACCES",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EACCES},
			wantRes:  "permission_denied",
			wantHint: "denied locally",
		},
		{
			name:     "permission denied EPERM",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EPERM},
			wantRes:  "permission_denied",
			wantHint: "denied locally",
		},
		{
			name:     "fallback connect error",
			err:      errors.New("unexpected dial error"),
			wantRes:  "connect_error",
			wantHint: "Connection failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, hint := classifyConnectError(tc.err)
			assert.Equal(t, tc.wantRes, res)
			assert.Contains(t, hint, tc.wantHint)
		})
	}
}

func TestClassifyTLSErrors(t *testing.T) {
	t.Run("handshake timeout", func(t *testing.T) {
		res, hint := classifyTLSHandshakeError(context.DeadlineExceeded)
		assert.Equal(t, "tls_timeout", res)
		assert.Contains(t, hint, "MTU")

		res2, _ := classifyTLSHandshakeError(fakeTimeoutErr{"i/o timeout"})
		assert.Equal(t, "tls_timeout", res2)
	})

	t.Run("handshake failure", func(t *testing.T) {
		res, hint := classifyTLSHandshakeError(tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"})
		assert.Equal(t, "tls_handshake_error", res)
		assert.Contains(t, hint, "plaintext")
	})

	t.Run("verify errors", func(t *testing.T) {
		res, hint := classifyTLSVerifyError(x509.HostnameError{Host: "api.example.com"})
		assert.Equal(t, "tls_verify_error", res)
		assert.Contains(t, hint, "hostname/SNI")

		res, hint = classifyTLSVerifyError(x509.CertificateInvalidError{Reason: x509.Expired})
		assert.Equal(t, "tls_verify_error", res)
		assert.Contains(t, hint, "expired")

		res, hint = classifyTLSVerifyError(x509.UnknownAuthorityError{})
		assert.Equal(t, "tls_verify_error", res)
		assert.Contains(t, hint, "untrusted CA")

		res, hint = classifyTLSVerifyError(errors.New("other verify failure"))
		assert.Equal(t, "tls_verify_error", res)
		assert.Contains(t, hint, "verification failed")
	})
}

func TestClassifyHTTPError(t *testing.T) {
	res, hint := classifyHTTPError(context.DeadlineExceeded)
	assert.Equal(t, "http_timeout", res)
	assert.Contains(t, hint, "timed out")

	res, hint = classifyHTTPError(fakeTimeoutErr{"header timeout"})
	assert.Equal(t, "http_timeout", res)
	assert.Contains(t, hint, "timed out")

	res, hint = classifyHTTPError(errors.New("malformed HTTP response"))
	assert.Equal(t, "http_error", res)
	assert.Contains(t, hint, "HTTP request failed")
}

func TestParseResolvConf(t *testing.T) {
	raw := `
# Kubernetes pod /etc/resolv.conf
search default.svc.cluster.local svc.cluster.local cluster.local
nameserver 10.96.0.10
nameserver 10.96.0.11 ; secondary
options ndots:5 timeout:2
`
	info := parseResolvConf(strings.NewReader(raw))
	require.NotNil(t, info)
	assert.Equal(t, []string{"10.96.0.10", "10.96.0.11"}, info.Nameservers)
	assert.Equal(t, []string{"default.svc.cluster.local", "svc.cluster.local", "cluster.local"}, info.Search)
	require.NotNil(t, info.Ndots)
	assert.Equal(t, 5, *info.Ndots)

	t.Run("ndots:0 preserved in struct and JSON", func(t *testing.T) {
		zeroInfo := parseResolvConf(strings.NewReader("options ndots:0\n"))
		require.NotNil(t, zeroInfo)
		require.NotNil(t, zeroInfo.Ndots)
		assert.Equal(t, 0, *zeroInfo.Ndots)

		rawJSON, err := json.Marshal(zeroInfo)
		require.NoError(t, err)
		assert.JSONEq(t, `{"ndots":0}`, string(rawJSON))
	})

	assert.Nil(t, parseResolvConf(strings.NewReader("# only comments\n\n")))
}

func TestPingDetailParameterValidation(t *testing.T) {
	tests := []struct {
		name      string
		query     string
		wantError string
	}{
		{"invalid detail", "h=127.0.0.1&p=80&detail=maybe", "detail is invalid"},
		{"invalid tls", "h=127.0.0.1&p=443&tls=maybe", "tls is invalid"},
		{"sni without tls", "h=127.0.0.1&p=443&sni=api.example.com", "sni requires tls=true"},
		{"tls with udp", "h=127.0.0.1&p=443&n=udp&tls=true", "tls requires a tcp network"},
		{"http relative path", "h=127.0.0.1&p=80&http=healthz", "http path must start with a single '/'"},
		{"http scheme-relative path", "h=127.0.0.1&p=80&http=//evil.com/path", "http path must start with a single '/'"},
		{"http full url rejected", "h=127.0.0.1&p=80&http=http://evil.com/", "http path must start with a single '/'"},
		{"http CRLF rejected", "h=127.0.0.1&p=80&http=%2Fbad%0d%0a", "http path is invalid"},
		{"http invalid URI rejected", "h=127.0.0.1&p=80&http=%2Fbad%25zz", "http path is invalid"},
		{"http with udp rejected", "h=127.0.0.1&p=80&n=udp&http=/", "http requires a tcp network"},
		{"zero timeout", "h=127.0.0.1&p=80&t=0&detail=true", "timeout is invalid"},
		{"negative timeout", "h=127.0.0.1&p=80&t=-3&detail=true", "timeout is invalid"},
		{"timeout exceeds cap", "h=127.0.0.1&p=80&t=61&detail=true", "timeout exceeds maximum of 60 seconds"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?"+tc.query, nil)
			rr := httptest.NewRecorder()
			handlePingWithAnalyzer(rr, req, defaultPingAnalyzer)

			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Equal(t, jsonContentType, rr.Header().Get("Content-Type"))

			var resp errorResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			assert.Equal(t, tc.wantError, resp.Error)
		})
	}
}

func TestPingLegacyBackwardCompatibility(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s", port), nil)
	rr := httptest.NewRecorder()
	ping(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, jsonContentType, rr.Header().Get("Content-Type"))

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &raw))
	assert.Equal(t, map[string]any{"message": "ping succeeded"}, raw)

	t.Run("legacy mode honors HTTP request cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var gotCtxErr error
		a := &pingAnalyzer{
			dialContext: func(dialCtx context.Context, network, address string) (net.Conn, error) {
				cancel()
				<-dialCtx.Done()
				gotCtxErr = dialCtx.Err()
				return nil, dialCtx.Err()
			},
		}
		reqCancel := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=127.0.0.1&p=80&t=60", nil).WithContext(ctx)
		rrCancel := httptest.NewRecorder()

		start := time.Now()
		handlePingWithAnalyzer(rrCancel, reqCancel, a)
		elapsed := time.Since(start)

		assert.Equal(t, http.StatusInternalServerError, rrCancel.Code)
		assert.ErrorIs(t, gotCtxErr, context.Canceled)
		assert.Less(t, elapsed, time.Second)
	})
}

func TestPingDetailLoopbackTCPAndUDP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, openPort, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	defer ln.Close()

	// Allocate and immediately close a port to get a deterministic refused target.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, closedPort, err := net.SplitHostPort(closedLn.Addr().String())
	require.NoError(t, err)
	closedLn.Close()

	t.Run("tcp success with IP literal", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&detail=true", openPort), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, jsonContentType, rr.Header().Get("Content-Type"))

		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		assert.Equal(t, "connect", report.Stage)
		assert.Equal(t, "ok", report.Result)
		require.NotNil(t, report.DNS)
		assert.True(t, report.DNS.Skipped)
		assert.Equal(t, []string{"127.0.0.1"}, report.DNS.Addresses)
		require.Len(t, report.Connect, 1)
		assert.Equal(t, "ok", report.Connect[0].Result)
		assert.NotEmpty(t, report.Connect[0].LocalAddr)
		assert.Equal(t, "127.0.0.1:"+openPort, report.Connect[0].RemoteAddr)
	})

	t.Run("tcp refused", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&detail=true", closedPort), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "connect", report.Stage)
		assert.Equal(t, "refused", report.Result)
		assert.Contains(t, report.Hint, "nothing is listening")
		require.Len(t, report.Connect, 1)
		assert.Equal(t, "refused", report.Connect[0].Result)
	})

	t.Run("udp includes connectionless hint", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&n=udp&detail=true", openPort), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		assert.Equal(t, "connect", report.Stage)
		assert.Contains(t, report.Hint, "UDP is connectionless")
	})

	t.Run("unknown network classified cleanly", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=127.0.0.1&p=80&n=qwq&detail=true", nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "connect", report.Stage)
		assert.Equal(t, "invalid_network", report.Result)
	})
}

func TestPingDetailStagesWithStubbedAnalyzer(t *testing.T) {
	k8sResolver := &pingResolverInfo{
		Nameservers: []string{"10.96.0.10"},
		Search:      []string{"default.svc.cluster.local", "svc.cluster.local"},
		Ndots:       intPtr(5),
	}

	t.Run("dns not found", func(t *testing.T) {
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			},
			resolvConf: func() *pingResolverInfo { return k8sResolver },
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=missing.svc&p=5432&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "dns", report.Stage)
		assert.Equal(t, "dns_not_found", report.Result)
		require.NotNil(t, report.DNS)
		assert.Equal(t, "dns_not_found", report.DNS.Result)
		assert.Equal(t, k8sResolver, report.DNS.Resolver)
		assert.Empty(t, report.Connect)
	})

	t.Run("dns timeout", func(t *testing.T) {
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
			},
			resolvConf: func() *pingResolverInfo { return k8sResolver },
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=db.prod.svc&p=5432&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.Equal(t, "dns", report.Stage)
		assert.Equal(t, "dns_timeout", report.Result)
		assert.Contains(t, report.Hint, "port 53")
	})

	t.Run("tcp4 and tcp6 select ip4 and ip6 DNS lookup networks", func(t *testing.T) {
		for netParam, wantLookupNet := range map[string]string{"tcp4": "ip4", "tcp6": "ip6"} {
			var gotLookupNet string
			a := &pingAnalyzer{
				lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
					gotLookupNet = network
					return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
				},
			}
			req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=svc.local&p=80&n="+netParam+"&detail=true", nil)
			rr := httptest.NewRecorder()
			handlePingWithAnalyzer(rr, req, a)

			assert.Equal(t, http.StatusInternalServerError, rr.Code)
			assert.Equal(t, wantLookupNet, gotLookupNet)
		}
	})

	t.Run("slow CNAME lookup does not inflate dns.durationMs", func(t *testing.T) {
		clock := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
		a := &pingAnalyzer{
			now: func() time.Time { return clock },
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				clock = clock.Add(3 * time.Millisecond)
				return []netip.Addr{netip.MustParseAddr("10.0.3.17")}, nil
			},
			lookupCNAME: func(ctx context.Context, host string) (string, error) {
				clock = clock.Add(250 * time.Millisecond)
				return "db.prod.svc.cluster.local.", nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
			},
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=db.prod.svc&p=5432&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		require.NotNil(t, report.DNS)
		assert.Equal(t, int64(3), report.DNS.DurationMs)
		assert.Equal(t, "db.prod.svc.cluster.local.", report.DNS.CNAME)
	})

	t.Run("connect timeout (NetworkPolicy / security group drop)", func(t *testing.T) {
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("10.0.3.17")}, nil
			},
			lookupCNAME: func(ctx context.Context, host string) (string, error) {
				return "db.prod.svc.cluster.local.", nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: fakeTimeoutErr{"i/o timeout"}}
			},
			resolvConf: func() *pingResolverInfo { return k8sResolver },
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=db.prod.svc&p=5432&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "connect", report.Stage)
		assert.Equal(t, "timeout", report.Result)
		assert.Contains(t, report.Hint, "NetworkPolicy")
		require.NotNil(t, report.DNS)
		assert.Equal(t, "db.prod.svc.cluster.local.", report.DNS.CNAME)
		assert.Equal(t, []string{"10.0.3.17"}, report.DNS.Addresses)
		require.Len(t, report.Connect, 1)
		assert.Equal(t, "10.0.3.17:5432", report.Connect[0].Address)
		assert.Equal(t, "timeout", report.Connect[0].Result)
	})

	t.Run("multi-IP fallback records failed first IP and succeeds on second", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()
		_, port, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)

		realDialer := &net.Dialer{}
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("127.0.0.1")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if strings.HasPrefix(address, "192.0.2.1:") {
					return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.EHOSTUNREACH}
				}
				return realDialer.DialContext(ctx, network, address)
			},
			resolvConf: func() *pingResolverInfo { return k8sResolver },
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=multi.svc&p="+port+"&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusOK, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		assert.Equal(t, "connect", report.Stage)
		require.Len(t, report.Connect, 2)
		assert.Equal(t, "unreachable", report.Connect[0].Result)
		assert.Equal(t, "ok", report.Connect[1].Result)
	})

	t.Run("multi-IP attempt budget prevents first stalled IP from starving second", func(t *testing.T) {
		var attempts []string
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				attempts = append(attempts, address)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=stalled.svc&p=80&t=2&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.Equal(t, []string{"192.0.2.1:80", "192.0.2.2:80"}, attempts)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.Equal(t, "timeout", report.Result)
		assert.Len(t, report.Connect, 2)
	})

	t.Run("caps connect at 8 and DNS addresses at 32, and does not falsely set connectTruncated on early timeout", func(t *testing.T) {
		var addrs10 []netip.Addr
		for i := 1; i <= 10; i++ {
			addrs10 = append(addrs10, netip.MustParseAddr(fmt.Sprintf("10.0.0.%d", i)))
		}
		a10 := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return addrs10, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
			},
		}
		req10 := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=ten.svc&p=80&detail=true", nil)
		rr10 := httptest.NewRecorder()
		handlePingWithAnalyzer(rr10, req10, a10)

		assert.Equal(t, http.StatusInternalServerError, rr10.Code)
		var r10 pingReport
		require.NoError(t, json.Unmarshal(rr10.Body.Bytes(), &r10))
		require.NotNil(t, r10.DNS)
		assert.False(t, r10.DNS.Truncated, "10 <= 32 reported IPs, so dns.truncated must be false")
		assert.Len(t, r10.DNS.Addresses, 10)
		assert.True(t, r10.ConnectTruncated, "connect attempts were capped at 8")
		assert.Len(t, r10.Connect, pingMaxConnectIPs)

		// Early parent context expiration on first dial must NOT set connectTruncated=true.
		ctxCanceled, cancel := context.WithCancel(context.Background())
		aTimeout := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return addrs10, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				cancel()
				<-ctx.Done()
				return nil, context.DeadlineExceeded
			},
		}
		reqEarly := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=ten.svc&p=80&detail=true", nil).WithContext(ctxCanceled)
		rrEarly := httptest.NewRecorder()
		handlePingWithAnalyzer(rrEarly, reqEarly, aTimeout)
		var rEarly pingReport
		require.NoError(t, json.Unmarshal(rrEarly.Body.Bytes(), &rEarly))
		assert.False(t, rEarly.ConnectTruncated, "early context cancel must not falsely report connectTruncated")
		assert.Len(t, rEarly.Connect, 1)

		var addrs35 []netip.Addr
		for i := 1; i <= 35; i++ {
			addrs35 = append(addrs35, netip.MustParseAddr(fmt.Sprintf("10.0.1.%d", i)))
		}
		a35 := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return addrs35, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
			},
		}
		req35 := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=many.svc&p=80&detail=true", nil)
		rr35 := httptest.NewRecorder()
		handlePingWithAnalyzer(rr35, req35, a35)

		var r35 pingReport
		require.NoError(t, json.Unmarshal(rr35.Body.Bytes(), &r35))
		require.NotNil(t, r35.DNS)
		assert.True(t, r35.DNS.Truncated)
		assert.Len(t, r35.DNS.Addresses, pingMaxReportedIPs)
		assert.True(t, r35.ConnectTruncated)
		assert.Len(t, r35.Connect, pingMaxConnectIPs)
	})
}

func makeSignedCert(
	t *testing.T,
	cn string,
	dnsNames []string,
	ips []net.IP,
	notBefore, notAfter time.Time,
	isCA bool,
	parent *x509.Certificate,
	parentKey *ecdsa.PrivateKey,
) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	serial, err := rand.Int(rand.Reader, big.NewInt(1<<60))
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		IsCA:                  isCA,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	if isCA {
		tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature
	} else {
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}

	signer := tmpl
	signerKey := key
	if parent != nil {
		signer = parent
		signerKey = parentKey
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey)
	require.NoError(t, err)
	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return parsed, key, der
}

func makeSelfSignedCert(t *testing.T, cn string, dnsNames []string, ips []net.IP, notBefore, notAfter time.Time) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	parsed, key, der := makeSignedCert(t, cn, dnsNames, ips, notBefore, notAfter, true, nil, nil)
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        parsed,
	}, pool
}

func startCustomTLSServer(t *testing.T, cert tls.Certificate) (port string, cleanup func()) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
	})
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if tc, ok := conn.(*tls.Conn); ok {
					_ = tc.Handshake()
				}
			}(c)
		}
	}()

	_, port, err = net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return port, func() {
		ln.Close()
		<-done
	}
}

func TestPingDetailTLS(t *testing.T) {
	now := time.Now()
	validCert, validPool := makeSelfSignedCert(
		t,
		"api.example.com",
		[]string{"api.example.com"},
		[]net.IP{net.ParseIP("127.0.0.1")},
		now.Add(-time.Hour),
		now.Add(48*time.Hour),
	)
	validPort, stopValid := startCustomTLSServer(t, validCert)
	defer stopValid()

	t.Run("trusted TLS succeeds with ALPN and cert chain", func(t *testing.T) {
		a := newDefaultPingAnalyzer()
		a.rootCAs = validPool

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=api.example.com", validPort), nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusOK, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		assert.Equal(t, "tls", report.Stage)
		assert.Equal(t, "ok", report.Result)
		assert.True(t, report.Target.TLS)
		assert.Equal(t, "api.example.com", report.Target.SNI)

		require.NotNil(t, report.TLS)
		assert.True(t, report.TLS.Verified)
		assert.Equal(t, "ok", report.TLS.Result)
		assert.Equal(t, "api.example.com", report.TLS.ServerName)
		assert.Contains(t, report.TLS.Version, "TLS 1.")
		assert.NotEmpty(t, report.TLS.CipherSuite)
		assert.Equal(t, "h2", report.TLS.NegotiatedProtocol)
		require.Len(t, report.TLS.Certificates, 1)
		assert.Equal(t, "CN=api.example.com", report.TLS.Certificates[0].Subject)
		assert.Equal(t, []string{"api.example.com"}, report.TLS.Certificates[0].DNSNames)
		assert.False(t, report.TLS.Certificates[0].Expired)
		assert.False(t, report.TLS.Certificates[0].NotYetValid)
		assert.GreaterOrEqual(t, report.TLS.Certificates[0].DaysUntilExp, 1)
	})

	t.Run("zoned IPv6 literal strips zone from default SNI", func(t *testing.T) {
		realDialer := &net.Dialer{}
		a := &pingAnalyzer{
			rootCAs: validPool,
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				assert.Equal(t, "[fe80::1%eth0]:"+validPort, address)
				return realDialer.DialContext(ctx, "tcp", "127.0.0.1:"+validPort)
			},
		}

		req := httptest.NewRequest(
			http.MethodGet,
			"http://example.org/_/yosoy/ping?h="+url.QueryEscape("[fe80::1%eth0]")+"&p="+validPort+"&tls=true",
			nil,
		)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.Equal(t, "fe80::1%eth0", report.Target.Host)
		assert.Equal(t, "fe80::1", report.Target.SNI)
		require.NotNil(t, report.TLS)
		assert.Equal(t, "fe80::1", report.TLS.ServerName)
	})

	t.Run("intermediate CA chain verified with root-only trust store", func(t *testing.T) {
		rootCert, rootKey, _ := makeSignedCert(t, "Root CA", nil, nil, now.Add(-time.Hour), now.Add(72*time.Hour), true, nil, nil)
		interCert, interKey, interDER := makeSignedCert(t, "Intermediate CA", nil, nil, now.Add(-time.Hour), now.Add(48*time.Hour), true, rootCert, rootKey)
		leafCert, leafKey, leafDER := makeSignedCert(t, "chain.example.com", []string{"chain.example.com"}, []net.IP{net.ParseIP("127.0.0.1")}, now.Add(-time.Hour), now.Add(24*time.Hour), false, interCert, interKey)

		rootOnlyPool := x509.NewCertPool()
		rootOnlyPool.AddCert(rootCert)

		fullChainPort, stopFullChain := startCustomTLSServer(t, tls.Certificate{
			Certificate: [][]byte{leafDER, interDER},
			PrivateKey:  leafKey,
			Leaf:        leafCert,
		})
		defer stopFullChain()

		a := newDefaultPingAnalyzer()
		a.rootCAs = rootOnlyPool

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=chain.example.com", fullChainPort), nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusOK, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		require.NotNil(t, report.TLS)
		assert.True(t, report.TLS.Verified)
		require.Len(t, report.TLS.Certificates, 2)
		assert.Equal(t, "CN=chain.example.com", report.TLS.Certificates[0].Subject)
		assert.False(t, report.TLS.Certificates[0].IsCA)
		assert.Equal(t, "CN=Intermediate CA", report.TLS.Certificates[1].Subject)
		assert.True(t, report.TLS.Certificates[1].IsCA)

		// Missing intermediate CA must fail verification against root-only trust store.
		leafOnlyPort, stopLeafOnly := startCustomTLSServer(t, tls.Certificate{
			Certificate: [][]byte{leafDER},
			PrivateKey:  leafKey,
			Leaf:        leafCert,
		})
		defer stopLeafOnly()

		reqMissing := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=chain.example.com", leafOnlyPort), nil)
		rrMissing := httptest.NewRecorder()
		handlePingWithAnalyzer(rrMissing, reqMissing, a)

		assert.Equal(t, http.StatusInternalServerError, rrMissing.Code)
		var reportMissing pingReport
		require.NoError(t, json.Unmarshal(rrMissing.Body.Bytes(), &reportMissing))
		assert.Equal(t, "tls_verify_error", reportMissing.Result)
		assert.Contains(t, reportMissing.Hint, "intermediate chain")
	})

	t.Run("untrusted self-signed cert reports tls_verify_error AND still returns certs", func(t *testing.T) {
		a := newDefaultPingAnalyzer()
		a.rootCAs = x509.NewCertPool()

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=api.example.com", validPort), nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "tls", report.Stage)
		assert.Equal(t, "tls_verify_error", report.Result)
		assert.Contains(t, report.Hint, "untrusted CA")
		require.NotNil(t, report.TLS)
		assert.False(t, report.TLS.Verified)
		assert.NotEmpty(t, report.TLS.Error)
		require.Len(t, report.TLS.Certificates, 1)
		assert.Equal(t, "CN=api.example.com", report.TLS.Certificates[0].Subject)
	})

	t.Run("wrong SNI reports hostname mismatch AND still returns certs", func(t *testing.T) {
		a := newDefaultPingAnalyzer()
		a.rootCAs = validPool

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=wrong.example.com", validPort), nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "tls", report.Stage)
		assert.Equal(t, "tls_verify_error", report.Result)
		assert.Contains(t, report.Hint, "hostname/SNI")
		require.NotNil(t, report.TLS)
		assert.Equal(t, "wrong.example.com", report.TLS.ServerName)
		require.Len(t, report.TLS.Certificates, 1)
		assert.Equal(t, []string{"api.example.com"}, report.TLS.Certificates[0].DNSNames)
	})

	t.Run("expired cert reports expired=true", func(t *testing.T) {
		expiredCert, expiredPool := makeSelfSignedCert(
			t,
			"expired.example.com",
			[]string{"expired.example.com"},
			[]net.IP{net.ParseIP("127.0.0.1")},
			now.Add(-72*time.Hour),
			now.Add(-24*time.Hour),
		)
		expPort, stopExp := startCustomTLSServer(t, expiredCert)
		defer stopExp()

		a := newDefaultPingAnalyzer()
		a.rootCAs = expiredPool

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=expired.example.com", expPort), nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.Equal(t, "tls_verify_error", report.Result)
		assert.Contains(t, report.Hint, "expired")
		require.NotNil(t, report.TLS)
		require.Len(t, report.TLS.Certificates, 1)
		assert.True(t, report.TLS.Certificates[0].Expired)
		assert.False(t, report.TLS.Certificates[0].NotYetValid)
		assert.Less(t, report.TLS.Certificates[0].DaysUntilExp, 0)
	})

	t.Run("not-yet-valid cert reports notYetValid=true and expired=false", func(t *testing.T) {
		futureCert, futurePool := makeSelfSignedCert(
			t,
			"future.example.com",
			[]string{"future.example.com"},
			[]net.IP{net.ParseIP("127.0.0.1")},
			now.Add(24*time.Hour),
			now.Add(72*time.Hour),
		)
		futPort, stopFut := startCustomTLSServer(t, futureCert)
		defer stopFut()

		a := newDefaultPingAnalyzer()
		a.rootCAs = futurePool

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=future.example.com", futPort), nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.Equal(t, "tls_verify_error", report.Result)
		require.NotNil(t, report.TLS)
		require.Len(t, report.TLS.Certificates, 1)
		assert.False(t, report.TLS.Certificates[0].Expired)
		assert.True(t, report.TLS.Certificates[0].NotYetValid)
		assert.Greater(t, report.TLS.Certificates[0].DaysUntilExp, 0)
	})

	t.Run("plaintext server triggers tls_handshake_error", func(t *testing.T) {
		plainLn, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer plainLn.Close()
		_, plainPort, err := net.SplitHostPort(plainLn.Addr().String())
		require.NoError(t, err)

		go func() {
			c, err := plainLn.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
		}()

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true", plainPort), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "tls", report.Stage)
		assert.Equal(t, "tls_handshake_error", report.Result)
		assert.Contains(t, report.Hint, "plaintext")
	})

	t.Run("stalled server after TCP connect triggers tls_timeout", func(t *testing.T) {
		stallLn, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer stallLn.Close()
		_, stallPort, err := net.SplitHostPort(stallLn.Addr().String())
		require.NoError(t, err)

		release := make(chan struct{})
		defer close(release)
		go func() {
			c, err := stallLn.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			<-release
		}()

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&t=1", stallPort), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "tls", report.Stage)
		assert.Equal(t, "tls_timeout", report.Result)
		assert.Contains(t, report.Hint, "MTU")
	})
}

func TestBuildHTTPTarget(t *testing.T) {
	tests := []struct {
		name     string
		opts     pingOptions
		sni      string
		wantURL  string
		wantHost string
	}{
		{
			name:     "IPv4 default port 80",
			opts:     pingOptions{Host: "127.0.0.1", Port: "80", HTTPPath: "/healthz"},
			wantURL:  "http://127.0.0.1/healthz",
			wantHost: "127.0.0.1",
		},
		{
			name:     "hostname TLS default port 443",
			opts:     pingOptions{Host: "api.example.com", Port: "443", TLS: true, HTTPPath: "/v1?a=1"},
			sni:      "api.example.com",
			wantURL:  "https://api.example.com/v1?a=1",
			wantHost: "api.example.com",
		},
		{
			name:     "IPv6 bare default port 80",
			opts:     pingOptions{Host: "::1", Port: "80", HTTPPath: "/"},
			wantURL:  "http://[::1]/",
			wantHost: "[::1]",
		},
		{
			name:     "IPv6 custom port 8443 with SNI override",
			opts:     pingOptions{Host: "::1", Port: "8443", TLS: true, HTTPPath: "/status"},
			sni:      "mesh.example.com",
			wantURL:  "https://mesh.example.com:8443/status",
			wantHost: "mesh.example.com:8443",
		},
		{
			name:     "zoned IPv6 custom port escapes once and strips zone from Host header",
			opts:     pingOptions{Host: "fe80::1%eth0", Port: "8080", HTTPPath: "/ready"},
			wantURL:  "http://[fe80::1%25eth0]:8080/ready",
			wantHost: "[fe80::1]:8080",
		},
		{
			name:     "zoned IPv6 default port 80",
			opts:     pingOptions{Host: "fe80::1%eth0", Port: "80", HTTPPath: "/"},
			wantURL:  "http://[fe80::1%25eth0]/",
			wantHost: "[fe80::1]",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotURL, gotHost, err := buildHTTPTarget(tc.opts, tc.sni)
			require.NoError(t, err)
			assert.Equal(t, tc.wantURL, gotURL)
			assert.Equal(t, tc.wantHost, gotHost)

			// Verify http.NewRequestWithContext accepts the generated URL without error.
			req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, gotURL, nil)
			require.NoError(t, reqErr)
			assert.NotNil(t, req)
		})
	}
}

func TestPingDetailHTTP(t *testing.T) {
	t.Run("plain HTTP GET returns status, sanitized headers, ttfbMs (even when 0), and no body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/hello", r.URL.Path)
			assert.Equal(t, "k=v", r.URL.RawQuery)
			w.Header().Set("X-Upstream", "pod-a")
			w.Header().Set("Set-Cookie", "secret=cookie")
			w.Header().Set("Authorization", "Bearer secret")
			w.Header().Set("WWW-Authenticate", "Bearer realm=test")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("SECRET_BODY_DO_NOT_LEAK"))
		}))
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=%s&p=%s&http=%s", u.Hostname(), u.Port(), url.QueryEscape("/hello?k=v")), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.NotContains(t, rr.Body.String(), "SECRET_BODY_DO_NOT_LEAK")
		assert.NotContains(t, rr.Body.String(), "secret=cookie")
		assert.NotContains(t, rr.Body.String(), "Bearer secret")
		assert.Contains(t, rr.Body.String(), `"ttfbMs":`, "ttfbMs must serialize even when sub-millisecond (0)")

		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		assert.Equal(t, "http", report.Stage)
		assert.Equal(t, "ok", report.Result)
		assert.Equal(t, "/hello?k=v", report.Target.HTTP)

		require.NotNil(t, report.HTTP)
		assert.Equal(t, http.MethodGet, report.HTTP.Method)
		assert.Equal(t, 200, report.HTTP.StatusCode)
		assert.Equal(t, "HTTP/1.1", report.HTTP.Proto)
		assert.Equal(t, []string{"pod-a"}, report.HTTP.Headers["X-Upstream"])
		assert.NotContains(t, report.HTTP.Headers, "Set-Cookie")
		assert.NotContains(t, report.HTTP.Headers, "Authorization")
		assert.NotContains(t, report.HTTP.Headers, "Www-Authenticate")
		require.NotNil(t, report.HTTP.TTFBMs)
		assert.GreaterOrEqual(t, *report.HTTP.TTFBMs, int64(0))
		assert.GreaterOrEqual(t, report.HTTP.DurationMs, int64(0))
	})

	t.Run("HTTPS + HTTP/2 negotiates h2 over single verified dial and passes SNI Host header", func(t *testing.T) {
		now := time.Now()
		cert, pool := makeSelfSignedCert(
			t,
			"api.example.com",
			[]string{"api.example.com"},
			[]net.IP{net.ParseIP("127.0.0.1")},
			now.Add(-time.Hour),
			now.Add(48*time.Hour),
		)

		var gotHost, gotProto string
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHost = r.Host
			gotProto = r.Proto
			w.Header().Set("X-H2", "yes")
			w.WriteHeader(http.StatusOK)
		}))
		srv.EnableHTTP2 = true
		srv.TLS = &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"h2", "http/1.1"},
		}
		srv.StartTLS()
		defer srv.Close()

		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		var dials atomic.Int32
		realDialer := &net.Dialer{}
		a := newDefaultPingAnalyzer()
		a.rootCAs = pool
		a.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			dials.Add(1)
			return realDialer.DialContext(ctx, network, address)
		}

		req := httptest.NewRequest(
			http.MethodGet,
			fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=api.example.com&http=/h2", u.Port()),
			nil,
		)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, int32(1), dials.Load(), "must reuse the single verified dial for TLS and HTTP")
		assert.Equal(t, "HTTP/2.0", gotProto)
		assert.Equal(t, "api.example.com:"+u.Port(), gotHost)

		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		assert.Equal(t, "http", report.Stage)
		require.NotNil(t, report.TLS)
		assert.True(t, report.TLS.Verified)
		assert.Equal(t, "h2", report.TLS.NegotiatedProtocol)
		require.NotNil(t, report.HTTP)
		assert.Equal(t, "HTTP/2.0", report.HTTP.Proto)
		assert.Equal(t, 200, report.HTTP.StatusCode)
		assert.Equal(t, []string{"yes"}, report.HTTP.Headers["X-H2"])
	})

	t.Run("does not follow 302 redirects", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://169.254.169.254/latest/meta-data/")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=%s&p=%s&http=/", u.Hostname(), u.Port()), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		require.NotNil(t, report.HTTP)
		assert.Equal(t, 302, report.HTTP.StatusCode)
		assert.Equal(t, []string{"http://169.254.169.254/latest/meta-data/"}, report.HTTP.Headers["Location"])
		assert.Contains(t, report.Hint, "redirects are not followed")
	})

	t.Run("503 response preserves mesh headers and emits 5xx hint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Envoy-Upstream-Service-Time", "4")
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=%s&p=%s&http=/", u.Hostname(), u.Port()), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		assert.Equal(t, "http", report.Stage)
		assert.Contains(t, report.Hint, "5xx")
		require.NotNil(t, report.HTTP)
		assert.Equal(t, 503, report.HTTP.StatusCode)
		assert.Equal(t, []string{"4"}, report.HTTP.Headers["X-Envoy-Upstream-Service-Time"])
	})

	t.Run("stalled HTTP response triggers http_timeout", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()
		_, port, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)

		release := make(chan struct{})
		defer close(release)
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			<-release
		}()

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&http=/slow&t=1", port), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "http", report.Stage)
		assert.Equal(t, "http_timeout", report.Result)
		require.NotNil(t, report.HTTP)
		assert.Equal(t, "http_timeout", report.HTTP.Result)
		assert.Nil(t, report.HTTP.TTFBMs)
	})

	t.Run("non-HTTP response triggers http_error", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()
		_, port, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)

		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = c.Write([]byte("NOT_HTTP_GARBAGE\r\n\r\n"))
		}()

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&http=/", port), nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "http", report.Stage)
		assert.Equal(t, "http_error", report.Result)
		require.NotNil(t, report.HTTP)
		assert.Equal(t, "http_error", report.HTTP.Result)
	})

	t.Run("caps response headers at 32 and truncates values over 512 bytes", func(t *testing.T) {
		raw := http.Header{}
		for i := 0; i < 40; i++ {
			raw.Set(fmt.Sprintf("X-Cap-%02d", i), "val")
		}
		raw.Set("X-Cap-00", strings.Repeat("a", 600))

		sanitized := sanitizeHTTPHeaders(raw)
		assert.Len(t, sanitized, pingMaxHTTPHeaders)
		assert.Len(t, sanitized["X-Cap-00"][0], pingMaxHTTPHeaderValueLen)
		assert.True(t, strings.HasSuffix(sanitized["X-Cap-00"][0], "..."))
	})
}

func TestPingAllowListDetailSingleResolutionAndFailClosed(t *testing.T) {
	t.Run("CIDR allow-list resolves once, skips resolvConf/CNAME in legacy mode, and dials pinned IPs", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "127.0.0.0/8")

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()
		_, port, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)

		var lookups, resolvCalls, cnameCalls atomic.Int32
		var dialed []string
		realDialer := &net.Dialer{}

		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				lookups.Add(1)
				return []netip.Addr{netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("127.0.0.1")}, nil
			},
			lookupCNAME: func(ctx context.Context, host string) (string, error) {
				cnameCalls.Add(1)
				return "rebind.internal.", nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialed = append(dialed, address)
				return realDialer.DialContext(ctx, network, "127.0.0.1:"+port)
			},
			resolvConf: func() *pingResolverInfo {
				resolvCalls.Add(1)
				return nil
			},
		}

		// Detailed mode
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=rebind.test&p=%s&detail=true", port), nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, int32(1), lookups.Load(), "DNS must be resolved exactly once")
		assert.Equal(t, int32(1), resolvCalls.Load())
		assert.Equal(t, int32(1), cnameCalls.Load())
		assert.Equal(t, []string{"127.0.0.2:" + port}, dialed)

		// Legacy mode must skip resolvConf & lookupCNAME
		lookups.Store(0)
		resolvCalls.Store(0)
		cnameCalls.Store(0)
		dialed = nil
		reqLegacy := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=rebind.test&p=%s", port), nil)
		rrLegacy := httptest.NewRecorder()
		handlePingWithAnalyzer(rrLegacy, reqLegacy, a)

		assert.Equal(t, http.StatusOK, rrLegacy.Code)
		assert.Equal(t, int32(1), lookups.Load())
		assert.Equal(t, int32(0), resolvCalls.Load(), "legacy CIDR mode must not read resolv.conf")
		assert.Equal(t, int32(0), cnameCalls.Load(), "legacy CIDR mode must not query CNAME")
		assert.Equal(t, []string{"127.0.0.2:" + port}, dialed)
	})

	t.Run("mixed allowed + disallowed DNS records fail closed with 403 in detail mode", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "127.0.0.0/8")

		var dialed atomic.Bool
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("127.0.0.1")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("should not dial")
			},
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=dual-record.evil&p=80&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.False(t, dialed.Load())
	})

	t.Run("legacy CIDR mode returns 500 with dial error when allowed IP refuses connection", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "127.0.0.0/8")
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
			},
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=allowed.test&p=12345", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var resp errorResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Contains(t, resp.Error, "connection refused")
	})

	t.Run("CIDR allow-list returns 403 when DNS lookup fails", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "10.0.0.0/8")

		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			},
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=secret.internal&p=80&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePingWithAnalyzer(rr, req, a)

		assert.Equal(t, http.StatusForbidden, rr.Code)
	})

	t.Run("disabled ping also blocks detail mode", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ENABLED", "false")

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=127.0.0.1&p=80&detail=true", nil)
		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusForbidden, rr.Code)
	})
}

func TestNormalizePingHost(t *testing.T) {
	tests := map[string]string{
		"[::1]":          "::1",
		"::1":            "::1",
		"[2001:db8::1]":  "2001:db8::1",
		"[fe80::1%eth0]": "fe80::1%eth0",
		"fe80::1%eth0":   "fe80::1%eth0",
		"127.0.0.1":      "127.0.0.1",
		"[127.0.0.1]":    "[127.0.0.1]", // only IPv6 literals are unwrapped
		"[not-an-ip]":    "[not-an-ip]",
		"[::1":           "[::1",
		"db.default.svc": "db.default.svc",
		"[]":             "[]",
		"":               "",
	}
	for in, want := range tests {
		assert.Equal(t, want, normalizePingHost(in), "input %q", in)
	}
}

func TestPingIPv6LiteralAllowListAndZoned(t *testing.T) {
	t.Run("bracketed YOSOY_PING_ALLOW=[::1] matches [::1], ::1, and 0:0::1", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "[::1]")
		ln, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback not available: %v", err)
		}
		defer ln.Close()
		_, port, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)

		for _, host := range []string{"[::1]", "::1", "0:0::1"} {
			q := url.QueryEscape(host)
			for _, extra := range []string{"", "&detail=true"} {
				req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h="+q+"&p="+port+extra, nil)
				rr := httptest.NewRecorder()
				ping(rr, req)
				assert.Equal(t, http.StatusOK, rr.Code, "host=%q extra=%q body=%s", host, extra, rr.Body.String())
			}
		}
	})

	t.Run("zoned IPv6 literals skip DNS, single-bracket dial target, and match host + CIDR allow-lists", func(t *testing.T) {
		for _, rawHost := range []string{"[fe80::1%eth0]", "fe80::1%eth0"} {
			for _, allowEnv := range []string{"", "[fe80::1%eth0]", "fe80::/10"} {
				t.Setenv("YOSOY_PING_ALLOW", allowEnv)

				var dnsCalled bool
				var dialedAddr string
				a := &pingAnalyzer{
					lookupIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
						dnsCalled = true
						return nil, errors.New("DNS must not be called for zoned IPv6 literal")
					},
					dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
						dialedAddr = address
						return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
					},
				}

				q := url.QueryEscape(rawHost)
				req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h="+q+"&p=80&detail=true", nil)
				rr := httptest.NewRecorder()
				handlePingWithAnalyzer(rr, req, a)

				assert.Equal(t, http.StatusInternalServerError, rr.Code, "rawHost=%q allow=%q", rawHost, allowEnv)
				assert.False(t, dnsCalled, "zoned IPv6 literal must skip DNS")
				assert.Equal(t, "[fe80::1%eth0]:80", dialedAddr)

				var report pingReport
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
				assert.Equal(t, "fe80::1%eth0", report.Target.Host)
				require.NotNil(t, report.DNS)
				assert.True(t, report.DNS.Skipped)
				assert.Equal(t, []string{"fe80::1%eth0"}, report.DNS.Addresses)
			}
		}
	})
}

func TestPingIPv6LiteralBracketedAndBare(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback not available: %v", err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	for _, host := range []string{"[::1]", "::1"} {
		q := url.QueryEscape(host)

		t.Run("legacy h="+host, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h="+q+"&p="+port, nil)
			rr := httptest.NewRecorder()
			ping(rr, req)
			assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.JSONEq(t, `{"message":"ping succeeded"}`, rr.Body.String())
		})

		t.Run("detail h="+host, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h="+q+"&p="+port+"&detail=true", nil)
			rr := httptest.NewRecorder()
			ping(rr, req)
			assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			var report pingReport
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
			assert.True(t, report.OK)
			assert.Equal(t, "::1", report.Target.Host)
			require.NotNil(t, report.DNS)
			assert.True(t, report.DNS.Skipped)
			require.Len(t, report.Connect, 1)
			assert.Equal(t, net.JoinHostPort("::1", port), report.Connect[0].Address)
		})

		t.Run("CIDR allow-list h="+host, func(t *testing.T) {
			t.Setenv("YOSOY_PING_ALLOW", "::1/128")
			for _, extra := range []string{"", "&detail=true"} {
				req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h="+q+"&p="+port+extra, nil)
				rr := httptest.NewRecorder()
				ping(rr, req)
				assert.Equal(t, http.StatusOK, rr.Code, "extra=%q body=%s", extra, rr.Body.String())
			}
		})
	}
}

func TestPingDetailConcurrentRace(t *testing.T) {
	now := time.Now()
	cert, pool := makeSelfSignedCert(
		t,
		"race.example.com",
		[]string{"race.example.com"},
		[]net.IP{net.ParseIP("127.0.0.1")},
		now.Add(-time.Hour),
		now.Add(48*time.Hour),
	)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
	}
	srv.StartTLS()
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	a := newDefaultPingAnalyzer()
	a.rootCAs = pool

	var wg sync.WaitGroup
	for i := range 20 {
		mode := i % 3
		wg.Go(func() {
			var q string
			switch mode {
			case 0:
				q = fmt.Sprintf("h=127.0.0.1&p=%s&detail=true", u.Port())
			case 1:
				q = fmt.Sprintf("h=127.0.0.1&p=%s&tls=true&sni=race.example.com", u.Port())
			default:
				q = fmt.Sprintf("h=127.0.0.1&p=%s&tls=true&sni=race.example.com&http=/healthz", u.Port())
			}
			req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?"+q, nil)
			rr := httptest.NewRecorder()
			handlePingWithAnalyzer(rr, req, a)

			assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			var report pingReport
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
			assert.True(t, report.OK)
		})
	}
	wg.Wait()
}
