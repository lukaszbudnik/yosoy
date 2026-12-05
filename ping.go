package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	pingMaxTimeoutSeconds = 60
	pingMaxConnectIPs     = 8
	pingMaxReportedIPs    = 32
	pingResolvConfPath    = "/etc/resolv.conf"
)

type pingTarget struct {
	Host    string `json:"host"`
	Port    string `json:"port"`
	Network string `json:"network"`
	TLS     bool   `json:"tls,omitempty"`
	SNI     string `json:"sni,omitempty"`
}

type pingResolverInfo struct {
	Nameservers []string `json:"nameservers,omitempty"`
	Search      []string `json:"search,omitempty"`
	Ndots       int      `json:"ndots,omitempty"`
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
	VerifyError        string         `json:"verifyError,omitempty"`
	Certificates       []pingCertInfo `json:"certificates,omitempty"`
	Result             string         `json:"result"`
	Error              string         `json:"error,omitempty"`
}

type pingReport struct {
	Target     pingTarget        `json:"target"`
	OK         bool              `json:"ok"`
	Stage      string            `json:"stage"`
	Result     string            `json:"result"`
	Hint       string            `json:"hint,omitempty"`
	Error      string            `json:"error,omitempty"`
	DurationMs int64             `json:"durationMs"`
	DNS        *pingDNSResult    `json:"dns,omitempty"`
	Connect    []pingConnAttempt `json:"connect,omitempty"`
	TLS        *pingTLSResult    `json:"tls,omitempty"`
}

type pingOptions struct {
	Host    string
	Port    string
	Network string
	Timeout time.Duration
	Detail  bool
	TLS     bool
	SNI     string
}

type pingAllowList struct {
	configured bool
	allowAll   bool
	hosts      map[string]struct{}
	cidrs      []*net.IPNet
}

func parsePingAllowList(raw string) pingAllowList {
	list := pingAllowList{
		hosts: make(map[string]struct{}),
	}
	if strings.TrimSpace(raw) == "" {
		return list
	}
	list.configured = true
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == "*" {
			list.allowAll = true
			continue
		}
		if strings.Contains(entry, "/") {
			_, cidr, err := net.ParseCIDR(entry)
			if err != nil {
				log.Printf("Invalid CIDR in YOSOY_PING_ALLOW: %v", entry)
				continue
			}
			list.cidrs = append(list.cidrs, cidr)
			continue
		}
		list.hosts[strings.ToLower(entry)] = struct{}{}
	}
	return list
}

func (a pingAllowList) hostAllowed(host string) bool {
	if !a.configured || a.allowAll {
		return true
	}
	_, ok := a.hosts[strings.ToLower(host)]
	return ok
}

func (a pingAllowList) filterIPs(ips []net.IP) []net.IP {
	if !a.configured || a.allowAll {
		return ips
	}
	var allowed []net.IP
	for _, ip := range ips {
		for _, cidr := range a.cidrs {
			if cidr.Contains(ip) {
				allowed = append(allowed, ip)
				break
			}
		}
	}
	return allowed
}

type pingAnalyzer struct {
	lookupIP    func(ctx context.Context, network, host string) ([]net.IP, error)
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
		lookupIP:    resolver.LookupIP,
		lookupCNAME: resolver.LookupCNAME,
		dialContext: dialer.DialContext,
		resolvConf:  readSystemResolvConf,
		now:         time.Now,
	}
}

var defaultPingAnalyzer = newDefaultPingAnalyzer()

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

func lookupNetworkFor(network string) string {
	switch network {
	case "tcp4", "udp4":
		return "ip4"
	case "tcp6", "udp6":
		return "ip6"
	default:
		return "ip"
	}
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
						info.Ndots = n
					}
				}
			}
		}
	}
	if len(info.Nameservers) == 0 && len(info.Search) == 0 && info.Ndots == 0 {
		return nil
	}
	return info
}

func dedupeIPs(ips []net.IP) []net.IP {
	seen := make(map[string]struct{}, len(ips))
	out := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		s := ip.String()
		if _, exists := seen[s]; exists {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, ip)
	}
	return out
}

func (a *pingAnalyzer) resolveAndCheckAllow(ctx context.Context, host, network string, allow pingAllowList) (ips []net.IP, dnsRes *pingDNSResult, forbidden bool, err error) {
	hostMatched := allow.hostAllowed(host)

	// If allow-list is configured, neither exact host nor CIDR entries can permit this host.
	if allow.configured && !hostMatched && len(allow.cidrs) == 0 {
		return nil, nil, true, nil
	}

	if literal := net.ParseIP(host); literal != nil {
		ips = []net.IP{literal}
		if allow.configured && !hostMatched {
			ips = allow.filterIPs(ips)
			if len(ips) == 0 {
				return nil, nil, true, nil
			}
		}
		return ips, &pingDNSResult{
			Skipped:    true,
			DurationMs: 0,
			Addresses:  []string{literal.String()},
			Result:     "ok",
		}, false, nil
	}

	dnsStart := a.now()
	resolverInfo := a.resolvConf()
	resolved, lookupErr := a.lookupIP(ctx, lookupNetworkFor(network), host)
	dnsDur := a.now().Sub(dnsStart).Milliseconds()

	if lookupErr != nil {
		// When access is gated strictly by CIDR allow-list, do not leak DNS details for disallowed targets.
		if allow.configured && !hostMatched {
			return nil, nil, true, nil
		}
		resClass, _ := classifyDNSError(lookupErr)
		return nil, &pingDNSResult{
			DurationMs: dnsDur,
			Resolver:   resolverInfo,
			Result:     resClass,
			Error:      lookupErr.Error(),
		}, false, lookupErr
	}

	resolved = dedupeIPs(resolved)
	if allow.configured && !hostMatched {
		resolved = allow.filterIPs(resolved)
		if len(resolved) == 0 {
			return nil, nil, true, nil
		}
	}

	if len(resolved) == 0 {
		noAddrErr := &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		resClass, _ := classifyDNSError(noAddrErr)
		return nil, &pingDNSResult{
			DurationMs: dnsDur,
			Resolver:   resolverInfo,
			Result:     resClass,
			Error:      noAddrErr.Error(),
		}, false, noAddrErr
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

	addrs := make([]string, 0, min(len(resolved), pingMaxReportedIPs))
	for i, ip := range resolved {
		if i >= pingMaxReportedIPs {
			break
		}
		addrs = append(addrs, ip.String())
	}

	return resolved, &pingDNSResult{
		DurationMs: dnsDur,
		Addresses:  addrs,
		Truncated:  len(resolved) > pingMaxConnectIPs,
		CNAME:      cname,
		Resolver:   resolverInfo,
		Result:     "ok",
	}, false, nil
}

func (a *pingAnalyzer) analyze(parentCtx context.Context, opts pingOptions, allow pingAllowList) (*pingReport, bool) {
	totalStart := a.now()
	ctx, cancel := context.WithTimeout(parentCtx, opts.Timeout)
	defer cancel()

	sni := ""
	if opts.TLS {
		sni = opts.SNI
		if sni == "" {
			sni = opts.Host
		}
	}

	report := &pingReport{
		Target: pingTarget{
			Host:    opts.Host,
			Port:    opts.Port,
			Network: opts.Network,
			TLS:     opts.TLS,
			SNI:     sni,
		},
	}

	finish := func() *pingReport {
		report.DurationMs = a.now().Sub(totalStart).Milliseconds()
		return report
	}

	// If access is already permitted (no allow-list or exact host match), validate
	// network before doing a DNS lookup to avoid wasted queries on invalid protocols.
	if (!allow.configured || allow.hostAllowed(opts.Host)) && !isSupportedDetailNetwork(opts.Network) {
		netErr := net.UnknownNetworkError(opts.Network)
		resClass, hint := classifyConnectError(netErr)
		report.OK = false
		report.Stage = "connect"
		report.Result = resClass
		report.Hint = hint
		report.Error = fmt.Sprintf("dial %s: %v", opts.Network, netErr)
		return finish(), false
	}

	// Validate allow-list / resolve DNS once so connect always dials the exact verified IPs.
	ips, dnsRes, forbidden, dnsErr := a.resolveAndCheckAllow(ctx, opts.Host, opts.Network, allow)
	if forbidden {
		return nil, true
	}

	// Validate network if deferred until after CIDR allow-list enforcement.
	if !isSupportedDetailNetwork(opts.Network) {
		netErr := net.UnknownNetworkError(opts.Network)
		resClass, hint := classifyConnectError(netErr)
		report.DNS = dnsRes
		report.OK = false
		report.Stage = "connect"
		report.Result = resClass
		report.Hint = hint
		report.Error = fmt.Sprintf("dial %s: %v", opts.Network, netErr)
		return finish(), false
	}

	report.DNS = dnsRes
	if dnsErr != nil {
		resClass, hint := classifyDNSError(dnsErr)
		report.OK = false
		report.Stage = "dns"
		report.Result = resClass
		report.Hint = hint
		report.Error = dnsErr.Error()
		return finish(), false
	}

	// Connect stage: attempt up to pingMaxConnectIPs resolved IPs in order until one connects.
	maxAttempts := min(len(ips), pingMaxConnectIPs)
	var connectedConn net.Conn
	var lastErr error
	var lastClass, lastHint string

	for i := 0; i < maxAttempts; i++ {
		ip := ips[i]
		addr := net.JoinHostPort(ip.String(), opts.Port)

		attemptCtx, attemptCancel := attemptContext(ctx, maxAttempts-i)
		dialStart := a.now()
		conn, dialErr := a.dialContext(attemptCtx, opts.Network, addr)
		dialDur := a.now().Sub(dialStart).Milliseconds()
		attemptCancel()

		if dialErr != nil {
			errClass, hint := classifyConnectError(dialErr)
			report.Connect = append(report.Connect, pingConnAttempt{
				Address:    addr,
				DurationMs: dialDur,
				Result:     errClass,
				Error:      dialErr.Error(),
			})
			lastErr = dialErr
			lastClass = errClass
			lastHint = hint
			if ctx.Err() != nil {
				break
			}
			continue
		}

		attempt := pingConnAttempt{
			Address:    addr,
			DurationMs: dialDur,
			Result:     "ok",
		}
		if conn.LocalAddr() != nil {
			attempt.LocalAddr = conn.LocalAddr().String()
		}
		if conn.RemoteAddr() != nil {
			attempt.RemoteAddr = conn.RemoteAddr().String()
		}
		report.Connect = append(report.Connect, attempt)
		connectedConn = conn
		break
	}

	if connectedConn == nil {
		report.OK = false
		report.Stage = "connect"
		report.Result = lastClass
		report.Hint = lastHint
		if lastErr != nil {
			report.Error = lastErr.Error()
		}
		return finish(), false
	}

	if !opts.TLS {
		connectedConn.Close()
		report.OK = true
		report.Stage = "connect"
		report.Result = "ok"
		if isUDPNetwork(opts.Network) {
			report.Hint = "UDP is connectionless: success confirms DNS resolution and local routing, not that the remote port is listening"
		}
		return finish(), false
	}

	// TLS stage: handshake first, then explicitly verify certificates so peer certs are
	// always inspectable even on hostname, expiry, or untrusted CA failures.
	// Ownership of connectedConn transfers to tlsConn.
	tlsStart := a.now()
	tlsCfg := &tls.Config{
		ServerName:         sni,
		NextProtos:         []string{"h2", "http/1.1"},
		InsecureSkipVerify: true, // Explicit x509 verification is executed immediately after handshake below.
	}
	tlsConn := tls.Client(connectedConn, tlsCfg)
	defer tlsConn.Close()

	hsErr := tlsConn.HandshakeContext(ctx)
	tlsDur := a.now().Sub(tlsStart).Milliseconds()

	if hsErr != nil {
		errClass, hint := classifyTLSHandshakeError(hsErr)
		report.TLS = &pingTLSResult{
			ServerName: sni,
			DurationMs: tlsDur,
			Verified:   false,
			Result:     errClass,
			Error:      hsErr.Error(),
		}
		report.OK = false
		report.Stage = "tls"
		report.Result = errClass
		report.Hint = hint
		report.Error = hsErr.Error()
		return finish(), false
	}

	cs := tlsConn.ConnectionState()
	now := a.now()
	certs := extractCertInfos(cs.PeerCertificates, now)

	tlsRes := &pingTLSResult{
		ServerName:         sni,
		DurationMs:         tlsDur,
		Version:            tlsVersionName(cs.Version),
		CipherSuite:        tls.CipherSuiteName(cs.CipherSuite),
		NegotiatedProtocol: cs.NegotiatedProtocol,
		Certificates:       certs,
	}

	verifyErr := verifyPeerCertificates(cs.PeerCertificates, sni, a.rootCAs, now)
	if verifyErr != nil {
		errClass, hint := classifyTLSVerifyError(verifyErr)
		tlsRes.Verified = false
		tlsRes.VerifyError = verifyErr.Error()
		tlsRes.Result = errClass
		tlsRes.Error = verifyErr.Error()

		report.TLS = tlsRes
		report.OK = false
		report.Stage = "tls"
		report.Result = errClass
		report.Hint = hint
		report.Error = verifyErr.Error()
		return finish(), false
	}

	tlsRes.Verified = true
	tlsRes.Result = "ok"
	report.TLS = tlsRes
	report.OK = true
	report.Stage = "tls"
	report.Result = "ok"
	return finish(), false
}

func bestEffortSubContext(parent context.Context, maxDur time.Duration) (context.Context, context.CancelFunc) {
	dur := maxDur
	if deadline, ok := parent.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return context.WithCancel(parent)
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
		return context.WithCancel(parent)
	}
	deadline, hasDeadline := parent.Deadline()
	if !hasDeadline {
		return context.WithCancel(parent)
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return context.WithCancel(parent)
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
			Expired:      now.After(c.NotAfter) || now.Before(c.NotBefore),
			DaysUntilExp: days,
			IsCA:         c.IsCA,
		})
	}
	return out
}

func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS10:
		return "TLS 1.0"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	default:
		return fmt.Sprintf("0x%04x", v)
	}
}

func classifyDNSError(err error) (result, hint string) {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsNotFound {
			return "dns_not_found", "DNS name not found (NXDOMAIN): check hostname spelling, namespace (svc vs svc.namespace.svc.cluster.local), or headless service endpoints"
		}
		if dnsErr.IsTimeout {
			return "dns_timeout", "DNS lookup timed out: CoreDNS may be unreachable (check NetworkPolicy egress to UDP/TCP port 53) or overloaded"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "dns_timeout", "DNS lookup timed out: CoreDNS may be unreachable (check NetworkPolicy egress to UDP/TCP port 53) or overloaded"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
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
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", "Connection timed out: packets were silently dropped (check Kubernetes NetworkPolicy, cloud security group/NACL/firewall, black-hole route, or host down)"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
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
	if errors.Is(err, context.DeadlineExceeded) {
		return "tls_timeout", "TLS handshake timed out after TCP connect: possible MTU/path-MTU black hole, L7 firewall, or peer not speaking TLS"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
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
