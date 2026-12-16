package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	maxRequestBytes  = 1 << 20
	maxResponseBytes = 4 << 20
	upstreamTimeout  = 30 * time.Second
)

// ListenConfig holds the bind address from the startup configuration.
type ListenConfig struct {
	host string
	port int
}

func (c ListenConfig) Address(hostOverride *string) (string, error) {
	host := c.host
	if hostOverride != nil {
		host = *hostOverride
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() {
		return "", errors.New("--host (or -H) must be an IPv4 address")
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(c.port)), nil
}

// NewHandler loads the startup listener and route from the CPA configuration.
//
// configPaths are read and merged in the given order; later files override earlier ones.
// The listener and route stay fixed for the lifetime of the process, while every request
// re-reads and re-merges all files.
func NewHandler(configPaths ...string) (http.Handler, ListenConfig, error) {
	if len(configPaths) == 0 || len(configPaths) > maxConfigFiles {
		return nil, ListenConfig{}, errConfig
	}
	paths := make([]string, 0, len(configPaths))
	for _, configPath := range configPaths {
		if !filepath.IsAbs(configPath) {
			return nil, ListenConfig{}, errConfig
		}
		paths = append(paths, configPath)
	}
	cfg, err := loadConfig(paths)
	if err != nil {
		return nil, ListenConfig{}, err
	}
	return &handler{
		path:       cfg.path,
		readConfig: func() (config, error) { return loadConfig(paths) },
		transport:  http.DefaultTransport.(*http.Transport).Clone(),
		timeout:    upstreamTimeout,
	}, ListenConfig{host: cfg.host, port: cfg.port}, nil
}

type handler struct {
	path       string
	readConfig func() (config, error)
	transport  *http.Transport
	timeout    time.Duration
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != h.path || r.URL.RawPath != "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	key := bearer(r.Header.Values("Authorization"))
	if _, ok := h.authorize(w, key); !ok {
		return
	}
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeError(w, http.StatusBadRequest, "could not read request body")
		}
		return
	}
	fields, model, valid := readDecision(payload)
	if !valid {
		writeError(w, http.StatusBadRequest, "expected a non-streaming System One request")
		return
	}

	// Use the same fresh snapshot for the second authorization and routing.
	cfg, ok := h.authorize(w, key)
	if !ok {
		return
	}
	candidates := cfg.candidates(model)
	if len(candidates) == 0 {
		writeError(w, http.StatusBadRequest, "model is not configured")
		return
	}
	h.forward(w, r, candidates, cfg.retryTimes, model, fields)
}

func bearer(headers []string) string {
	if len(headers) != 1 {
		return ""
	}
	scheme, key, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !validKey(key) {
		return ""
	}
	return key
}

func (h *handler) authorize(w http.ResponseWriter, key string) (config, bool) {
	if key != "" {
		cfg, err := h.readConfig()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "gateway configuration unavailable")
			return config{}, false
		}
		if cfg.allows(key) {
			return cfg, true
		}
	}
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, "invalid or missing client key")
	return config{}, false
}

type attemptResult struct {
	status    int
	body      []byte
	message   string
	retry     bool
	notBefore time.Time
}

func (h *handler) forward(w http.ResponseWriter, r *http.Request, candidates []upstream, retryTimes int, model string, fields map[string]json.RawMessage) {
	// All attempts share one deadline, including time spent waiting to retry.
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	var result attemptResult
	for i, selected := range candidates {
		fields["model"], _ = json.Marshal(selected.models[model])
		payload, err := json.Marshal(fields)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid System One request")
			return
		}
		for attempt := 0; attempt <= retryTimes; attempt++ {
			if ctx.Err() != nil {
				writeError(w, http.StatusGatewayTimeout, "upstream timed out")
				return
			}
			result = h.attempt(ctx, selected, payload)
			if !result.retry {
				result.write(w)
				return
			}
			if attempt < retryTimes {
				if !waitToRetry(ctx, result.notBefore) {
					result.write(w)
					return
				}
			} else if i == len(candidates)-1 {
				result.write(w)
				return
			}
		}
	}
}

var errBeforeConnect = errors.New("TCP connection failed before submitting decision")

func (h *handler) attempt(ctx context.Context, selected upstream, payload []byte) attemptResult {
	// Wrap the reader to leave GetBody nil. Do not copy client headers.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, selected.requestURL, io.NopCloser(bytes.NewReader(payload)))
	if err != nil {
		return attemptResult{status: http.StatusBadGateway, message: "upstream request failed"}
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+selected.apiKey)

	transport := h.transport.Clone()
	transport.Proxy = nil // A direct upstream must not inherit environment proxies.
	if selected.proxy != nil {
		transport.Proxy = http.ProxyURL(selected.proxy)
	}
	// Only tag TCP dial failures, not TLS or errors on a live connection.
	dial := transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		var netErr net.Error
		if conn == nil && err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) &&
			!errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &netErr) && netErr.Timeout()) {
			return nil, errBeforeConnect
		}
		return conn, err
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		result := upstreamError(ctx, err)
		result.retry = ctx.Err() == nil && errors.Is(err, errBeforeConnect)
		return result
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return attemptResult{status: http.StatusTooManyRequests, message: "upstream rate limited the request", retry: true,
			notBefore: retryAt(resp.Header.Get("Retry-After"), time.Now())}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return attemptResult{status: http.StatusBadGateway, message: "upstream rejected the request"}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return upstreamError(ctx, err)
	}
	if len(body) > maxResponseBytes || !json.Valid(body) {
		return attemptResult{status: http.StatusBadGateway, message: "invalid upstream response"}
	}
	return attemptResult{status: resp.StatusCode, body: body}
}

func retryAt(value string, now time.Time) time.Time {
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		// A longer delay cannot fit within this gateway's request deadline.
		seconds = min(seconds, int(upstreamTimeout/time.Second)+1)
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if date, err := http.ParseTime(value); err == nil {
		return date
	}
	return now.Add(250 * time.Millisecond)
}

func waitToRetry(ctx context.Context, notBefore time.Time) bool {
	if deadline, ok := ctx.Deadline(); ok && !notBefore.Before(deadline) {
		return false
	}
	if delay := time.Until(notBefore); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
		}
	}
	return ctx.Err() == nil
}

func upstreamError(ctx context.Context, err error) attemptResult {
	var netErr net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) {
		return attemptResult{status: http.StatusGatewayTimeout, message: "upstream timed out"}
	}
	return attemptResult{status: http.StatusBadGateway, message: "upstream request failed"}
}

func (result attemptResult) write(w http.ResponseWriter) {
	if result.message != "" {
		writeError(w, result.status, result.message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(result.status)
	_, _ = w.Write(result.body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
