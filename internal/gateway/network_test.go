package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// 给定：配置省略监听 IP、显式设置 IPv4 或填写无效值。
// 当：加载启动配置并解析命令行覆盖值。
// 那么：默认监听所有 IPv4 网口；命令行覆盖有效 YAML；无效值不会回退到默认地址。
func TestListenAddress(t *testing.T) {
	base := fixture("https://example.invalid", "http://127.0.0.1:1", "[client-a]")
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	writeFixture(t, path, base)
	_, listen, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := listen.Address(nil); err != nil || got != "0.0.0.0:16231" {
		t.Fatalf("default address = %q, error = %v", got, err)
	}
	withHost := func(value string) string {
		return strings.Replace(base, "  port: 16231", "  host: "+value+"\n  port: 16231", 1)
	}
	writeFixture(t, path, withHost("127.0.0.1"))
	_, listen, err = NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := listen.Address(nil); err != nil || got != "127.0.0.1:16231" {
		t.Fatalf("configured address = %q, error = %v", got, err)
	}
	override := "0.0.0.0"
	if got, err := listen.Address(&override); err != nil || got != "0.0.0.0:16231" {
		t.Fatalf("overridden address = %q, error = %v", got, err)
	}
	for _, value := range []string{`""`, "null", "true", "::1", "localhost", "127.0.0.1:99"} {
		if _, err := parseConfig([]byte(withHost(value))); err != errConfig {
			t.Errorf("invalid YAML host accepted: %s", value)
		}
	}
	for _, value := range []string{"", "::1", "localhost"} {
		if _, err := listen.Address(&value); err == nil {
			t.Errorf("invalid override accepted: %q", value)
		}
	}
}

// 给定：每个上游省略代理、指定 HTTP(S) 代理或显式写入无效值。
// 当：读取合成配置。
// 那么：只有省略才直连，无效值不会静默变成直连。
func TestOptionalProxyConfiguration(t *testing.T) {
	base := fixture("https://example.invalid", "http://127.0.0.1:1", "[client-a]")
	cfg, err := parseConfig([]byte(withoutProxy(base)))
	if err != nil || len(cfg.upstreams) == 0 || cfg.upstreams[0].proxy != nil {
		t.Fatal("omitted proxy was not parsed as direct")
	}
	for _, value := range []string{`"http://127.0.0.1:1"`, `"https://127.0.0.1:1"`} {
		cfg, err := parseConfig([]byte(strings.ReplaceAll(base, `"http://127.0.0.1:1"`, value)))
		if err != nil || len(cfg.upstreams) == 0 || cfg.upstreams[0].proxy == nil {
			t.Errorf("valid proxy rejected: %s", value)
		}
	}
	for _, value := range []string{`""`, "null", "false", `"socks5://127.0.0.1:1"`, `"http://127.0.0.1:1/not-root"`} {
		if _, err := parseConfig([]byte(strings.ReplaceAll(base, `"http://127.0.0.1:1"`, value))); err != errConfig {
			t.Errorf("invalid proxy accepted: %s", value)
		}
	}
}

// 给定：两个直连候选，主候选的 TCP 拨号始终失败，且底层 transport 带有代理选择器。
// 当：按 retrytimes=1 调用同一别名。
// 那么：同一主候选先拨号两次，备用候选直连成功，继承的代理选择器从未被调用。
func TestDirectDialRetryAndFallback(t *testing.T) {
	var dials, calls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer backup-test" || r.URL.Path != upstreamPath {
			t.Error("expected only the backup request")
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer origin.Close()
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	writeFixture(t, path, withoutProxy(retryFixture("1", origin.URL, "http://127.0.0.1:1")))
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	gw := h.(*handler)
	trustFixture(gw, origin)
	gw.transport.Proxy = func(*http.Request) (*url.URL, error) {
		t.Error("direct requests must not use inherited proxy settings")
		return nil, errors.New("unexpected proxy lookup")
	}
	dial := gw.transport.DialContext
	gw.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != origin.Listener.Addr().String() {
			t.Error("unexpected dial destination")
			return nil, errors.New("unexpected destination")
		}
		if dials.Add(1) <= 2 {
			return nil, errors.New("mock TCP connection refused")
		}
		return dial(ctx, network, address)
	}
	w := call(h, "POST", route, strings.NewReader(aliasDecision()), "client-a")
	if w.Code != 200 || w.Body.String() != answer || dials.Load() != 3 || calls.Load() != 1 {
		t.Fatalf("status=%d dials=%d calls=%d", w.Code, dials.Load(), calls.Load())
	}
}

// 给定：上游配置了代理，代理拒绝 CONNECT，源站可直连。
// 当：客户端发送决策且配置保留重试次数。
// 那么：只访问代理一次，不重试，也不改走直连。
func TestProxyConnectFailureDoesNotDialDirect(t *testing.T) {
	var connects, calls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, answer)
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connects.Add(1)
		if r.Method != http.MethodConnect {
			t.Error("expected a CONNECT request")
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	writeFixture(t, path, retryFixture("2", origin.URL, proxy.URL))
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	trustFixture(h.(*handler), origin)
	w := call(h, "POST", route, strings.NewReader(aliasDecision()), "client-a")
	if w.Code != 502 || connects.Load() != 1 || calls.Load() != 0 {
		t.Fatalf("status=%d CONNECTs=%d calls=%d", w.Code, connects.Load(), calls.Load())
	}
}

// 给定：两个直连候选，且 TCP 拨号超时。
// 当：客户端发出决策，且还有重试次数。
// 那么：只拨号一次并返回 504，不重试或切换。
func TestDirectDialTimeoutIsNotRetried(t *testing.T) {
	var dials atomic.Int32
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	writeFixture(t, path, withoutProxy(retryFixture("2", "https://example.invalid", "http://127.0.0.1:1")))
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	h.(*handler).transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, context.DeadlineExceeded
	}
	w := call(h, "POST", route, strings.NewReader(aliasDecision()), "client-a")
	if w.Code != 504 || dials.Load() != 1 {
		t.Fatalf("status=%d dials=%d", w.Code, dials.Load())
	}
}

func withoutProxy(fixture string) string {
	lines := strings.Split(fixture, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), "proxy_url:") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}
