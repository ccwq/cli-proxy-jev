package gateway

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	decision = `{"model":"Zev-1","state":"paid","questions":{"shipped":{"type":"noul","instructions":"Has it shipped?"}},"extra":9007199254740993}`
	answer   = `{"model":"jev-latest", "answers":{"shipped":{"type":"noul","noul":0.125}}}`
	route    = "/local/decide"
)

func fixture(base, proxy, keys string) string {
	return `access: {api-keys: ` + keys + `}
management: {secret-key: admin-test}
plugins: {configs: {jev: {api_key: legacy-test}}}
api-keys: {claude: [{keys: [{api-key: provider-test}]}]}
cli-proxy-jev:
  port: 16231
  url: local/decide
  jev-list:
` + entry("disabled", false, 999, "disabled-test", base, proxy) +
		entry("low", true, 10, "low-test", base, proxy) +
		entry("first", true, 100, "upstream-test", base, proxy) +
		entry("second", true, 100, "second-test", base, proxy)
}

func entry(name string, enabled bool, priority int, key, base, proxy string) string {
	return fmt.Sprintf(`    - name: %s
      enabled: %t
      priority: %d
      base_url: %q
      api_key: %s
      proxy_url: %q
      model-maps:
        - {from: 'Zev-1', to: jev-latest}
`, name, enabled, priority, base, key, proxy)
}

func writeFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func call(h http.Handler, method, path string, body io.Reader, keys ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, body)
	for _, key := range keys {
		r.Header.Add("Authorization", "Bearer "+key)
	}
	r.Header.Set("Idempotency-Key", "do-not-forward")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// 给定：四个上游映射相同，含禁用项与两个同优先级项。
// 当：两个普通 key 请求自定义入站路径，随后发送无效 key 或无效请求。
// 那么：仅首个最高优先级上游收到改写请求，其他请求均不出站。
func TestDecisionRoutingAndAuthorization(t *testing.T) {
	var upstreamCalls, proxyCalls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		var fields map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&fields) != nil || string(fields["model"]) != `"jev-latest"` ||
			string(fields["extra"]) != "9007199254740993" || string(fields["state"]) != `"paid"` ||
			r.URL.RequestURI() != upstreamPath || r.Method != http.MethodPost ||
			r.Header.Get("Authorization") != "Bearer upstream-test" || r.Header.Get("Idempotency-Key") != "" {
			t.Error("unexpected upstream request")
		}
		w.Header().Set("X-Upstream-Private", "not forwarded")
		_, _ = io.WriteString(w, answer)
	}))
	defer origin.Close()
	proxy := proxyTo(t, origin.Listener.Addr().String(), &proxyCalls)
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	setKeys := func(keys string) { writeFixture(t, path, fixture(origin.URL, proxy.URL, keys)) }
	setKeys("[client-a, client-b]")
	h, listen, err := NewHandler(path)
	if err != nil || listen.port != 16231 {
		t.Fatalf("port=%d, error=%v", listen.port, err)
	}
	trustFixture(h.(*handler), origin)
	for _, key := range []string{"client-a", "client-b"} {
		w := call(h, "POST", route, strings.NewReader(decision), key)
		var result struct {
			Model   string
			Answers map[string]struct{ Noul *float64 }
		}
		if w.Code != 200 || w.Body.String() != answer || w.Header().Get("X-Upstream-Private") != "" ||
			json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Model != "jev-latest" ||
			result.Answers["shipped"].Noul == nil || *result.Answers["shipped"].Noul != 0.125 {
			t.Fatalf("unexpected decision, status=%d", w.Code)
		}
	}
	setKeys("[client-b]")
	cases := []struct {
		name, method, path, body string
		keys                     []string
		status                   int
	}{
		{"no key", "POST", route, decision, nil, 401},
		{"revoked key", "POST", route, decision, []string{"client-a"}, 401},
		{"admin key", "POST", route, decision, []string{"admin-test"}, 401},
		{"upstream key", "POST", route, decision, []string{"upstream-test"}, 401},
		{"legacy key", "POST", route, decision, []string{"legacy-test"}, 401},
		{"provider key", "POST", route, decision, []string{"provider-test"}, 401},
		{"duplicate bearer", "POST", route, decision, []string{"client-b", "client-b"}, 401},
		{"wrong path", "POST", upstreamPath, decision, []string{"client-b"}, 404},
		{"wrong method", "GET", route, decision, []string{"client-b"}, 405},
		{"unmapped", "POST", route, strings.Replace(decision, "Zev-1", "jev-latest", 1), []string{"client-b"}, 400},
		{"case mismatch", "POST", route, strings.Replace(decision, "Zev-1", "zev-1", 1), []string{"client-b"}, 400},
		{"space mismatch", "POST", route, strings.Replace(decision, "Zev-1", " Zev-1", 1), []string{"client-b"}, 400},
		{"stream", "POST", route, strings.Replace(decision, `{`, `{"stream":true,`, 1), []string{"client-b"}, 400},
		{"too large", "POST", route, strings.Repeat(" ", maxRequestBytes+1), []string{"client-b"}, 413},
	}
	// 给定：上游收到两次合法调用；当：发送表内请求；那么：返回对应错误，且不出站。
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			w := call(h, tt.method, tt.path, strings.NewReader(tt.body), tt.keys...)
			if w.Code != tt.status || upstreamCalls.Load() != 2 || proxyCalls.Load() != 2 {
				t.Fatalf("status=%d want=%d; upstream=%d proxy=%d", w.Code, tt.status, upstreamCalls.Load(), proxyCalls.Load())
			}
		})
	}
	setKeys("[]")
	if w := call(h, "POST", route, strings.NewReader(decision), "client-b"); w.Code != 401 {
		t.Fatalf("empty keys status=%d", w.Code)
	}
	writeFixture(t, path, "access: [")
	if w := call(h, "POST", route, strings.NewReader(decision), "client-b"); w.Code != 503 || proxyCalls.Load() != 2 {
		t.Fatalf("broken config status=%d, proxy=%d", w.Code, proxyCalls.Load())
	}
}

// 给定：noul 问题使用结构化 instructions，且配置了客户端模型别名。
// 当：普通客户端向 /v1/systemone 请求决策。
// 那么：上游收到原有字段，仅顶层模型改写，且响应原样返回。
func TestDecisionStructuredInstructionsForwarding(t *testing.T) {
	const payload = `{"model":"jev-latest","state":"synthetic state","questions":{"doc":{"type":"noul","instructions":{"candidate_heading":"Index","candidate_passage":"Blue tokens","candidate_title":"Sample","question":"What is stored?"}}},"extra":9007199254740993}`
	var calls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var fields map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
			t.Error("invalid forwarded JSON")
			return
		}
		var want map[string]json.RawMessage
		_ = json.Unmarshal([]byte(payload), &want)
		want["model"] = json.RawMessage(`"Zev-1"`)
		if r.URL.Path != upstreamPath || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer primary-test" ||
			len(fields) != len(want) {
			t.Error("unexpected upstream request")
		}
		for key, value := range want {
			if string(fields[key]) != string(value) {
				t.Errorf("unexpected forwarded field %q", key)
			}
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer origin.Close()
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	fixture := strings.Replace(withoutProxy(retryFixture("0", origin.URL, "http://127.0.0.1:1")), route[1:], upstreamPath, 1)
	writeFixture(t, path, fixture)
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	trustFixture(h.(*handler), origin)
	w := call(h, http.MethodPost, upstreamPath, strings.NewReader(payload), "client-a")
	if w.Code != http.StatusOK || w.Body.String() != answer || calls.Load() != 1 {
		t.Fatalf("status=%d calls=%d", w.Code, calls.Load())
	}
}

// 给定：请求读取期间撤销 key，并改动端口和路径。
// 当：该请求完成读取且服务保持运行。
// 那么：拒绝旧 key；新端口和路径留到重启后生效。
func TestRecheckAuthorizationAndKeepStartupRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	initial := fixture("https://127.0.0.1:1", "http://127.0.0.1:1", "[client-a]")
	writeFixture(t, path, initial)
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.NewReplacer("16231", "16232", "local/decide", "local/new", "client-a", "client-b").Replace(initial)
	body := &onRead{Reader: strings.NewReader(decision), before: func() { writeFixture(t, path, changed) }}
	if w := call(h, "POST", route, body, "client-a"); w.Code != 401 {
		t.Fatalf("revoked status=%d", w.Code)
	}
	if w := call(h, "POST", "/local/new", strings.NewReader(decision), "client-b"); w.Code != 404 {
		t.Fatalf("new route status=%d before restart", w.Code)
	}
	fresh, listen, err := NewHandler(path)
	if err != nil || listen.port != 16232 || fresh.(*handler).path != "/local/new" {
		t.Fatalf("unexpected startup config, port=%d error=%v", listen.port, err)
	}
}

type onRead struct {
	io.Reader
	before func()
}

func (r *onRead) Read(p []byte) (int, error) {
	if r.before != nil {
		r.before()
		r.before = nil
	}
	return r.Reader.Read(p)
}

// 给定：有优先级不同的候选，上游重定向、拒绝或超时。
// 当：客户端各提交一次决策请求。
// 那么：代理各收到一次连接，响应脱敏，不重试、不切换、不直连。
func TestDecisionNoReplay(t *testing.T) {
	var calls, connects atomic.Int32
	release := make(chan struct{})
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		case 2:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "sensitive upstream error")
		case 3:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			<-release
		}
	}))
	defer origin.Close()
	defer close(release)
	proxy := proxyTo(t, origin.Listener.Addr().String(), &connects)
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	writeFixture(t, path, retryFixture("2", origin.URL, proxy.URL))
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	trustFixture(h.(*handler), origin)
	for i, status := range []int{502, 502, 502, 504} {
		if status == 504 {
			h.(*handler).timeout = time.Second
		}
		w := call(h, "POST", route, strings.NewReader(aliasDecision()), "client-a")
		if w.Code != status || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "sensitive") ||
			calls.Load() != int32(i+1) || connects.Load() != int32(i+1) {
			t.Fatalf("step %d: status=%d origin=%d proxy=%d", i, w.Code, calls.Load(), connects.Load())
		}
	}
	proxy.Close()
	if w := call(h, "POST", route, strings.NewReader(aliasDecision()), "client-a"); w.Code != 502 || calls.Load() != 4 || connects.Load() != 4 {
		t.Fatalf("proxy down: status=%d origin=%d proxy=%d", w.Code, calls.Load(), connects.Load())
	}
}

// 给定：标准 YAML 和有歧义的模型映射、字段类型或地址。
// 当：用服务的 Go YAML 解析器读取合成配置。
// 那么：只接受标准写法，不输出配置值。
func TestStrictConfig(t *testing.T) {
	base := fixture("https://example.invalid", "http://127.0.0.1:1", "[client-a]")
	if cfg, err := parseConfig([]byte(base)); err != nil || len(cfg.upstreams) != 3 {
		t.Fatal("valid synthetic config rejected")
	}
	for _, text := range []string{
		strings.ReplaceAll(base, "from: 'Zev-1'", "from:'Zev-1'"),
		strings.Replace(base, "port: 16231", `port: "16231"`, 1),
		strings.Replace(base, "url: local/decide", "url: local/../decide", 1),
		strings.ReplaceAll(base, "https://example.invalid", "https://example.invalid/v1"),
		strings.ReplaceAll(base, `http://127.0.0.1:1`, `socks5://127.0.0.1:1`),
		strings.Replace(base, "[client-a]", "[upstream-test]", 1),
		strings.ReplaceAll(base, "{from: 'Zev-1', to: jev-latest}", "{from: 'Zev-1', to: jev-latest, to: other}"),
		strings.ReplaceAll(base, "{from: 'Zev-1', to: jev-latest}", "{from: 'Zev-1', to: jev-latest}\n        - {from: 'Zev-1', to: other}"),
		base + "---\naccess: {api-keys: [other]}\n",
	} {
		if _, err := parseConfig([]byte(text)); err != errConfig {
			t.Error("expected sanitized config error")
		}
	}
}

// 给定：仓库中的公开配置示例。
// 当：服务读取示例并查找 jev-latest 的候选上游。
// 那么：配置可加载，且该别名映射到 Zev-1。
func TestExampleConfig(t *testing.T) {
	cfg, err := loadConfig(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	candidates := cfg.candidates("jev-latest")
	if cfg.port != 16231 || cfg.path != upstreamPath || len(candidates) != 1 || candidates[0].models["jev-latest"] != "Zev-1" {
		t.Fatal("unexpected example route or model mapping")
	}
}

// 给定：配置使用旧段名，或同时声明新旧两个段。
// 当：读取配置并检查 CPA 客户端 token。
// 那么：只用旧段名时兼容；同时声明时拒绝，避免选错上游。
func TestLegacyConfigSection(t *testing.T) {
	current := fixture("https://example.invalid", "http://127.0.0.1:1", "[client-a]")
	legacy := strings.Replace(current, "\ncli-proxy-jev:", "\ncpa-jev-server:", 1)
	cfg, err := parseConfig([]byte(legacy))
	if err != nil || cfg.port != 16231 || !cfg.allows("client-a") {
		t.Fatal("valid legacy section rejected")
	}
	for _, text := range []string{current + "cpa-jev-server: null\n", legacy + "cli-proxy-jev: null\n"} {
		if _, err := parseConfig([]byte(text)); err != errConfig {
			t.Fatal("expected conflicting sections to be rejected")
		}
	}
}

func trustFixture(h *handler, origin *httptest.Server) {
	pool := x509.NewCertPool()
	pool.AddCert(origin.Certificate())
	h.transport.TLSClientConfig = &tls.Config{RootCAs: pool}
}

func proxyTo(t *testing.T, target string, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodConnect || r.Host != target || r.Header.Get("Authorization") != "" {
			t.Error("unexpected CONNECT")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		peer, err := net.DialTimeout("tcp", target, time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer peer.Close()
		client, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error("could not hijack proxy connection")
			return
		}
		defer client.Close()
		_, _ = buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if buf.Flush() != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(peer, buf)
			_ = peer.Close()
			close(done)
		}()
		_, _ = io.Copy(client, peer)
		_ = client.Close()
		<-done
	}))
}
