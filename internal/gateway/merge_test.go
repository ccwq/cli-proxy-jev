package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// mergeEntry 生成一条 JEV 上游配置，用于多文件合并测试。
func mergeEntry(name string, priority int, key, base string) string {
	return fmt.Sprintf(`    - name: %s
      enabled: true
      priority: %d
      base_url: %q
      api_key: %s
      model-maps:
        - {from: 'Zev-1', to: jev-latest}
`, name, priority, base, key)
}

// mergeFileA 模拟 CPA 主配置：带客户端 token、监听端口与路由。
func mergeFileA(keys string) string {
	return "access:\n  api-keys: " + keys + "\ncli-proxy-jev:\n  port: 16231\n  url: local/decide\n  retrytimes: 3\n  jev-list:\n" +
		mergeEntry("base", 10, "base-test", "https://base.example.invalid")
}

// mergeFileB 模拟增量配置：只覆盖端口并替换上游列表。
func mergeFileB() string {
	return "cli-proxy-jev:\n  port: 16232\n  jev-list:\n" +
		mergeEntry("override", 100, "override-test", "https://override.example.invalid")
}

// writeFiles 把多份配置写入临时目录，返回按顺序排列的绝对路径。
func writeFiles(t *testing.T, contents ...string) []string {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, 0, len(contents))
	for i, content := range contents {
		path := filepath.Join(dir, fmt.Sprintf("config-%d.yaml", i))
		writeFixture(t, path, content)
		paths = append(paths, path)
	}
	return paths
}

// unmappedDecision 使用没有候选上游的模型，避免测试真的发起上游请求。
func unmappedDecision() string {
	return strings.Replace(decision, `"model":"Zev-1"`, `"model":"unmapped-model"`, 1)
}

// 给定：两份配置分别给出端口、路由、重试次数和上游列表。
// 当：按 A、B 顺序合并，再按 B、A 顺序合并。
// 那么：后一份覆盖标量冲突，列表整体替换，省略的字段沿用先前的值。
func TestConfigMergePrecedenceAndOrder(t *testing.T) {
	paths := writeFiles(t, mergeFileA("[client-a]"), mergeFileB())
	cfg, err := loadConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.port != 16232 || cfg.path != "/local/decide" || cfg.retryTimes != 3 {
		t.Fatalf("unexpected merged values: port=%d path=%s retry=%d", cfg.port, cfg.path, cfg.retryTimes)
	}
	if len(cfg.upstreams) != 1 || cfg.upstreams[0].requestURL != "https://override.example.invalid/v1/systemone" {
		t.Fatalf("unexpected merged upstream list: %+v", cfg.upstreams)
	}
	if !cfg.allows("client-a") {
		t.Fatal("omitted client key was not inherited")
	}
	reversed, err := loadConfig([]string{paths[1], paths[0]})
	if err != nil {
		t.Fatal(err)
	}
	if reversed.port != 16231 || len(reversed.upstreams) != 1 ||
		reversed.upstreams[0].requestURL != "https://base.example.invalid/v1/systemone" {
		t.Fatalf("file order was not honoured: port=%d upstream=%+v", reversed.port, reversed.upstreams)
	}
}

// 给定：两份配置各自给出客户端 token 列表和上游列表。
// 当：合并两份配置。
// 那么：列表整体替换而不是拼接，先前列出的 token 与上游都失效。
func TestConfigMergeListsAreReplaced(t *testing.T) {
	first := "access:\n  api-keys: [client-a, client-b]\ncli-proxy-jev:\n  port: 16231\n  url: local/decide\n  jev-list:\n" +
		mergeEntry("first", 10, "first-test", "https://first.example.invalid") +
		mergeEntry("second", 20, "second-test", "https://second.example.invalid")
	second := "access:\n  api-keys: [client-c]\ncli-proxy-jev:\n  jev-list:\n" +
		mergeEntry("third", 30, "third-test", "https://third.example.invalid")
	paths := writeFiles(t, first, second)
	cfg, err := loadConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.allows("client-c") || cfg.allows("client-a") || cfg.allows("client-b") {
		t.Fatal("client key list was not replaced")
	}
	if len(cfg.upstreams) != 1 || cfg.upstreams[0].apiKey != "third-test" {
		t.Fatalf("upstream list was not replaced: %+v", cfg.upstreams)
	}
}

// 给定：两份配置各自只写一部分字段，互不完整。
// 当：合并两份配置。
// 那么：合并结果完整可用，字段互不覆盖。
func TestConfigMergeIndependentPartialConfigs(t *testing.T) {
	access := "access:\n  api-keys: [client-a]\n"
	server := "cli-proxy-jev:\n  port: 16231\n  url: local/decide\n  jev-list:\n" +
		mergeEntry("only", 10, "only-test", "https://only.example.invalid")
	paths := writeFiles(t, access, server)
	cfg, err := loadConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.port != 16231 || cfg.path != "/local/decide" || !cfg.allows("client-a") || len(cfg.upstreams) != 1 {
		t.Fatalf("unexpected merged config: %+v", cfg)
	}
	if _, err := loadConfig([]string{paths[0]}); err != errConfig {
		t.Fatal("expected a partial configuration to fail on its own")
	}
}

// 给定：配置只声明旧段名 cpa-jev-server，或同时声明新旧两个段。
// 当：读取配置并检查 CPA 客户端 token。
// 那么：旧段名被当作无关字段忽略；只有旧段名时缺少新段而失败；两段并存时以新段为准。
func TestLegacyConfigSectionIsIgnored(t *testing.T) {
	current := fixture("https://example.invalid", "http://127.0.0.1:1", "[client-a]")
	legacy := strings.Replace(current, "\ncli-proxy-jev:", "\ncpa-jev-server:", 1)
	if _, err := parseConfig([]byte(legacy)); err != errConfig {
		t.Fatal("expected the legacy section to be ignored")
	}
	both := current + "cpa-jev-server:\n  port: 1\n  url: legacy/decide\n  jev-list: []\n"
	cfg, err := parseConfig([]byte(both))
	if err != nil || cfg.port != 16231 || cfg.path != "/local/decide" || !cfg.allows("client-a") {
		t.Fatalf("expected the current section to win: port=%d path=%s error=%v", cfg.port, cfg.path, err)
	}
}

// 给定：多份配置里有无效 YAML、被网关消费映射中的重复键或合并键，或者显式 null。
// 当：合并多份配置。
// 那么：全部被拒绝，结构错误不会被另一份文件掩盖。
func TestConfigMergeRejectsInvalidInput(t *testing.T) {
	valid := mergeFileA("[client-a]")
	server := valid[strings.Index(valid, "cli-proxy-jev:"):]
	cases := []struct {
		name       string
		first      string
		last       string
		badInFirst bool
	}{
		{name: "invalid yaml", first: valid, last: "cli-proxy-jev: ["},
		{name: "duplicate access key", first: "access:\n  api-keys: [client-a]\n  api-keys: [client-b]\n" + server, last: valid, badInFirst: true},
		{name: "merge key", first: "cli-proxy-jev:\n  <<: {port: 16231}\n  url: local/decide\n  jev-list: []\n", last: valid, badInFirst: true},
		{name: "duplicate root key", first: valid, last: "cli-proxy-jev:\n  port: 16232\ncli-proxy-jev:\n  port: 16233\n"},
		{name: "duplicate upstream key", first: "cli-proxy-jev:\n  jev-list:\n    - name: dup\n      name: dup2\n      enabled: true\n", last: valid, badInFirst: true},
		{name: "null port", first: valid, last: "cli-proxy-jev:\n  port: null\n"},
		{name: "null jev-list", first: valid, last: "cli-proxy-jev:\n  jev-list: null\n"},
		{name: "null api-keys", first: valid, last: "access:\n  api-keys: null\n"},
		{name: "null section", first: valid, last: "cli-proxy-jev: null\n"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			paths := writeFiles(t, tt.first, tt.last)
			if _, err := loadConfig(paths); err != errConfig {
				t.Fatal("expected the merged configuration to be rejected")
			}
			broken := paths[1]
			if tt.badInFirst {
				broken = paths[0]
			}
			if _, err := loadConfig([]string{broken}); err != errConfig {
				t.Fatal("expected the broken configuration to be rejected on its own")
			}
		})
	}
}

// 给定：先前的文件把字段写成 null，后面的文件给出真实值。
// 当：合并两份配置。
// 那么：null 只是一个普通值，不会删除字段，后者照常覆盖它。
func TestConfigMergeNullDoesNotDeleteLaterValue(t *testing.T) {
	first := "access:\n  api-keys: null\ncli-proxy-jev:\n  port: null\n  url: local/decide\n  jev-list: null\n"
	paths := writeFiles(t, first, mergeFileA("[client-a]"))
	cfg, err := loadConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.allows("client-a") || cfg.port != 16231 || cfg.path != "/local/decide" || len(cfg.upstreams) != 1 {
		t.Fatalf("unexpected merged config: %+v", cfg)
	}
}

// 给定：CPA 配置里带有网关并不关心的其他段，其中包含重复键。
// 当：读取并合并配置。
// 那么：不受影响的段照常保留，配置仍可加载。
func TestConfigMergeKeepsUnrelatedContent(t *testing.T) {
	first := "management: {secret-key: admin-test}\nplugins: {configs: {jev: {api_key: a, api_key: b}}}\n" + mergeFileA("[client-a]")
	paths := writeFiles(t, first, mergeFileB())
	cfg, err := loadConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.port != 16232 || !cfg.allows("client-a") {
		t.Fatalf("unexpected merged config: port=%d", cfg.port)
	}
}

// 给定：两份配置共同决定运行时行为，其中一份可以热更新。
// 当：改动其中一份文件后再次请求。
// 那么：有效的改动立即生效，无效的配置让请求返回 503，且不留缓存回退。
func TestConfigMergeHotReloadFailsClosed(t *testing.T) {
	paths := writeFiles(t, mergeFileA("[client-a]"), mergeFileB())
	h, listen, err := NewHandler(paths...)
	if err != nil {
		t.Fatal(err)
	}
	if listen.port != 16232 {
		t.Fatalf("unexpected startup port: %d", listen.port)
	}
	writeFixture(t, paths[1], "cli-proxy-jev: [")
	if w := call(h, http.MethodPost, route, strings.NewReader(unmappedDecision()), "client-a"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("invalid merged configuration status=%d", w.Code)
	}
	writeFixture(t, paths[0], "access: [")
	if w := call(h, http.MethodPost, route, strings.NewReader(unmappedDecision()), "client-a"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("invalid first configuration status=%d", w.Code)
	}
	writeFixture(t, paths[0], mergeFileA("[client-b]"))
	writeFixture(t, paths[1], mergeFileB())
	if w := call(h, http.MethodPost, route, strings.NewReader(unmappedDecision()), "client-a"); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked client key status=%d", w.Code)
	}
	if w := call(h, http.MethodPost, route, strings.NewReader(unmappedDecision()), "client-b"); w.Code != http.StatusBadRequest {
		t.Fatalf("rotated client key status=%d", w.Code)
	}
}

// 给定：两份配置分别给出监听地址和路由。
// 当：启动服务后再改动监听地址和路由。
// 那么：启动时的地址与路由保持不变，重启后才生效。
func TestConfigMergeKeepsStartupListenerAndRoute(t *testing.T) {
	paths := writeFiles(t, mergeFileA("[client-a]"), "cli-proxy-jev:\n  host: 127.0.0.1\n")
	h, listen, err := NewHandler(paths...)
	if err != nil {
		t.Fatal(err)
	}
	if listen.host != "127.0.0.1" || listen.port != 16231 {
		t.Fatalf("unexpected startup listener: %+v", listen)
	}
	writeFixture(t, paths[1], "cli-proxy-jev:\n  host: 127.0.0.2\n")
	if w := call(h, http.MethodPost, route, strings.NewReader(unmappedDecision()), "client-a"); w.Code != http.StatusBadRequest {
		t.Fatalf("startup route changed at runtime: status=%d", w.Code)
	}
	fresh, changed, err := NewHandler(paths...)
	if err != nil {
		t.Fatal(err)
	}
	if changed.host != "127.0.0.2" || fresh.(*handler).path != "/local/decide" {
		t.Fatalf("restart did not pick up the new listener: %+v", changed)
	}
}

// 给定：单份配置超过 8 MiB，或包含多个 YAML 文档。
// 当：读取配置文件。
// 那么：直接拒绝，不做部分解析。
func TestConfigFileLimits(t *testing.T) {
	dir := t.TempDir()
	oversized := filepath.Join(dir, "oversized.yaml")
	padding := strings.Repeat("# padding line for the size limit\n", 1<<12)
	var builder strings.Builder
	builder.WriteString("access: {api-keys: [client-a]}\n")
	for builder.Len() <= maxConfigBytes {
		builder.WriteString(padding)
	}
	if err := os.WriteFile(oversized, []byte(builder.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig([]string{oversized}); err != errConfig {
		t.Fatal("expected the oversized configuration to be rejected")
	}
	multi := filepath.Join(dir, "multi.yaml")
	writeFixture(t, multi, "access: {api-keys: [client-a]}\n---\naccess: {api-keys: [client-b]}\n")
	if _, err := loadConfig([]string{multi}); err != errConfig {
		t.Fatal("expected the multi document configuration to be rejected")
	}
	if _, err := loadConfig(nil); err != errConfig {
		t.Fatal("expected an empty configuration list to be rejected")
	}
	if _, err := loadConfig([]string{"a", "b", "c"}); err != errConfig {
		t.Fatal("expected more than two configuration files to be rejected")
	}
}

// 给定：两份文件分别配置客户端鉴权和上游，且上游连接到本机 TLS 模拟服务。
// 当：通过合并后的路由发送一条 System One 决策。
// 那么：上游收到一次改写后的请求，客户端收到 HTTP 200 和原始决策结果。
func TestDecisionWithLayeredConfig(t *testing.T) {
	var calls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "jev-latest" ||
			r.Method != http.MethodPost || r.URL.Path != upstreamPath || r.Header.Get("Authorization") != "Bearer overlay-test" {
			t.Error("unexpected upstream request")
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer origin.Close()
	base := "access: {api-keys: [client-a]}\ncli-proxy-jev:\n  port: 16231\n  url: local/decide\n  jev-list: []\n"
	overlay := "cli-proxy-jev:\n  jev-list:\n" + mergeEntry("overlay", 100, "overlay-test", origin.URL)
	h, _, err := NewHandler(writeFiles(t, base, overlay)...)
	if err != nil {
		t.Fatal(err)
	}
	trustFixture(h.(*handler), origin)
	w := call(h, http.MethodPost, route, strings.NewReader(decision), "client-a")
	if w.Code != http.StatusOK || w.Body.String() != answer || calls.Load() != 1 {
		t.Fatalf("status=%d upstream calls=%d", w.Code, calls.Load())
	}
}
