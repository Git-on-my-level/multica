package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestIsTailnetHost(t *testing.T) {
	for host, want := range map[string]bool{
		"multica-01.tail76ea03.ts.net":     true,
		"MULTICA-01.TAIL76EA03.TS.NET.":    true,
		"multica-01.tail76ea03.ts.net:443": true,
		"100.64.0.1":                       true,
		"100.127.255.254:8080":             true,
		"[fd7a:115c:a1e0::1]:443":          true,
		"fd7a:115c:a1e0:ab12::1":           true,
		"::ffff:100.100.100.100":           true,
		"api.multica.ai":                   false,
		"ts.net.example.com":               false,
		"notts.net":                        false,
		"100.128.0.1":                      false,
		"10.0.0.1":                         false,
		"127.0.0.1":                        false,
		"":                                 false,
		"fd7a:115c:a1e1::1":                false,
	} {
		if got := IsTailnetHost(host); got != want {
			t.Errorf("IsTailnetHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestTailnetDirectSkipsTheEnvironmentProxyForTailnetServers(t *testing.T) {
	dead, _ := url.Parse("http://127.0.0.1:9")
	fallback := func(*http.Request) (*url.URL, error) { return dead, nil }
	pick := tailnetDirect(fallback)
	for _, target := range []string{
		"https://multica-01.tail76ea03.ts.net/api/issues",
		"http://100.101.102.103:8080/api/issues",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		got, err := pick(req)
		if err != nil || got != nil {
			t.Fatalf("%s: proxy = %v, %v; want direct", target, got, err)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "https://api.multica.ai/api/issues", nil)
	if got, _ := pick(req); got != dead {
		t.Fatalf("non-tailnet host must keep the environment proxy, got %v", got)
	}
	if got, err := pick(nil); got != dead || err != nil {
		t.Fatalf("nil request falls through, got %v, %v", got, err)
	}
}

func TestTailnetProxyOptIn(t *testing.T) {
	t.Setenv(tailnetProxyEnv, "1")
	dead, _ := url.Parse("http://127.0.0.1:1055")
	pick := tailnetDirect(func(*http.Request) (*url.URL, error) { return dead, nil })
	req := httptest.NewRequest(http.MethodGet, "https://multica-01.tail76ea03.ts.net/", nil)
	if got, _ := pick(req); got != dead {
		t.Fatalf("with %s=1 the proxy is kept for tailnet hosts, got %v", tailnetProxyEnv, got)
	}
}

func TestCLIClientsUseTheTailnetAwareProxy(t *testing.T) {
	api := NewAPIClient("https://multica-01.tail76ea03.ts.net", "ws", "tok")
	tr, ok := api.HTTPClient.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatalf("API client transport = %T, want *http.Transport with a proxy selector", api.HTTPClient.Transport)
	}
	req := httptest.NewRequest(http.MethodGet, "https://multica-01.tail76ea03.ts.net/api/me", nil)
	if got, err := tr.Proxy(req); got != nil || err != nil {
		t.Fatalf("API client proxies a tailnet host: %v, %v", got, err)
	}
	stall := NewStallAwareHTTPClient().Transport.(*stallGuardTransport).base.(*http.Transport)
	if got, err := stall.Proxy(req); got != nil || err != nil {
		t.Fatalf("stall-aware client proxies a tailnet host: %v, %v", got, err)
	}
}

// A request through the CLI transport still reaches an ordinary server.
func TestCLITransportStillServesRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	client := &http.Client{Transport: newCLITransport()}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
