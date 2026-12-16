package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// 给定：两个启用的候选都接受同一个客户端别名，主候选始终返回 429。
// 当：客户端传入 jev-latest，且 retrytimes 为 2。
// 那么：主候选收到三次 Zev-1，随后备用候选收到一次自己的模型名并返回答案。
func TestRetryBudgetThenFallbackWithModelMapping(t *testing.T) {
	type seen struct{ model, auth string }
	requests := make(chan seen, 8)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var fields map[string]json.RawMessage
		var model string
		if json.NewDecoder(r.Body).Decode(&fields) != nil || json.Unmarshal(fields["model"], &model) != nil ||
			string(fields["extra"]) != "9007199254740993" || r.URL.Path != upstreamPath {
			t.Error("unexpected decision payload")
		}
		auth := r.Header.Get("Authorization")
		select {
		case requests <- seen{model, auth}:
		default:
			t.Error("too many attempts")
		}
		if auth == "Bearer primary-test" {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer origin.Close()
	var connects atomic.Int32
	proxy := proxyTo(t, origin.Listener.Addr().String(), &connects)
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	writeFixture(t, path, retryFixture("2", origin.URL, proxy.URL))
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	trustFixture(h.(*handler), origin)
	w := call(h, "POST", route, strings.NewReader(aliasDecision()), "client-a")
	close(requests)
	var got []seen
	for req := range requests {
		got = append(got, req)
	}
	primary := seen{"Zev-1", "Bearer primary-test"}
	want := []seen{primary, primary, primary, {"backup-model", "Bearer backup-test"}}
	if !reflect.DeepEqual(got, want) || w.Code != 200 || w.Body.String() != answer || connects.Load() != 4 {
		t.Fatalf("status=%d attempts=%v CONNECTs=%d", w.Code, got, connects.Load())
	}
}

// 给定：首次拨号在建立代理连接前失败，且 retrytimes 为 0。
// 当：还有同一别名的备用候选。
// 那么：跳过同一候选的重试，备用候选只收到一次决策。
func TestFallbackAfterProxyDialFailure(t *testing.T) {
	var calls, dials atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer backup-test" {
			t.Error("expected only the backup to receive the decision")
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer origin.Close()
	var connects atomic.Int32
	proxy := proxyTo(t, origin.Listener.Addr().String(), &connects)
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	writeFixture(t, path, retryFixture("0", origin.URL, proxy.URL))
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	transport := h.(*handler).transport
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return nil, errors.New("mock proxy connection refused")
		}
		return dial(ctx, network, address)
	}
	trustFixture(h.(*handler), origin)
	w := call(h, "POST", route, strings.NewReader(aliasDecision()), "client-a")
	if w.Code != 200 || calls.Load() != 1 || dials.Load() != 2 || connects.Load() != 1 {
		t.Fatalf("status=%d calls=%d dials=%d CONNECTs=%d", w.Code, calls.Load(), dials.Load(), connects.Load())
	}
}

// 给定：主候选发出明确限流，且要求等待超过总时限。
// 当：同一候选仍有剩余重试次数。
// 那么：保留 429，不越过等待时间发出重试或切换请求。
func TestRetryAfterBeyondDeadline(t *testing.T) {
	var calls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer origin.Close()
	var connects atomic.Int32
	proxy := proxyTo(t, origin.Listener.Addr().String(), &connects)
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "synthetic.yaml")
	writeFixture(t, path, retryFixture("2", origin.URL, proxy.URL))
	h, _, err := NewHandler(path)
	if err != nil {
		t.Fatal(err)
	}
	trustFixture(h.(*handler), origin)
	if w := call(h, "POST", route, strings.NewReader(aliasDecision()), "client-a"); w.Code != 429 || calls.Load() != 1 || connects.Load() != 1 {
		t.Fatalf("status=%d calls=%d CONNECTs=%d", w.Code, calls.Load(), connects.Load())
	}
}

// 给定：缺省、有效、越界或非整数的 retrytimes。
// 当：解析合成配置。
// 那么：缺省为 0，只接受 0–10 的整数。
func TestRetryTimesConfiguration(t *testing.T) {
	base := fixture("https://example.invalid", "http://127.0.0.1:1", "[client-a]")
	if cfg, err := parseConfig([]byte(base)); err != nil || cfg.retryTimes != 0 {
		t.Fatal("omitted retrytimes did not default to zero")
	}
	if cfg, err := parseConfig([]byte(retryFixture("2", "https://example.invalid", "http://127.0.0.1:1"))); err != nil || cfg.retryTimes != 2 {
		t.Fatal("valid retrytimes was not parsed")
	}
	for _, value := range []string{"-1", "11", "null", "1.5", `"2"`, "2\n  retrytimes: 3"} {
		if _, err := parseConfig([]byte(retryFixture(value, "https://example.invalid", "http://127.0.0.1:1"))); err != errConfig {
			t.Errorf("invalid retrytimes accepted: %q", value)
		}
	}
}

func retryFixture(times, base, proxy string) string {
	prefix, _, _ := strings.Cut(fixture(base, proxy, "[client-a]"), "  jev-list:\n")
	return prefix + "  retrytimes: " + times + "\n  jev-list:\n" +
		strings.Replace(entry("backup", true, 10, "backup-test", base, proxy), "{from: 'Zev-1', to: jev-latest}", "{from: jev-latest, to: backup-model}", 1) +
		strings.Replace(entry("primary", true, 100, "primary-test", base, proxy), "{from: 'Zev-1', to: jev-latest}", "{from: jev-latest, to: 'Zev-1'}", 1)
}

func aliasDecision() string {
	return strings.Replace(decision, `"model":"Zev-1"`, `"model":"jev-latest"`, 1)
}
