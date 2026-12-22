// Package prober prepares target manifests and executes HTTP(S) probes.
package prober

import (
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
)

const defaultTargetTimeout = 60 * time.Second

type manifest struct {
	Targets []manifestTarget `yaml:"targets"`
}

type manifestTarget struct {
	Name          string            `yaml:"name"`
	URL           string            `yaml:"url"`
	Method        string            `yaml:"method"`
	Timeout       int               `yaml:"timeout"`
	Retries       int               `yaml:"retries"`
	Disabled      bool              `yaml:"disabled"`
	SSLSkipVerify bool              `yaml:"ssl_skip_verify"`
	Headers       map[string]string `yaml:"headers"`
	Body          string            `yaml:"body"`
	Assertions    []string          `yaml:"assertions"`
	Tags          map[string]string `yaml:"tags"`
	DependsOn     []string          `yaml:"depends_on"`
	AlwaysRun     bool              `yaml:"always_run"`
}

// Plan is the prepared form of a manifest's targets. Only Prepare builds one,
// and Execute accepts nothing else.
type Plan struct {
	total   int
	enabled []preparedTarget
	skipped []skippedTarget
}

// skippedTarget holds the metadata needed to report a disabled target.
type skippedTarget struct {
	name   string
	url    string
	method string
	tags   map[string]string
}

// preparedTarget is a normalized enabled target with precomputed request
// headers, Host override, transport client key, resolved dependencies, and
// compiled assertions.
type preparedTarget struct {
	name       string
	url        string
	parsedURL  *url.URL
	method     string
	timeout    time.Duration
	attempts   int
	headers    http.Header
	host       string
	clientKey  clientKey
	body       string
	tags       map[string]string
	assertions assertionSet
	dependsOn  []int
	alwaysRun  bool
}

// Prepare loads the manifest at path, checks its structure, applies target
// defaults, and compiles the assertions of every enabled target. Disabled
// targets are checked structurally but their assertions are not compiled.
func Prepare(path string) (Plan, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- user-supplied manifest path from CLI
	if err != nil {
		return Plan{}, fmt.Errorf("read config %q: %w", path, err)
	}

	var cfg manifest
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Plan{}, fmt.Errorf("parse config %q: %w", path, err)
	}

	plan, err := normalizeTargets(cfg.Targets)
	if err != nil {
		return Plan{}, fmt.Errorf("validate config: %w", err)
	}

	enabledIdx := 0
	for _, target := range cfg.Targets {
		if target.Disabled {
			continue
		}

		assertions, err := compileAssertions(target.Name, target.Assertions)
		if err != nil {
			return Plan{}, err
		}
		plan.enabled[enabledIdx].assertions = assertions
		enabledIdx++
	}

	return plan, nil
}

func normalizeTargets(raw []manifestTarget) (Plan, error) {
	if len(raw) == 0 {
		return Plan{}, fmt.Errorf("at least one target is required")
	}

	targetIndex := make(map[string]int, len(raw))
	enabledIndex := make(map[string]int, len(raw))
	plan := Plan{
		total:   len(raw),
		enabled: make([]preparedTarget, 0, len(raw)),
	}
	for i, target := range raw {
		if strings.TrimSpace(target.Name) == "" {
			return Plan{}, fmt.Errorf("target %d: name is required", i)
		}
		if _, ok := targetIndex[target.Name]; ok {
			return Plan{}, fmt.Errorf("target %q: duplicate name", target.Name)
		}
		targetIndex[target.Name] = i

		if strings.TrimSpace(target.URL) == "" {
			return Plan{}, fmt.Errorf("target %q: url is required", target.Name)
		}
		parsedURL, err := url.Parse(target.URL)
		if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
			return Plan{}, fmt.Errorf("target %q: invalid url %q", target.Name, target.URL)
		}
		if scheme := strings.ToLower(parsedURL.Scheme); scheme != "http" && scheme != "https" {
			return Plan{}, fmt.Errorf("target %q: unsupported url scheme %q", target.Name, parsedURL.Scheme)
		}

		method := target.Method
		if method == "" {
			method = http.MethodGet
		}
		if strings.ToUpper(method) != method {
			return Plan{}, fmt.Errorf("target %q: method must be uppercase", target.Name)
		}
		if !validHTTPMethod(method) {
			return Plan{}, fmt.Errorf("target %q: unsupported method %q", target.Name, target.Method)
		}

		if target.Timeout < 0 {
			return Plan{}, fmt.Errorf("target %q: timeout must be greater than or equal to 0", target.Name)
		}
		timeout := defaultTargetTimeout
		if target.Timeout > 0 {
			timeout = time.Duration(target.Timeout) * time.Second
		}

		if target.Retries < 0 {
			return Plan{}, fmt.Errorf("target %q: retries must be greater than or equal to 0", target.Name)
		}

		headers, hostOverride, hostServerName, err := normalizeHeaders(target.Name, target.Headers)
		if err != nil {
			return Plan{}, err
		}

		if err := validateTargetDependencies(target); err != nil {
			return Plan{}, err
		}

		if target.Disabled {
			plan.skipped = append(plan.skipped, skippedTarget{
				name:   target.Name,
				url:    target.URL,
				method: method,
				tags:   target.Tags,
			})
			continue
		}

		key := clientKey{sslSkipVerify: target.SSLSkipVerify}
		if strings.EqualFold(parsedURL.Scheme, "https") && hostServerName != "" {
			key.serverName = hostServerName
		}

		enabledIndex[target.Name] = len(plan.enabled)
		plan.enabled = append(plan.enabled, preparedTarget{
			name:      target.Name,
			url:       target.URL,
			parsedURL: parsedURL,
			method:    method,
			timeout:   timeout,
			attempts:  target.Retries + 1,
			headers:   headers,
			host:      hostOverride,
			clientKey: key,
			body:      target.Body,
			tags:      target.Tags,
			alwaysRun: target.AlwaysRun,
		})
	}

	if err := validateDependencyGraph(raw, targetIndex); err != nil {
		return Plan{}, err
	}

	enabledIdx := 0
	for _, target := range raw {
		if target.Disabled {
			continue
		}
		if len(target.DependsOn) > 0 {
			deps := make([]int, len(target.DependsOn))
			for j, dep := range target.DependsOn {
				deps[j] = enabledIndex[dep]
			}
			plan.enabled[enabledIdx].dependsOn = deps
		}
		enabledIdx++
	}

	return plan, nil
}

func validateDependencyGraph(raw []manifestTarget, targetIndex map[string]int) error {
	deps := make([][]int, len(raw))
	for i, target := range raw {
		if len(target.DependsOn) == 0 {
			continue
		}
		deps[i] = make([]int, len(target.DependsOn))
		for j, dep := range target.DependsOn {
			depIdx, ok := targetIndex[dep]
			if !ok {
				return fmt.Errorf("target %q: unknown dependency %q", target.Name, dep)
			}
			deps[i][j] = depIdx
		}
	}

	const (
		unvisited uint8 = iota
		visiting
		visited
	)
	state := make([]uint8, len(raw))
	stack := make([]int, 0, len(raw))
	stackPos := make([]int, len(raw))

	var visit func(int) error
	visit = func(u int) error {
		state[u] = visiting
		stackPos[u] = len(stack)
		stack = append(stack, u)

		for _, dep := range deps[u] {
			switch state[dep] {
			case visiting:
				cycle := make([]string, 0, len(stack)-stackPos[dep]+1)
				for _, idx := range stack[stackPos[dep]:] {
					cycle = append(cycle, strconv.Quote(raw[idx].Name))
				}
				cycle = append(cycle, strconv.Quote(raw[dep].Name))
				return fmt.Errorf("dependency cycle: %s", strings.Join(cycle, " -> "))
			case unvisited:
				if err := visit(dep); err != nil {
					return err
				}
			}
		}

		stack = stack[:len(stack)-1]
		state[u] = visited
		return nil
	}

	for i := range raw {
		if state[i] == unvisited {
			if err := visit(i); err != nil {
				return err
			}
		}
	}

	for i, target := range raw {
		if target.Disabled {
			continue
		}
		for _, depIdx := range deps[i] {
			if raw[depIdx].Disabled {
				return fmt.Errorf("target %q: cannot depend on disabled target %q", target.Name, raw[depIdx].Name)
			}
		}
	}

	return nil
}

func validateTargetDependencies(target manifestTarget) error {
	if target.AlwaysRun && len(target.DependsOn) == 0 {
		return fmt.Errorf("target %q: always_run requires depends_on", target.Name)
	}

	seen := make(map[string]struct{}, len(target.DependsOn))
	for _, dep := range target.DependsOn {
		if strings.TrimSpace(dep) == "" {
			return fmt.Errorf("target %q: dependency name cannot be empty", target.Name)
		}
		if dep == target.Name {
			return fmt.Errorf("target %q: cannot depend on itself", target.Name)
		}
		if _, exists := seen[dep]; exists {
			return fmt.Errorf("target %q: duplicate dependency %q", target.Name, dep)
		}
		seen[dep] = struct{}{}
	}

	return nil
}

func normalizeHeaders(targetName string, raw map[string]string) (headers http.Header, hostOverride, serverName string, err error) {
	headers = make(http.Header, len(raw)+1)
	headers.Set("User-Agent", "prober")

	seen := make(map[string]struct{}, len(raw))

	for _, headerName := range slices.Sorted(maps.Keys(raw)) {
		if strings.TrimSpace(headerName) == "" {
			return nil, "", "", fmt.Errorf("target %q: header name cannot be empty", targetName)
		}
		if !validHeaderName(headerName) {
			return nil, "", "", fmt.Errorf("target %q: invalid header name %q", targetName, headerName)
		}

		canonical := textproto.CanonicalMIMEHeaderKey(headerName)
		if _, exists := seen[canonical]; exists {
			return nil, "", "", fmt.Errorf("target %q: duplicate header name %q", targetName, canonical)
		}
		seen[canonical] = struct{}{}

		value := raw[headerName]
		if !validHeaderValue(value) {
			return nil, "", "", fmt.Errorf("target %q: invalid header value for %q", targetName, headerName)
		}

		if canonical == "Host" {
			if value == "" {
				return nil, "", "", fmt.Errorf("target %q: Host header cannot be empty", targetName)
			}
			host, isIP, ok := parseHostHeader(value)
			if !ok {
				return nil, "", "", fmt.Errorf("target %q: invalid Host header %q", targetName, value)
			}
			hostOverride = value
			if !isIP {
				serverName = host
			}
			continue
		}

		headers.Set(canonical, value)
	}

	return headers, hostOverride, serverName, nil
}

func validHTTPMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	default:
		return false
	}
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		if !isHeaderTokenByte(name[i]) {
			return false
		}
	}
	return true
}

func isHeaderTokenByte(b byte) bool {
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

func validHeaderValue(value string) bool {
	for i := range len(value) {
		b := value[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

func parseHostHeader(raw string) (host string, isIP, ok bool) {
	if raw == "" {
		return "", false, false
	}

	if strings.HasPrefix(raw, "[") {
		closeIdx := strings.IndexByte(raw, ']')
		if closeIdx <= 1 {
			return "", false, false
		}
		literal := raw[1:closeIdx]
		addr, err := netip.ParseAddr(literal)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", false, false
		}
		rest := raw[closeIdx+1:]
		if rest != "" && (!strings.HasPrefix(rest, ":") || !validPort(rest[1:])) {
			return "", false, false
		}
		return literal, true, true
	}

	if strings.ContainsAny(raw, "[]") {
		return "", false, false
	}

	hostPart := raw
	if colonIdx := strings.IndexByte(raw, ':'); colonIdx >= 0 {
		if strings.IndexByte(raw[colonIdx+1:], ':') >= 0 {
			return "", false, false
		}
		if !validPort(raw[colonIdx+1:]) {
			return "", false, false
		}
		hostPart = raw[:colonIdx]
	}

	if hostPart == "" {
		return "", false, false
	}

	if addr, err := netip.ParseAddr(hostPart); err == nil { // if NO error
		if !addr.Is4() {
			return "", false, false
		}
		return hostPart, true, true
	}

	if !validHostname(hostPart) {
		return "", false, false
	}
	return hostPart, false, true
}

func validPort(port string) bool {
	if port == "" {
		return false
	}
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func validHostname(host string) bool {
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" {
		return false
	}
	for label := range strings.SplitSeq(trimmed, ".") {
		if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			if !isHostnameByte(label[i]) {
				return false
			}
		}
	}
	return true
}

func isHostnameByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
}
