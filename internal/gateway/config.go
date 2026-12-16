package gateway

import (
	"bytes"
	"crypto/subtle"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	maxConfigBytes = 8 << 20
	upstreamPath   = "/v1/systemone"
	maxRetryTimes  = 10
)

var errConfig = errors.New("gateway configuration unavailable or invalid")

type upstream struct {
	requestURL string
	apiKey     string
	proxy      *url.URL
	priority   int
	models     map[string]string
}

type config struct {
	host       string
	port       int
	path       string
	keys       []string
	upstreams  []upstream
	retryTimes int
}

func loadConfig(path string) (config, error) {
	file, err := os.Open(path)
	if err != nil {
		return config{}, errConfig
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxConfigBytes+1))
	if err != nil || len(data) > maxConfigBytes {
		return config{}, errConfig
	}
	return parseConfig(data)
}

func parseConfig(data []byte) (config, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document, extra yaml.Node
	if decoder.Decode(&document) != nil || len(document.Content) != 1 || decoder.Decode(&extra) != io.EOF {
		return config{}, errConfig
	}
	root := document.Content[0]
	keys := field(field(root, "access"), "api-keys")
	server := field(root, "cli-proxy-jev")
	legacy := field(root, "cpa-jev-server")
	if server != nil && legacy != nil {
		return config{}, errConfig
	}
	if server == nil {
		server = legacy
	}
	list := field(server, "jev-list")
	port, okPort := integer(field(server, "port"))
	route := localPath(text(field(server, "url")))
	if !sequence(keys) || !sequence(list) || !okPort || port < 1 || port > 65535 || route == "" {
		return config{}, errConfig
	}
	cfg := config{host: "0.0.0.0", port: port, path: route}
	if node := field(server, "host"); node != nil {
		ip, err := netip.ParseAddr(text(node))
		if err != nil || !ip.Is4() {
			return config{}, errConfig
		}
		cfg.host = ip.String()
	}
	if node := field(server, "retrytimes"); node != nil {
		times, ok := integer(node)
		if !ok || times < 0 || times > maxRetryTimes {
			return config{}, errConfig
		}
		cfg.retryTimes = times
	}
	for _, node := range keys.Content {
		key := strings.TrimSpace(text(node))
		if !validKey(key) {
			return config{}, errConfig
		}
		cfg.keys = append(cfg.keys, key)
	}
	names := make(map[string]bool, len(list.Content))
	for _, item := range list.Content {
		name := text(field(item, "name"))
		enabled := field(item, "enabled")
		if strings.TrimSpace(name) == "" || names[name] || !tagged(enabled, yaml.ScalarNode, "!!bool") {
			return config{}, errConfig
		}
		names[name] = true
		var use bool
		if enabled.Decode(&use) != nil {
			return config{}, errConfig
		}
		if !use {
			continue
		}
		candidate, err := parseUpstream(item, cfg.keys)
		if err != nil {
			return config{}, err
		}
		cfg.upstreams = append(cfg.upstreams, candidate)
	}
	return cfg, nil
}

func parseUpstream(item *yaml.Node, keys []string) (upstream, error) {
	priority, okPriority := integer(field(item, "priority"))
	base := rootURL(text(field(item, "base_url")))
	var proxy *url.URL
	if node := field(item, "proxy_url"); node != nil {
		proxy = rootURL(text(node))
		if proxy == nil || (proxy.Scheme != "http" && proxy.Scheme != "https") {
			return upstream{}, errConfig
		}
	}
	apiKey := strings.TrimSpace(text(field(item, "api_key")))
	mappings := field(item, "model-maps")
	if !okPriority || base == nil || base.Scheme != "https" || !validKey(apiKey) ||
		!sequence(mappings) || len(mappings.Content) == 0 {
		return upstream{}, errConfig
	}
	for _, key := range keys {
		if key == apiKey {
			return upstream{}, errConfig
		}
	}
	models := make(map[string]string, len(mappings.Content))
	for _, mapping := range mappings.Content {
		from := text(field(mapping, "from"))
		to := text(field(mapping, "to"))
		if len(mapping.Content) != 4 || strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" || models[from] != "" {
			return upstream{}, errConfig
		}
		models[from] = to
	}
	base.Path = upstreamPath
	return upstream{requestURL: base.String(), apiKey: apiKey, proxy: proxy, priority: priority, models: models}, nil
}

func (cfg config) candidates(model string) []upstream {
	var matches []upstream
	for _, candidate := range cfg.upstreams {
		if _, ok := candidate.models[model]; ok {
			matches = append(matches, candidate)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return matches[i].priority > matches[j].priority
	})
	return matches
}

// field reads only explicit mapping entries; it does not expand aliases or merges.
func field(node *yaml.Node, name string) *yaml.Node {
	if !tagged(node, yaml.MappingNode, "!!map") {
		return nil
	}
	seen := make(map[string]bool, len(node.Content)/2)
	var value *yaml.Node
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		if !tagged(key, yaml.ScalarNode, "!!str") || key.Value == "<<" || seen[key.Value] {
			return nil
		}
		seen[key.Value] = true
		if key.Value == name {
			value = node.Content[i+1]
		}
	}
	return value
}

func tagged(node *yaml.Node, kind yaml.Kind, tag string) bool {
	return node != nil && node.Kind == kind && node.ShortTag() == tag
}

func sequence(node *yaml.Node) bool {
	return tagged(node, yaml.SequenceNode, "!!seq")
}

func text(node *yaml.Node) string {
	if tagged(node, yaml.ScalarNode, "!!str") {
		return node.Value
	}
	return ""
}

func integer(node *yaml.Node) (int, bool) {
	if !tagged(node, yaml.ScalarNode, "!!int") {
		return 0, false
	}
	n, err := strconv.Atoi(node.Value)
	return n, err == nil
}

func validKey(key string) bool {
	return key != "" && strings.IndexFunc(key, func(r rune) bool {
		return r <= ' ' || r >= '\x7f' || r == ','
	}) == -1
}

func (cfg config) allows(key string) bool {
	match := 0
	for _, allowed := range cfg.keys {
		match |= subtle.ConstantTimeCompare([]byte(key), []byte(allowed))
	}
	return match == 1
}

func rootURL(value string) *url.URL {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.ForceQuery || u.RawQuery != "" || strings.Contains(value, "#") {
		return nil
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil
		}
	}
	return u
}

func localPath(value string) string {
	value = strings.TrimPrefix(value, "/")
	if value == "" || strings.HasSuffix(value, "/") {
		return ""
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.IndexFunc(segment, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.~", r))
		}) != -1 {
			return ""
		}
	}
	return "/" + value
}
