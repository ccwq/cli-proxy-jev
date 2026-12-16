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
	// maxConfigFiles 是同时生效的配置文件数量上限。
	maxConfigFiles = 2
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

// loadConfig 按给定顺序读取一个或多个配置文件，返回合并后的最终配置。
//
// 每个文件单独做结构校验（重复键、合并键），再按顺序递归合并，最后统一做语义校验。
// 因此单份文件可以只写一部分字段，但结构错误不会被后一个文件覆盖掉。
func loadConfig(paths []string) (config, error) {
	if len(paths) == 0 || len(paths) > maxConfigFiles {
		return config{}, errConfig
	}
	merged := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, path := range paths {
		root, err := readConfigFile(path)
		if err != nil {
			return config{}, err
		}
		if err := checkStructure(root); err != nil {
			return config{}, err
		}
		merged = mergeNodes(merged, root)
	}
	return parseRoot(merged)
}

// readConfigFile 读取单个配置文件；单文件的大小上限与单文档限制都在这里生效。
func readConfigFile(path string) (*yaml.Node, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errConfig
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxConfigBytes+1))
	if err != nil || len(data) > maxConfigBytes {
		return nil, errConfig
	}
	return decodeDocument(data)
}

// decodeDocument 解析单个 YAML 文档，只接受单文档且根节点为映射。
func decodeDocument(data []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document, extra yaml.Node
	if decoder.Decode(&document) != nil || len(document.Content) != 1 || decoder.Decode(&extra) != io.EOF {
		return nil, errConfig
	}
	root := document.Content[0]
	if !tagged(root, yaml.MappingNode, "!!map") {
		return nil, errConfig
	}
	return root, nil
}

// parseConfig 解析单份 YAML 文本，等价于只有一个文件的合并结果。
func parseConfig(data []byte) (config, error) {
	root, err := decodeDocument(data)
	if err != nil {
		return config{}, err
	}
	if err := checkStructure(root); err != nil {
		return config{}, err
	}
	return parseRoot(root)
}

// checkStructure 校验网关会消费的映射结构：不允许重复键，也不支持 YAML 合并键 "<<"。
// 该检查在合并之前逐文件执行，避免结构错误被后一个文件的同名段覆盖掉。
func checkStructure(root *yaml.Node) error {
	if err := checkMapping(root); err != nil {
		return err
	}
	if access := lookup(root, "access"); access != nil {
		if err := checkMapping(access); err != nil {
			return err
		}
	}
	server := lookup(root, "cli-proxy-jev")
	if server == nil {
		return nil
	}
	if err := checkMapping(server); err != nil {
		return err
	}
	list := lookup(server, "jev-list")
	if !sequence(list) {
		return nil
	}
	for _, item := range list.Content {
		if err := checkMapping(item); err != nil {
			return err
		}
		mappings := lookup(item, "model-maps")
		if !sequence(mappings) {
			continue
		}
		for _, mapping := range mappings.Content {
			if err := checkMapping(mapping); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkMapping 校验映射没有重复键，也不使用合并键；非映射节点留给语义校验处理。
func checkMapping(node *yaml.Node) error {
	if !tagged(node, yaml.MappingNode, "!!map") {
		return nil
	}
	seen := make(map[string]bool, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if !tagged(key, yaml.ScalarNode, "!!str") || key.Value == "<<" {
			return errConfig
		}
		if seen[key.Value] {
			return errConfig
		}
		seen[key.Value] = true
	}
	return nil
}

// lookup 读取映射里的原始字段值，不做严格性判断；严格性由 checkMapping 负责。
func lookup(node *yaml.Node, name string) *yaml.Node {
	if !tagged(node, yaml.MappingNode, "!!map") {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if tagged(key, yaml.ScalarNode, "!!str") && key.Value == name {
			return node.Content[i+1]
		}
	}
	return nil
}

// mergeNodes 递归合并两个节点：两侧都是映射时按键递归合并，
// 其余情况（标量、列表、类型冲突）一律以后者为准。
// 列表整体替换，不做拼接；省略的字段沿用先前的值；显式 null 也是一个值，交由语义校验处理。
func mergeNodes(base, over *yaml.Node) *yaml.Node {
	if !tagged(base, yaml.MappingNode, "!!map") || !tagged(over, yaml.MappingNode, "!!map") {
		return over
	}
	merged := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	positions := make(map[string]int, len(base.Content)/2)
	for i := 0; i+1 < len(base.Content); i += 2 {
		key := base.Content[i]
		merged.Content = append(merged.Content, key, base.Content[i+1])
		positions[key.Value] = len(merged.Content) - 2
	}
	for i := 0; i+1 < len(over.Content); i += 2 {
		key := over.Content[i]
		value := over.Content[i+1]
		if at, ok := positions[key.Value]; ok {
			merged.Content[at+1] = mergeNodes(merged.Content[at+1], value)
			continue
		}
		positions[key.Value] = len(merged.Content)
		merged.Content = append(merged.Content, key, value)
	}
	return merged
}

// parseRoot 对合并后的最终配置做语义校验。
func parseRoot(root *yaml.Node) (config, error) {
	keys := field(field(root, "access"), "api-keys")
	server := field(root, "cli-proxy-jev")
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
