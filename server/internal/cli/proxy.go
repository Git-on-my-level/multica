package cli

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

// tailnetProxyEnv keeps the environment proxy for tailnet servers. Set it to 1
// when the proxy is how this host reaches the tailnet, for example tailscaled
// in userspace mode with --outbound-http-proxy-listen.
const tailnetProxyEnv = "MULTICA_PROXY_TAILNET"

var tailnetPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),       // Tailscale IPv4 (CGNAT range)
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"), // Tailscale IPv6 ULA
}

// IsTailnetHost reports whether host is a Tailscale address: a MagicDNS name
// under ts.net or an IP in the ranges Tailscale assigns. Ports are ignored.
func IsTailnetHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "" {
		return false
	}
	if strings.HasSuffix(host, ".ts.net") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range tailnetPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// tailnetDirect wraps a proxy selector so tailnet servers are dialed directly.
//
// A general HTTP proxy cannot reach a tailnet address, so an inherited
// HTTP_PROXY/HTTPS_PROXY turned every CLI call to a *.ts.net server into
// "proxyconnect tcp: ... connection refused" (exit 2). Agents worked around
// it by unsetting six variables before every multica call. Other hosts keep
// the environment proxy, NO_PROXY included.
func tailnetDirect(next func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if req != nil && req.URL != nil && IsTailnetHost(req.URL.Host) && os.Getenv(tailnetProxyEnv) != "1" {
			return nil, nil
		}
		return next(req)
	}
}

// cliProxy is the proxy selector every CLI API transport uses.
var cliProxy = tailnetDirect(http.ProxyFromEnvironment)

// newCLITransport is http.DefaultTransport with the CLI's proxy selector.
func newCLITransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = cliProxy
	return t
}
