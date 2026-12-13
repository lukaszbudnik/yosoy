package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPingEndpointEnabledFlags(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	tests := []struct {
		name     string
		envVal   string
		unset    bool
		wantCode int
		wantErr  string
	}{
		{name: "unset allows ping", unset: true, wantCode: http.StatusOK},
		{name: "true allows ping", envVal: "true", wantCode: http.StatusOK},
		{name: "1 allows ping", envVal: "1", wantCode: http.StatusOK},
		{name: "false disables ping", envVal: "false", wantCode: http.StatusForbidden, wantErr: "ping endpoint is disabled"},
		{name: "FALSE disables ping", envVal: "FALSE", wantCode: http.StatusForbidden, wantErr: "ping endpoint is disabled"},
		{name: "whitespace false disables ping", envVal: " false ", wantCode: http.StatusForbidden, wantErr: "ping endpoint is disabled"},
		{name: "0 disables ping", envVal: "0", wantCode: http.StatusForbidden, wantErr: "ping endpoint is disabled"},
		{name: "no disables ping", envVal: "no", wantCode: http.StatusForbidden, wantErr: "ping endpoint is disabled"},
		{name: "off disables ping", envVal: "off", wantCode: http.StatusForbidden, wantErr: "ping endpoint is disabled"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unset {
				t.Setenv("YOSOY_PING_ENABLED", "")
			} else {
				t.Setenv("YOSOY_PING_ENABLED", tc.envVal)
			}

			req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s", port), nil)
			require.NoError(t, err)

			rr := httptest.NewRecorder()
			ping(rr, req)

			assert.Equal(t, tc.wantCode, rr.Code)
			assert.Equal(t, jsonContentType, rr.Header().Get("Content-Type"))
			if tc.wantErr != "" {
				var resp errorResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
				assert.Equal(t, tc.wantErr, resp.Error)
			} else {
				var resp successResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
				assert.Equal(t, "ping succeeded", resp.Message)
			}
		})
	}

	t.Run("YOSOY_PING_ENABLED=false takes precedence over YOSOY_PING_ALLOW=*", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ENABLED", "false")
		t.Setenv("YOSOY_PING_ALLOW", "*")

		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s", port), nil)
		require.NoError(t, err)

		rr := httptest.NewRecorder()
		ping(rr, req)

		assert.Equal(t, http.StatusForbidden, rr.Code)
		var resp errorResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, "ping endpoint is disabled", resp.Error)
	})
}

func TestPingValidationBeforeAllowList(t *testing.T) {
	for _, allow := range []string{"10.0.0.0/8", "10.0.0.0/8,", "api.internal, "} {
		t.Run("allow="+allow, func(t *testing.T) {
			t.Setenv("YOSOY_PING_ALLOW", allow)

			var lookups atomic.Int32
			dialer := &pingDialer{
				lookupNetIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
					lookups.Add(1)
					return nil, errors.New("lookup must not run for invalid params")
				},
				dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
					return nil, errors.New("dial must not run for invalid params")
				},
			}

			for _, tc := range []struct {
				query   string
				wantErr string
			}{
				{query: "p=80", wantErr: "hostname is empty"},
				{query: "h=api.internal", wantErr: "port is empty"},
				{query: "h=api.internal&p=80&t=invalid", wantErr: "timeout is invalid"},
				{query: "h=api.internal&p=80&t=0", wantErr: "timeout is invalid"},
				{query: "h=api.internal&p=80&t=-2", wantErr: "timeout is invalid"},
			} {
				req, err := http.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?"+tc.query, nil)
				require.NoError(t, err)
				rr := httptest.NewRecorder()
				handlePing(rr, req, dialer)

				assert.Equal(t, http.StatusBadRequest, rr.Code, tc.query)
				assert.Equal(t, jsonContentType, rr.Header().Get("Content-Type"))
				var resp errorResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
				assert.Equal(t, tc.wantErr, resp.Error)
			}
			assert.Equal(t, int32(0), lookups.Load())
		})
	}
}

func TestPingAllowListHostnameAndWildcard(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	realDialer := &net.Dialer{}

	t.Run("exact host match normalizes case, whitespace, empty tokens, and trailing dots", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", " allowed.local , , [::1] , ")

		var dialedCount atomic.Int32
		dialer := &pingDialer{
			lookupNetIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return nil, errors.New("exact host allow-list should not fall back to DNS")
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialedCount.Add(1)
				return realDialer.DialContext(ctx, network, "127.0.0.1:"+port)
			},
		}

		for _, allowedHost := range []string{"allowed.local", "ALLOWED.LOCAL.", "::1", "[::1]", "0:0::1"} {
			req, err := http.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h="+url.QueryEscape(allowedHost)+"&p="+port, nil)
			require.NoError(t, err)
			rr := httptest.NewRecorder()
			handlePing(rr, req, dialer)

			assert.Equal(t, http.StatusOK, rr.Code, "host=%q body=%s", allowedHost, rr.Body.String())
			assert.Equal(t, jsonContentType, rr.Header().Get("Content-Type"))
		}

		beforeDisallowed := dialedCount.Load()
		reqDenied, err := http.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=evil.com&p="+port, nil)
		require.NoError(t, err)
		rrDenied := httptest.NewRecorder()
		handlePing(rrDenied, reqDenied, dialer)

		assert.Equal(t, http.StatusForbidden, rrDenied.Code)
		assert.Equal(t, beforeDisallowed, dialedCount.Load(), "disallowed host must never dial")
		var resp errorResponse
		require.NoError(t, json.Unmarshal(rrDenied.Body.Bytes(), &resp))
		assert.Equal(t, "target not in allow-list", resp.Error)
	})

	t.Run("wildcard * permits any target", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "*")
		dialer := &pingDialer{
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return realDialer.DialContext(ctx, network, "127.0.0.1:"+port)
			},
		}

		req, err := http.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=any.host.local&p="+port, nil)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		handlePing(rr, req, dialer)

		assert.Equal(t, http.StatusOK, rr.Code)
	})

	t.Run("invalid CIDR alone fails closed", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "not-a-cidr/99")

		var dialed atomic.Bool
		dialer := &pingDialer{
			lookupNetIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("must not dial")
			},
		}

		req, err := http.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=127.0.0.1&p="+port, nil)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		handlePing(rr, req, dialer)

		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.False(t, dialed.Load())
	})
}

func TestPingAllowListCIDRHermeticAndSSRFHardening(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	realDialer := &net.Dialer{}

	t.Run("hermetic local CIDR allows 127.0.0.1 (200) and rejects 10.0.0.1 (403)", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "127.0.0.0/8")

		reqOK, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=127.0.0.1&p=%s", port), nil)
		require.NoError(t, err)
		rrOK := httptest.NewRecorder()
		ping(rrOK, reqOK)
		assert.Equal(t, http.StatusOK, rrOK.Code)
		assert.Equal(t, jsonContentType, rrOK.Header().Get("Content-Type"))

		reqDenied, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=10.0.0.1&p=%s", port), nil)
		require.NoError(t, err)
		rrDenied := httptest.NewRecorder()
		ping(rrDenied, reqDenied)
		assert.Equal(t, http.StatusForbidden, rrDenied.Code)
		assert.Equal(t, jsonContentType, rrDenied.Header().Get("Content-Type"))
	})

	t.Run("single DNS lookup across multiple CIDRs and pinned-IP dial prevents rebinding", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "10.0.0.0/8,172.16.0.0/12,127.0.0.0/8")

		var lookups atomic.Int32
		var gotLookupNet, dialedAddr string
		dialer := &pingDialer{
			lookupNetIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				lookups.Add(1)
				gotLookupNet = network
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialedAddr = address
				return realDialer.DialContext(ctx, network, address)
			},
		}

		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://example.org/_/yosoy/ping?h=rebind.internal&p=%s&n=tcp4", port), nil)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		handlePing(rr, req, dialer)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, int32(1), lookups.Load(), "must resolve once regardless of CIDR count")
		assert.Equal(t, "ip4", gotLookupNet)
		assert.Equal(t, "127.0.0.1:"+port, dialedAddr, "must dial pinned IP rather than re-resolving hostname")
	})

	t.Run("mixed allowed + disallowed DNS records fail closed with 403 and zero dials", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "127.0.0.0/8")

		var dialed atomic.Bool
		dialer := &pingDialer{
			lookupNetIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("169.254.169.254")}, nil
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("must not dial when any resolved IP is outside allow-list")
			},
		}

		req, err := http.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=dual-record.evil&p=80", nil)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		handlePing(rr, req, dialer)

		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.False(t, dialed.Load())
	})

	t.Run("unresolvable or all-disallowed host returns 403 fail-closed with zero dials", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "10.0.0.0/8")

		for _, tc := range []struct {
			name string
			ips  []netip.Addr
			err  error
		}{
			{name: "all disallowed", ips: []netip.Addr{netip.MustParseAddr("169.254.169.254")}},
			{name: "dns failure", err: &net.DNSError{Err: "no such host", Name: "missing.internal", IsNotFound: true}},
			{name: "empty dns response"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var dialed atomic.Bool
				dialer := &pingDialer{
					lookupNetIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
						return tc.ips, tc.err
					},
					dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
						dialed.Store(true)
						return nil, errors.New("must not dial")
					},
				}

				req, err := http.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h=target.internal&p=80", nil)
				require.NoError(t, err)
				rr := httptest.NewRecorder()
				handlePing(rr, req, dialer)

				assert.Equal(t, http.StatusForbidden, rr.Code)
				assert.False(t, dialed.Load())
			})
		}
	})

	t.Run("IPv6 CIDR and zoned IPv6 literal matching", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "::1/128,fe80::/10")

		var dnsCalled atomic.Bool
		var dialedAddrs []string
		dialer := &pingDialer{
			lookupNetIP: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
				dnsCalled.Store(true)
				return nil, errors.New("IP literal must skip DNS")
			},
			dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialedAddrs = append(dialedAddrs, address)
				return realDialer.DialContext(ctx, "tcp", "127.0.0.1:"+port)
			},
		}

		for _, h := range []string{"[::1]", "::1", "[fe80::1%eth0]", "fe80::1%eth0"} {
			req, err := http.NewRequest(http.MethodGet, "http://example.org/_/yosoy/ping?h="+url.QueryEscape(h)+"&p="+port, nil)
			require.NoError(t, err)
			rr := httptest.NewRecorder()
			handlePing(rr, req, dialer)

			assert.Equal(t, http.StatusOK, rr.Code, "host=%q body=%s", h, rr.Body.String())
		}
		assert.False(t, dnsCalled.Load())
		assert.Equal(t, []string{
			"[::1]:" + port,
			"[::1]:" + port,
			"[fe80::1%eth0]:" + port,
			"[fe80::1%eth0]:" + port,
		}, dialedAddrs)
	})

	t.Run("request cancellation aborts blocked DNS lookup", func(t *testing.T) {
		t.Setenv("YOSOY_PING_ALLOW", "10.0.0.0/8")

		ctx, cancel := context.WithCancel(context.Background())
		dialer := &pingDialer{
			lookupNetIP: func(lookupCtx context.Context, network, host string) ([]netip.Addr, error) {
				cancel()
				<-lookupCtx.Done()
				return nil, lookupCtx.Err()
			},
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.org/_/yosoy/ping?h=slow.dns&p=80&t=30", nil)
		require.NoError(t, err)
		rr := httptest.NewRecorder()

		start := time.Now()
		handlePing(rr, req, dialer)
		assert.Less(t, time.Since(start), time.Second)
		assert.Equal(t, http.StatusForbidden, rr.Code)
	})
}
