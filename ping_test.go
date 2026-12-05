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
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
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
	assert.Equal(t, 5, info.Ndots)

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
		{"zero timeout", "h=127.0.0.1&p=80&t=0&detail=true", "timeout is invalid"},
		{"negative timeout", "h=127.0.0.1&p=80&t=-3&detail=true", "timeout is invalid"},
		{"timeout exceeds cap", "h=127.0.0.1&p=80&t=61&detail=true", "timeout exceeds maximum of 60 seconds"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?"+tc.query, nil)
			rr := httptest.NewRecorder()
			handlePing(rr, req, defaultPingAnalyzer)

			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Equal(t, "application/json; charset=utf-8", rr.Header().Get("Content-Type"))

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
	assert.Equal(t, "application/json; charset=utf-8", rr.Header().Get("Content-Type"))

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &raw))
	assert.Equal(t, map[string]any{"message": "ping succeeded"}, raw)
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
		assert.Equal(t, "application/json; charset=utf-8", rr.Header().Get("Content-Type"))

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
		Ndots:       5,
	}

	t.Run("dns not found", func(t *testing.T) {
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]net.IP, error) {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			},
			resolvConf: func() *pingResolverInfo { return k8sResolver },
			now:        time.Now,
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=missing.svc&p=5432&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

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
			lookupIP: func(ctx context.Context, network, host string) ([]net.IP, error) {
				return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
			},
			resolvConf: func() *pingResolverInfo { return k8sResolver },
			now:        time.Now,
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=db.prod.svc&p=5432&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.Equal(t, "dns", report.Stage)
		assert.Equal(t, "dns_timeout", report.Result)
		assert.Contains(t, report.Hint, "port 53")
	})

	t.Run("connect timeout (NetworkPolicy / security group drop)", func(t *testing.T) {
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("10.0.3.17")}, nil
			},
			lookupCNAME: func(ctx context.Context, host string) (string, error) {
				return "db.prod.svc.cluster.local.", nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: fakeTimeoutErr{"i/o timeout"}}
			},
			resolvConf: func() *pingResolverInfo { return k8sResolver },
			now:        time.Now,
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=db.prod.svc&p=5432&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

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
			lookupIP: func(ctx context.Context, network, host string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("192.0.2.1"), net.ParseIP("127.0.0.1")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if strings.HasPrefix(address, "192.0.2.1:") {
					return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.EHOSTUNREACH}
				}
				return realDialer.DialContext(ctx, network, address)
			},
			resolvConf: func() *pingResolverInfo { return k8sResolver },
			now:        time.Now,
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=multi.svc&p="+port+"&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

		assert.Equal(t, http.StatusOK, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.True(t, report.OK)
		assert.Equal(t, "connect", report.Stage)
		require.Len(t, report.Connect, 2)
		assert.Equal(t, "unreachable", report.Connect[0].Result)
		assert.Equal(t, "ok", report.Connect[1].Result)
	})

	t.Run("caps connect attempts at pingMaxConnectIPs", func(t *testing.T) {
		var ips []net.IP
		for i := 1; i <= 10; i++ {
			ips = append(ips, net.ParseIP(fmt.Sprintf("10.0.0.%d", i)))
		}
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]net.IP, error) {
				return ips, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
			},
			resolvConf: func() *pingResolverInfo { return nil },
			now:        time.Now,
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=many.svc&p=80&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		require.NotNil(t, report.DNS)
		assert.True(t, report.DNS.Truncated)
		assert.Len(t, report.DNS.Addresses, 10)
		assert.Len(t, report.Connect, pingMaxConnectIPs)
	})
}

func makeSelfSignedCert(t *testing.T, cn string, dnsNames []string, ips []net.IP, notBefore, notAfter time.Time) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)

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
		handlePing(rr, req, a)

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
		assert.GreaterOrEqual(t, report.TLS.Certificates[0].DaysUntilExp, 1)
	})

	t.Run("untrusted self-signed cert reports tls_verify_error AND still returns certs", func(t *testing.T) {
		a := newDefaultPingAnalyzer()
		a.rootCAs = x509.NewCertPool() // empty trust store

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=api.example.com", validPort), nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.False(t, report.OK)
		assert.Equal(t, "tls", report.Stage)
		assert.Equal(t, "tls_verify_error", report.Result)
		assert.Contains(t, report.Hint, "untrusted CA")
		require.NotNil(t, report.TLS)
		assert.False(t, report.TLS.Verified)
		assert.NotEmpty(t, report.TLS.VerifyError)
		require.Len(t, report.TLS.Certificates, 1)
		assert.Equal(t, "CN=api.example.com", report.TLS.Certificates[0].Subject)
	})

	t.Run("wrong SNI reports hostname mismatch AND still returns certs", func(t *testing.T) {
		a := newDefaultPingAnalyzer()
		a.rootCAs = validPool

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&tls=true&sni=wrong.example.com", validPort), nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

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

	t.Run("expired cert reports tls_verify_error with expired=true", func(t *testing.T) {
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
		handlePing(rr, req, a)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		var report pingReport
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
		assert.Equal(t, "tls_verify_error", report.Result)
		assert.Contains(t, report.Hint, "expired")
		require.NotNil(t, report.TLS)
		require.Len(t, report.TLS.Certificates, 1)
		assert.True(t, report.TLS.Certificates[0].Expired)
		assert.Less(t, report.TLS.Certificates[0].DaysUntilExp, 0)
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

func TestPingAllowListSingleResolutionNoRebinding(t *testing.T) {
	t.Run("CIDR allow-list resolves once and only dials allowed IPs", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "127.0.0.0/8")

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()
		_, port, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)

		var lookups atomic.Int32
		var dialed []string
		realDialer := &net.Dialer{}

		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]net.IP, error) {
				lookups.Add(1)
				// First IP is outside allow-list (e.g. cloud metadata); second is allowed.
				return []net.IP{net.ParseIP("169.254.169.254"), net.ParseIP("127.0.0.1")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialed = append(dialed, address)
				return realDialer.DialContext(ctx, network, address)
			},
			resolvConf: func() *pingResolverInfo { return nil },
			now:        time.Now,
		}

		// Detailed mode
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=rebind.test&p=%s&detail=true", port), nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, int32(1), lookups.Load(), "DNS must be resolved exactly once")
		assert.Equal(t, []string{"127.0.0.1:" + port}, dialed, "must never dial disallowed IP")

		// Legacy mode
		lookups.Store(0)
		dialed = nil
		reqLegacy := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=rebind.test&p=%s", port), nil)
		rrLegacy := httptest.NewRecorder()
		handlePing(rrLegacy, reqLegacy, a)

		assert.Equal(t, http.StatusOK, rrLegacy.Code)
		assert.Equal(t, int32(1), lookups.Load())
		assert.Equal(t, []string{"127.0.0.1:" + port}, dialed)
	})

	t.Run("CIDR allow-list rejects disallowed host without dialing", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "10.0.0.0/8")

		var dialed bool
		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("169.254.169.254")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialed = true
				return nil, errors.New("should not dial")
			},
			resolvConf: func() *pingResolverInfo { return nil },
			now:        time.Now,
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=metadata.internal&p=80&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.False(t, dialed)
	})

	t.Run("CIDR allow-list returns 403 when DNS lookup fails", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "10.0.0.0/8")

		a := &pingAnalyzer{
			lookupIP: func(ctx context.Context, network, host string) ([]net.IP, error) {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			},
			resolvConf: func() *pingResolverInfo { return nil },
			now:        time.Now,
		}

		req := httptest.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=secret.internal&p=80&detail=true", nil)
		rr := httptest.NewRecorder()
		handlePing(rr, req, a)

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

func TestPingDetailConcurrentRace(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s&detail=true", port), nil)
			rr := httptest.NewRecorder()
			ping(rr, req)
			assert.Equal(t, http.StatusOK, rr.Code)
		}()
	}
	wg.Wait()
}
