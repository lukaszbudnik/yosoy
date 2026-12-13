package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	PING_DEFAULT_TIMEOUT           = 10
	PING_DEFAULT_NETWORK           = "tcp"
	pingMaxTimeoutSeconds          = 60
	pingMaxConnectIPs              = 8
	pingMaxReportedIPs             = 32
	pingResolvConfPath             = "/etc/resolv.conf"
	pingMaxHTTPHeaders             = 32
	pingMaxHTTPHeaderValueLen      = 512
	pingMaxHTTPResponseHeaderBytes = 64 * 1024
)

var sensitiveHTTPHeaders = map[string]bool{
	"Set-Cookie":          true,
	"Authorization":       true,
	"Proxy-Authorization": true,
	"Www-Authenticate":    true,
	"Proxy-Authenticate":  true,
}

type pingTarget struct {
	Host    string `json:"host"`
	Port    string `json:"port"`
	Network string `json:"network"`
	TLS     bool   `json:"tls,omitempty"`
	SNI     string `json:"sni,omitempty"`
	HTTP    string `json:"http,omitempty"`
}

type pingResolverInfo struct {
	Nameservers []string `json:"nameservers,omitempty"`
	Search      []string `json:"search,omitempty"`
	Ndots       *int     `json:"ndots,omitempty"`
}

type pingDNSResult struct {
	Skipped    bool              `json:"skipped,omitempty"`
	DurationMs int64             `json:"durationMs"`
	Addresses  []string          `json:"addresses,omitempty"`
	Truncated  bool              `json:"truncated,omitempty"`
	CNAME      string            `json:"cname,omitempty"`
	Resolver   *pingResolverInfo `json:"resolver,omitempty"`
	Result     string            `json:"result"`
	Error      string            `json:"error,omitempty"`
}

type pingConnAttempt struct {
	Address    string `json:"address"`
	LocalAddr  string `json:"localAddr,omitempty"`
	RemoteAddr string `json:"remoteAddr,omitempty"`
	DurationMs int64  `json:"durationMs"`
	Result     string `json:"result"`
	Error      string `json:"error,omitempty"`
}

type pingCertInfo struct {
	Subject      string    `json:"subject"`
	Issuer       string    `json:"issuer"`
	DNSNames     []string  `json:"dnsNames,omitempty"`
	IPAddresses  []string  `json:"ipAddresses,omitempty"`
	NotBefore    time.Time `json:"notBefore"`
	NotAfter     time.Time `json:"notAfter"`
	Expired      bool      `json:"expired"`
	NotYetValid  bool      `json:"notYetValid,omitempty"`
	DaysUntilExp int       `json:"daysUntilExpiry"`
	IsCA         bool      `json:"isCA,omitempty"`
}

type pingTLSResult struct {
	ServerName         string         `json:"serverName"`
	DurationMs         int64          `json:"durationMs"`
	Version            string         `json:"version,omitempty"`
	CipherSuite        string         `json:"cipherSuite,omitempty"`
	NegotiatedProtocol string         `json:"negotiatedProtocol,omitempty"`
	Verified           bool           `json:"verified"`
	Certificates       []pingCertInfo `json:"certificates,omitempty"`
	Result             string         `json:"result"`
	Error              string         `json:"error,omitempty"`
}

type pingHTTPResult struct {
	Method     string              `json:"method"`
	URL        string              `json:"url"`
	Host       string              `json:"host,omitempty"`
	Proto      string              `json:"proto,omitempty"`
	StatusCode int                 `json:"statusCode,omitempty"`
	Status     string              `json:"status,omitempty"`
	Headers    map[string][]string `json:"headers,omitempty"`
	DurationMs int64               `json:"durationMs"`
	TTFBMs     *int64              `json:"ttfbMs,omitempty"`
	Result     string              `json:"result"`
	Error      string              `json:"error,omitempty"`
}

type pingReport struct {
	Target           pingTarget        `json:"target"`
	OK               bool              `json:"ok"`
	Stage            string            `json:"stage"`
	Result           string            `json:"result"`
	Hint             string            `json:"hint,omitempty"`
	Error            string            `json:"error,omitempty"`
	DurationMs       int64             `json:"durationMs"`
	DNS              *pingDNSResult    `json:"dns,omitempty"`
	Connect          []pingConnAttempt `json:"connect,omitempty"`
	ConnectTruncated bool              `json:"connectTruncated,omitempty"`
	TLS              *pingTLSResult    `json:"tls,omitempty"`
	HTTP             *pingHTTPResult   `json:"http,omitempty"`
}

func (r *pingReport) fail(stage, result, hint, errMsg string) {
	r.OK = false
	r.Stage = stage
	r.Result = result
	r.Hint = hint
	r.Error = errMsg
}

type stageFailure struct {
	class string
	hint  string
	err   error
}

type pingOptions struct {
	Host     string
	Port     string
	Network  string
	Timeout  time.Duration
	TLS      bool
	SNI      string
	HTTPPath string
}

type pingAnalyzer struct {
	lookupIP    func(ctx context.Context, network, host string) ([]netip.Addr, error)
	lookupCNAME func(ctx context.Context, host string) (string, error)
	dialContext func(ctx context.Context, network, address string) (net.Conn, error)
	resolvConf  func() *pingResolverInfo
	rootCAs     *x509.CertPool
	now         func() time.Time
}

func newDefaultPingAnalyzer() *pingAnalyzer {
	resolver := net.DefaultResolver
	dialer := &net.Dialer{}
	return &pingAnalyzer{
		lookupIP:    resolver.LookupNetIP,
		lookupCNAME: resolver.LookupCNAME,
		dialContext: dialer.DialContext,
		resolvConf:  readSystemResolvConf,
		now:         time.Now,
	}
}

var defaultPingAnalyzer = newDefaultPingAnalyzer()

func analyzerFromDialer(dialer *pingDialer) *pingAnalyzer {
	if dialer == nil {
		return defaultPingAnalyzer
	}
	return &pingAnalyzer{
		lookupIP:    dialer.lookupNetIP,
		dialContext: dialer.dialContext,
		resolvConf:  readSystemResolvConf,
		now:         time.Now,
	}
}

func ping(w http.ResponseWriter, req *http.Request) {
	handlePingWithAnalyzer(w, req, defaultPingAnalyzer)
}

func handlePing(w http.ResponseWriter, req *http.Request, dialer *pingDialer) {
	handlePingWithAnalyzer(w, req, analyzerFromDialer(dialer))
}

func handlePingWithAnalyzer(w http.ResponseWriter, req *http.Request, analyzer *pingAnalyzer) {
	if !isPingEnabled() {
		writeJSON(w, http.StatusForbidden, &errorResponse{"ping endpoint is disabled"})
		return
	}

	opts, detailMode, badReqMsg := parsePingRequest(req)
	if badReqMsg != "" {
		writeJSON(w, http.StatusBadRequest, &errorResponse{badReqMsg})
		return
	}

	allow := parsePingAllowList(os.Getenv("YOSOY_PING_ALLOW"))

	if detailMode {
		report, forbidden := analyzer.analyze(req.Context(), opts, allow)
		if forbidden {
			writeJSON(w, http.StatusForbidden, &errorResponse{"target not in allow-list"})
			return
		}
		if !report.OK {
			writeJSON(w, http.StatusInternalServerError, report)
			return
		}
		writeJSON(w, http.StatusOK, report)
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), opts.Timeout)
	defer cancel()

	// Legacy mode with CIDR allow-list: resolve once, require all resolved IPs inside allow-list, and dial pinned IPs.
	if allow.configured && !allow.hostAllowed(opts.Host) {
		addrs, _, forbidden, _ := analyzer.resolveTargets(ctx, opts.Host, opts.Network, allow, false)
		if forbidden || len(addrs) == 0 {
			writeJSON(w, http.StatusForbidden, &errorResponse{"target not in allow-list"})
			return
		}
		conn, _, _, fail := analyzer.dialAddrs(ctx, addrs, opts.Network, opts.Port, false)
		if fail != nil {
			writeJSON(w, http.StatusInternalServerError, &errorResponse{fail.err.Error()})
			return
		}
		conn.Close()
		writeJSON(w, http.StatusOK, &successResponse{"ping succeeded"})
		return
	}

	// Legacy unrestricted or exact-host allow-list mode: honor req.Context() cancellation via analyzer.dialContext.
	conn, err := analyzer.dialContext(ctx, opts.Network, net.JoinHostPort(opts.Host, opts.Port))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, &errorResponse{err.Error()})
		return
	}
	conn.Close()
	writeJSON(w, http.StatusOK, &successResponse{"ping succeeded"})
}

func parsePingRequest(req *http.Request) (opts pingOptions, detailMode bool, errMsg string) {
	query := req.URL.Query()
	hostname := normalizePingHost(query.Get("h"))
	port := query.Get("p")
	network := query.Get("n")
	timeoutString := query.Get("t")
	detailString := query.Get("detail")
	tlsString := query.Get("tls")
	sni := strings.TrimSpace(query.Get("sni"))
	httpPath := query.Get("http")
	var timeout int64 = PING_DEFAULT_TIMEOUT

	if hostname == "" {
		return opts, false, "hostname is empty"
	}
	if port == "" {
		return opts, false, "port is empty"
	}
	if timeoutString != "" {
		timeoutInt, err := strconv.ParseInt(timeoutString, 10, 64)
		if err != nil || timeoutInt <= 0 {
			return opts, false, "timeout is invalid"
		}
		if timeoutInt > pingMaxTimeoutSeconds {
			return opts, false, fmt.Sprintf("timeout exceeds maximum of %d seconds", pingMaxTimeoutSeconds)
		}
		timeout = timeoutInt
	}

	detail, ok := parseBoolQueryParam(detailString)
	if !ok {
		return opts, false, "detail is invalid"
	}
	useTLS, ok := parseBoolQueryParam(tlsString)
	if !ok {
		return opts, false, "tls is invalid"
	}
	if useTLS || httpPath != "" {
		detail = true
	}

	if network == "" {
		network = PING_DEFAULT_NETWORK
	}

	if sni != "" && !useTLS {
		return opts, false, "sni requires tls=true"
	}
	if useTLS && !isTCPNetwork(network) {
		return opts, false, "tls requires a tcp network"
	}
	if httpPath != "" {
		if !strings.HasPrefix(httpPath, "/") || strings.HasPrefix(httpPath, "//") {
			return opts, false, "http path must start with a single '/'"
		}
		if strings.ContainsAny(httpPath, "\r\n") {
			return opts, false, "http path is invalid"
		}
		if _, err := url.ParseRequestURI(httpPath); err != nil {
			return opts, false, "http path is invalid"
		}
		if !isTCPNetwork(network) {
			return opts, false, "http requires a tcp network"
		}
	}

	return pingOptions{
		Host:     hostname,
		Port:     port,
		Network:  network,
		Timeout:  time.Duration(timeout) * time.Second,
		TLS:      useTLS,
		SNI:      sni,
		HTTPPath: httpPath,
	}, detail, ""
}

func (a *pingAnalyzer) currentTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *pingAnalyzer) readResolvConf() *pingResolverInfo {
	if a.resolvConf != nil {
		return a.resolvConf()
	}
	return nil
}

func stripIPv6Zone(host string) string {
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() != "" {
		return addr.WithZone("").String()
	}
	return host
}

func parseBoolQueryParam(raw string) (val bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false", "0", "no", "off":
		return false, true
	case "true", "1", "yes", "on":
		return true, true
	default:
		return false, false
	}
}

func isTCPNetwork(network string) bool {
	return network == "tcp" || network == "tcp4" || network == "tcp6"
}

func isUDPNetwork(network string) bool {
	return network == "udp" || network == "udp4" || network == "udp6"
}

func isSupportedDetailNetwork(network string) bool {
	return isTCPNetwork(network) || isUDPNetwork(network)
}

func readSystemResolvConf() *pingResolverInfo {
	f, err := os.Open(pingResolvConfPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	return parseResolvConf(f)
}

func parseResolvConf(r io.Reader) *pingResolverInfo {
	info := &pingResolverInfo{}
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if idx := strings.IndexAny(line, "#;"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "nameserver":
			info.Nameservers = append(info.Nameservers, fields[1])
		case "search":
			info.Search = append(info.Search, fields[1:]...)
		case "options":
			for _, opt := range fields[1:] {
				if strings.HasPrefix(opt, "ndots:") {
					if n, err := strconv.Atoi(strings.TrimPrefix(opt, "ndots:")); err == nil && n >= 0 {
						nVal := n
						info.Ndots = &nVal
					}
				}
			}
		}
	}
	if len(info.Nameservers) == 0 && len(info.Search) == 0 && info.Ndots == nil {
		return nil
	}
	return info
}

func (a *pingAnalyzer) resolveTargets(
	ctx context.Context,
	host, network string,
	allow pingAllowList,
	collectDetails bool,
) (addrs []netip.Addr, dnsRes *pingDNSResult, forbidden bool, fail *stageFailure) {
	hostMatched := allow.hostAllowed(host)

	// If allow-list is configured, neither exact host nor CIDR entries can permit this host.
	if allow.configured && !hostMatched && len(allow.cidrs) == 0 {
		return nil, nil, true, nil
	}

	if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
		addrs = []netip.Addr{literal}
		if allow.configured && !hostMatched && !allow.allAddrsAllowed(addrs) {
			return nil, nil, true, nil
		}
		if collectDetails {
			dnsRes = &pingDNSResult{
				Skipped:    true,
				DurationMs: 0,
				Addresses:  []string{literal.String()},
				Result:     "ok",
			}
		}
		return addrs, dnsRes, false, nil
	}

	var resolverInfo *pingResolverInfo
	if collectDetails {
		resolverInfo = a.readResolvConf()
	}

	dnsStart := a.currentTime()
	resolved, lookupErr := a.lookupIP(ctx, lookupNetworkFor(network), host)
	dnsDur := a.currentTime().Sub(dnsStart).Milliseconds()

	if lookupErr == nil {
		resolved = dedupeAddrs(resolved)
		if allow.configured && !hostMatched && !allow.allAddrsAllowed(resolved) {
			return nil, nil, true, nil
		}
		if len(resolved) == 0 {
			lookupErr = &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
	}

	if lookupErr != nil {
		// When access is gated strictly by CIDR allow-list, fail closed with 403 without leaking DNS details.
		if allow.configured && !hostMatched {
			return nil, nil, true, nil
		}
		resClass, hint := classifyDNSError(lookupErr)
		if collectDetails {
			dnsRes = &pingDNSResult{
				DurationMs: dnsDur,
				Resolver:   resolverInfo,
				Result:     resClass,
				Error:      lookupErr.Error(),
			}
		}
		return nil, dnsRes, false, &stageFailure{class: resClass, hint: hint, err: lookupErr}
	}

	if !collectDetails {
		return resolved, nil, false, nil
	}

	var cname string
	if a.lookupCNAME != nil {
		cnameCtx, cnameCancel := bestEffortSubContext(ctx, time.Second)
		if c, cErr := a.lookupCNAME(cnameCtx, host); cErr == nil && c != "" {
			normHost := strings.TrimSuffix(strings.ToLower(host), ".")
			normCNAME := strings.TrimSuffix(strings.ToLower(c), ".")
			if normCNAME != normHost {
				cname = c
			}
		}
		cnameCancel()
	}

	addrStrings := make([]string, 0, min(len(resolved), pingMaxReportedIPs))
	for i, addr := range resolved {
		if i >= pingMaxReportedIPs {
			break
		}
		addrStrings = append(addrStrings, addr.String())
	}

	return resolved, &pingDNSResult{
		DurationMs: dnsDur,
		Addresses:  addrStrings,
		Truncated:  len(resolved) > pingMaxReportedIPs,
		CNAME:      cname,
		Resolver:   resolverInfo,
		Result:     "ok",
	}, false, nil
}

func (a *pingAnalyzer) dialAddrs(
	ctx context.Context,
	addrs []netip.Addr,
	network, port string,
	recordAttempts bool,
) (conn net.Conn, attempts []pingConnAttempt, connectTruncated bool, fail *stageFailure) {
	maxAttempts := min(len(addrs), pingMaxConnectIPs)
	var lastFail *stageFailure

	for i := 0; i < maxAttempts; i++ {
		addr := net.JoinHostPort(addrs[i].String(), port)

		attemptCtx, attemptCancel := attemptContext(ctx, maxAttempts-i)
		dialStart := a.currentTime()
		c, dialErr := a.dialContext(attemptCtx, network, addr)
		dialDur := a.currentTime().Sub(dialStart).Milliseconds()
		attemptCancel()

		if dialErr != nil {
			errClass, hint := classifyConnectError(dialErr)
			if recordAttempts {
				attempts = append(attempts, pingConnAttempt{
					Address:    addr,
					DurationMs: dialDur,
					Result:     errClass,
					Error:      dialErr.Error(),
				})
			}
			lastFail = &stageFailure{class: errClass, hint: hint, err: dialErr}
			if ctx.Err() != nil {
				break
			}
			continue
		}

		if recordAttempts {
			attempt := pingConnAttempt{
				Address:    addr,
				DurationMs: dialDur,
				Result:     "ok",
			}
			if c.LocalAddr() != nil {
				attempt.LocalAddr = c.LocalAddr().String()
			}
			if c.RemoteAddr() != nil {
				attempt.RemoteAddr = c.RemoteAddr().String()
			}
			attempts = append(attempts, attempt)
		}
		return c, attempts, false, nil
	}

	return nil, attempts, len(addrs) > pingMaxConnectIPs && ctx.Err() == nil, lastFail
}

func (a *pingAnalyzer) probeTLS(ctx context.Context, conn net.Conn, sni string) (*tls.Conn, *pingTLSResult, *stageFailure) {
	// Ownership of conn transfers to tlsConn.
	tlsStart := a.currentTime()
	tlsCfg := &tls.Config{
		ServerName:         sni,
		NextProtos:         []string{"h2", "http/1.1"},
		InsecureSkipVerify: true, // Explicit x509 verification is executed immediately after handshake below.
	}
	tlsConn := tls.Client(conn, tlsCfg)

	hsErr := tlsConn.HandshakeContext(ctx)
	tlsDur := a.currentTime().Sub(tlsStart).Milliseconds()

	if hsErr != nil {
		tlsConn.Close()
		errClass, hint := classifyTLSHandshakeError(hsErr)
		return nil, &pingTLSResult{
			ServerName: sni,
			DurationMs: tlsDur,
			Verified:   false,
			Result:     errClass,
			Error:      hsErr.Error(),
		}, &stageFailure{class: errClass, hint: hint, err: hsErr}
	}

	cs := tlsConn.ConnectionState()
	now := a.currentTime()
	certs := extractCertInfos(cs.PeerCertificates, now)

	tlsRes := &pingTLSResult{
		ServerName:         sni,
		DurationMs:         tlsDur,
		Version:            tls.VersionName(cs.Version),
		CipherSuite:        tls.CipherSuiteName(cs.CipherSuite),
		NegotiatedProtocol: cs.NegotiatedProtocol,
		Certificates:       certs,
	}

	verifyErr := verifyPeerCertificates(cs.PeerCertificates, sni, a.rootCAs, now)
	if verifyErr != nil {
		tlsConn.Close()
		errClass, hint := classifyTLSVerifyError(verifyErr)
		tlsRes.Verified = false
		tlsRes.Result = errClass
		tlsRes.Error = verifyErr.Error()
		return nil, tlsRes, &stageFailure{class: errClass, hint: hint, err: verifyErr}
	}

	tlsRes.Verified = true
	tlsRes.Result = "ok"
	return tlsConn, tlsRes, nil
}

func formatHostPort(host, port, defaultPort string) string {
	if port == defaultPort {
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			return "[" + host + "]"
		}
		return host
	}
	return net.JoinHostPort(host, port)
}

func buildHTTPTarget(opts pingOptions, sni string) (urlStr, hostHeader string, err error) {
	parsedPath, err := url.ParseRequestURI(opts.HTTPPath)
	if err != nil {
		return "", "", err
	}

	scheme := "http"
	defaultPort := "80"
	if opts.TLS {
		scheme = "https"
		defaultPort = "443"
	}

	rawHost := opts.Host
	if sni != "" {
		rawHost = sni
	}

	hostForHeader := stripIPv6Zone(rawHost)
	hostHeader = formatHostPort(hostForHeader, opts.Port, defaultPort)
	parsedPath.Scheme = scheme
	parsedPath.Host = formatHostPort(rawHost, opts.Port, defaultPort)

	return parsedPath.String(), hostHeader, nil
}

func sanitizeHTTPHeaders(src http.Header) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	keys := make([]string, 0, len(src))
	for k := range src {
		if sensitiveHTTPHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	if len(keys) > pingMaxHTTPHeaders {
		keys = keys[:pingMaxHTTPHeaders]
	}
	out := make(map[string][]string, len(keys))
	for _, k := range keys {
		vals := src[k]
		copied := make([]string, len(vals))
		for i, v := range vals {
			if len(v) > pingMaxHTTPHeaderValueLen {
				v = v[:pingMaxHTTPHeaderValueLen-3] + "..."
			}
			copied[i] = v
		}
		out[k] = copied
	}
	return out
}

func (a *pingAnalyzer) probeHTTP(ctx context.Context, conn net.Conn, opts pingOptions, sni string) (*pingHTTPResult, string, *stageFailure) {
	targetURL, hostHeader, buildErr := buildHTTPTarget(opts, sni)
	if buildErr != nil {
		conn.Close()
		res := &pingHTTPResult{
			Method: http.MethodGet,
			URL:    opts.HTTPPath,
			Result: "http_error",
			Error:  buildErr.Error(),
		}
		return res, "", &stageFailure{class: "http_error", hint: "HTTP target URL is invalid", err: buildErr}
	}

	var usedConn atomic.Bool
	singleConn := func(context.Context, string, string) (net.Conn, error) {
		if !usedConn.CompareAndSwap(false, true) {
			return nil, errors.New("unexpected additional dial during HTTP probe")
		}
		return conn, nil
	}

	tr := &http.Transport{
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: pingMaxHTTPResponseHeaderBytes,
		ForceAttemptHTTP2:      true,
		Proxy:                  nil,
	}
	if opts.TLS {
		tr.DialTLSContext = singleConn
	} else {
		tr.DialContext = singleConn
	}
	defer conn.Close()
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	httpStart := a.currentTime()
	var ttfbMs atomic.Int64
	var gotTTFB atomic.Bool
	trace := &httptrace.ClientTrace{
		GotFirstResponseByte: func() {
			ttfbMs.Store(a.currentTime().Sub(httpStart).Milliseconds())
			gotTTFB.Store(true)
		},
	}

	req, reqErr := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, targetURL, nil)
	if reqErr != nil {
		res := &pingHTTPResult{
			Method: http.MethodGet,
			URL:    targetURL,
			Host:   hostHeader,
			Result: "http_error",
			Error:  reqErr.Error(),
		}
		return res, "", &stageFailure{class: "http_error", hint: "Failed to build HTTP request", err: reqErr}
	}
	req.Host = hostHeader

	resp, doErr := client.Do(req)
	httpDur := a.currentTime().Sub(httpStart).Milliseconds()
	if doErr != nil {
		errClass, hint := classifyHTTPError(doErr)
		res := &pingHTTPResult{
			Method:     http.MethodGet,
			URL:        targetURL,
			Host:       hostHeader,
			DurationMs: httpDur,
			Result:     errClass,
			Error:      doErr.Error(),
		}
		return res, "", &stageFailure{class: errClass, hint: hint, err: doErr}
	}
	defer resp.Body.Close()

	var hint string
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		hint = "Redirect response received (redirects are not followed to preserve allow-list boundaries)"
	} else if resp.StatusCode >= 500 {
		hint = "Target returned HTTP 5xx server error: network path reached the server/proxy; inspect proxy headers and upstream health"
	}

	var ttfbPtr *int64
	if gotTTFB.Load() {
		v := ttfbMs.Load()
		ttfbPtr = &v
	}

	res := &pingHTTPResult{
		Method:     http.MethodGet,
		URL:        targetURL,
		Host:       hostHeader,
		Proto:      resp.Proto,
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Headers:    sanitizeHTTPHeaders(resp.Header),
		DurationMs: httpDur,
		TTFBMs:     ttfbPtr,
		Result:     "ok",
	}
	return res, hint, nil
}

func (a *pingAnalyzer) analyze(parentCtx context.Context, opts pingOptions, allow pingAllowList) (*pingReport, bool) {
	totalStart := a.currentTime()
	ctx, cancel := context.WithTimeout(parentCtx, opts.Timeout)
	defer cancel()

	sni := ""
	if opts.TLS {
		sni = opts.SNI
		if sni == "" {
			sni = stripIPv6Zone(opts.Host)
		}
	}

	report := &pingReport{
		Target: pingTarget{
			Host:    opts.Host,
			Port:    opts.Port,
			Network: opts.Network,
			TLS:     opts.TLS,
			SNI:     sni,
			HTTP:    opts.HTTPPath,
		},
	}

	finish := func() *pingReport {
		report.DurationMs = a.currentTime().Sub(totalStart).Milliseconds()
		return report
	}

	invalidNet := !isSupportedDetailNetwork(opts.Network)
	var addrs []netip.Addr
	var dnsFail *stageFailure
	if !invalidNet || (allow.configured && !allow.hostAllowed(opts.Host)) {
		var dnsRes *pingDNSResult
		var forbidden bool
		addrs, dnsRes, forbidden, dnsFail = a.resolveTargets(ctx, opts.Host, opts.Network, allow, true)
		if forbidden {
			return nil, true
		}
		report.DNS = dnsRes
	}

	if invalidNet {
		netErr := net.UnknownNetworkError(opts.Network)
		resClass, hint := classifyConnectError(netErr)
		report.fail("connect", resClass, hint, fmt.Sprintf("dial %s: %v", opts.Network, netErr))
		return finish(), false
	}

	if dnsFail != nil {
		report.fail("dns", dnsFail.class, dnsFail.hint, dnsFail.err.Error())
		return finish(), false
	}

	// Connect stage: attempt up to pingMaxConnectIPs resolved IPs in order until one connects.
	conn, attempts, connTruncated, connFail := a.dialAddrs(ctx, addrs, opts.Network, opts.Port, true)
	report.Connect = attempts
	report.ConnectTruncated = connTruncated

	if conn == nil {
		errMsg := ""
		if connFail != nil && connFail.err != nil {
			errMsg = connFail.err.Error()
		}
		if connFail != nil {
			report.fail("connect", connFail.class, connFail.hint, errMsg)
		} else {
			report.fail("connect", "connect_error", "Connection failed: no targets attempted", "")
		}
		return finish(), false
	}

	if !opts.TLS && opts.HTTPPath == "" {
		conn.Close()
		report.OK = true
		report.Stage = "connect"
		report.Result = "ok"
		if isUDPNetwork(opts.Network) {
			report.Hint = "UDP is connectionless: success confirms DNS resolution and local routing, not that the remote port is listening"
		}
		return finish(), false
	}

	if opts.TLS {
		tlsConn, tlsRes, tlsFail := a.probeTLS(ctx, conn, sni)
		report.TLS = tlsRes
		if tlsFail != nil {
			report.fail("tls", tlsFail.class, tlsFail.hint, tlsFail.err.Error())
			return finish(), false
		}
		conn = tlsConn
	}

	if opts.HTTPPath == "" {
		conn.Close()
		report.OK = true
		report.Stage = "tls"
		report.Result = "ok"
		return finish(), false
	}

	httpRes, httpHint, httpFail := a.probeHTTP(ctx, conn, opts, sni)
	report.HTTP = httpRes
	if httpFail != nil {
		report.fail("http", httpFail.class, httpFail.hint, httpFail.err.Error())
		return finish(), false
	}

	report.OK = true
	report.Stage = "http"
	report.Result = "ok"
	report.Hint = httpHint
	return finish(), false
}

func bestEffortSubContext(parent context.Context, maxDur time.Duration) (context.Context, context.CancelFunc) {
	dur := maxDur
	if deadline, ok := parent.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return parent, func() {}
		}
		quarter := remaining / 4
		if quarter > 0 && quarter < dur {
			dur = quarter
		}
	}
	return context.WithTimeout(parent, dur)
}

func attemptContext(parent context.Context, remainingAttempts int) (context.Context, context.CancelFunc) {
	if remainingAttempts <= 1 {
		return parent, func() {}
	}
	deadline, hasDeadline := parent.Deadline()
	if !hasDeadline {
		return parent, func() {}
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return parent, func() {}
	}
	share := remaining / time.Duration(remainingAttempts)
	if share < time.Second && remaining > time.Second {
		share = time.Second
	}
	return context.WithTimeout(parent, share)
}

func verifyPeerCertificates(certs []*x509.Certificate, serverName string, roots *x509.CertPool, now time.Time) error {
	if len(certs) == 0 {
		return errors.New("server presented no TLS certificates")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range certs[1:] {
		intermediates.AddCert(cert)
	}
	_, err := certs[0].Verify(x509.VerifyOptions{
		DNSName:       serverName,
		Intermediates: intermediates,
		Roots:         roots,
		CurrentTime:   now,
	})
	return err
}

func extractCertInfos(certs []*x509.Certificate, now time.Time) []pingCertInfo {
	out := make([]pingCertInfo, 0, len(certs))
	for _, c := range certs {
		ips := make([]string, 0, len(c.IPAddresses))
		for _, ip := range c.IPAddresses {
			ips = append(ips, ip.String())
		}
		days := int(math.Floor(c.NotAfter.Sub(now).Hours() / 24))
		out = append(out, pingCertInfo{
			Subject:      c.Subject.String(),
			Issuer:       c.Issuer.String(),
			DNSNames:     c.DNSNames,
			IPAddresses:  ips,
			NotBefore:    c.NotBefore.UTC(),
			NotAfter:     c.NotAfter.UTC(),
			Expired:      now.After(c.NotAfter),
			NotYetValid:  now.Before(c.NotBefore),
			DaysUntilExp: days,
			IsCA:         c.IsCA,
		})
	}
	return out
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func classifyDNSError(err error) (result, hint string) {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return "dns_not_found", "DNS name not found (NXDOMAIN): check hostname spelling, namespace (svc vs svc.namespace.svc.cluster.local), or headless service endpoints"
	}
	if isTimeoutError(err) {
		return "dns_timeout", "DNS lookup timed out: CoreDNS may be unreachable (check NetworkPolicy egress to UDP/TCP port 53) or overloaded"
	}
	return "dns_error", "DNS resolution failed: check CoreDNS logs, upstream forwarders, and /etc/resolv.conf"
}

func classifyConnectError(err error) (result, hint string) {
	var unknownNet net.UnknownNetworkError
	if errors.As(err, &unknownNet) {
		return "invalid_network", "Unsupported network protocol: use tcp, tcp4, tcp6, udp, udp4, or udp6"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "refused", "Connection refused: target host is reachable, but nothing is listening on this port (check targetPort or whether the Service has ready endpoints)"
	}
	if isTimeoutError(err) {
		return "timeout", "Connection timed out: packets were silently dropped (check Kubernetes NetworkPolicy, cloud security group/NACL/firewall, black-hole route, or host down)"
	}
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return "unreachable", "Host or network unreachable: no route to target, IPv4/IPv6 address family unavailable, or firewall/CNI actively rejecting traffic with ICMP"
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return "reset", "Connection reset by peer: a proxy, load balancer, service mesh, or middlebox terminated the connection"
	}
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return "permission_denied", "Connection denied locally: check node/pod egress iptables rules, seccomp profile, or local firewall"
	}
	return "connect_error", "Connection failed: inspect the underlying error for details"
}

func classifyTLSHandshakeError(err error) (result, hint string) {
	if isTimeoutError(err) {
		return "tls_timeout", "TLS handshake timed out after TCP connect: possible MTU/path-MTU black hole, L7 firewall, or peer not speaking TLS"
	}
	return "tls_handshake_error", "TLS handshake failed: target may speak plaintext, require mTLS client certificates, reject SNI, or disagree on TLS version"
}

func classifyTLSVerifyError(err error) (result, hint string) {
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return "tls_verify_error", "TLS certificate does not match hostname/SNI: check Ingress/Gateway host, certificate SANs, or override with sni="
	}
	var invalidErr x509.CertificateInvalidError
	if errors.As(err, &invalidErr) {
		return "tls_verify_error", "TLS certificate is invalid or expired: check cert-manager renewal, certificate validity dates, and node clock skew"
	}
	var unknownAuth x509.UnknownAuthorityError
	if errors.As(err, &unknownAuth) {
		return "tls_verify_error", "TLS certificate signed by untrusted CA: self-signed cert, private CA, or incomplete intermediate chain"
	}
	return "tls_verify_error", "TLS certificate verification failed: check certificate chain, CA trust, SANs, and expiry"
}

func classifyHTTPError(err error) (result, hint string) {
	if isTimeoutError(err) {
		return "http_timeout", "HTTP request timed out waiting for response headers: upstream backend is slow or L7 proxy dropped the response"
	}
	return "http_error", "HTTP request failed after connecting: target may not speak HTTP, closed the connection early, or returned malformed headers"
}
