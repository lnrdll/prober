package prober

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// writeManifestFile writes raw YAML content into a temporary file and returns
// its path.
func writeManifestFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "targets.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("Setup: write manifest %q: %v", path, err)
	}
	return path
}

// newStatusServer starts a local server that answers every request with status.
func newStatusServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server
}

// prepareAndExecute prepares the manifest content and executes the resulting
// plan, failing the test if preparation fails.
func prepareAndExecute(t *testing.T, content string) Summary {
	t.Helper()
	return preparePathAndExecute(t, writeManifestFile(t, content))
}

func preparePathAndExecute(t *testing.T, path string) Summary {
	t.Helper()
	plan, err := Prepare(path)
	if err != nil {
		t.Fatalf("Prepare(%q) returned unexpected error: %v", path, err)
	}
	return Execute(t.Context(), plan, nil, WithoutStagger())
}

// resultsByName indexes a summary's results by target name.
func resultsByName(summary Summary) map[string]Result {
	results := make(map[string]Result, len(summary.Results))
	for _, res := range summary.Results {
		results[res.Name] = res
	}
	return results
}

func TestPrepareWrapsFileReadErrors(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	_, err := Prepare(missing)
	want := fmt.Sprintf("read config %q:", missing)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Prepare(%q) err = %v, want substring %q", missing, err, want)
	}
}

func TestPrepareWrapsYAMLParseErrors(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, "targets: [")
	_, err := Prepare(path)
	want := fmt.Sprintf("parse config %q:", path)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Prepare(%q) err = %v, want substring %q", path, err, want)
	}
}

func TestPrepareDefaultAssertion(t *testing.T) {
	t.Parallel()
	serverError := newStatusServer(t, http.StatusInternalServerError)
	teapot := newStatusServer(t, http.StatusTeapot)
	noContent := newStatusServer(t, http.StatusNoContent)

	summary := prepareAndExecute(t, fmt.Sprintf(`targets:
  - name: server-error
    url: %s
  - name: teapot
    url: %s
  - name: no-content
    url: %s
`, serverError.URL, teapot.URL, noContent.URL))

	if summary.Passed != 1 {
		t.Errorf("summary.Passed = %d, want 1", summary.Passed)
	}
	if summary.Failed != 2 {
		t.Errorf("summary.Failed = %d, want 2", summary.Failed)
	}
	results := resultsByName(summary)
	for _, name := range []string{"server-error", "teapot"} {
		res := results[name]
		if res.Up {
			t.Errorf("results[%q].Up = true, want false", name)
		}
		if want := "status >= 200 && status < 400"; res.FailedAssertion != want {
			t.Errorf("results[%q].FailedAssertion = %q, want %q", name, res.FailedAssertion, want)
		}
		if res.Error != "" {
			t.Errorf("results[%q].Error = %q, want empty", name, res.Error)
		}
	}
	if !results["no-content"].Up {
		t.Error("results[\"no-content\"].Up = false, want true")
	}
	if got := results["no-content"].FailedAssertion; got != "" {
		t.Errorf("results[\"no-content\"].FailedAssertion = %q, want empty", got)
	}
}

func TestPrepareReportsFirstFailingAssertion(t *testing.T) {
	t.Parallel()
	server := newStatusServer(t, http.StatusOK)

	summary := prepareAndExecute(t, fmt.Sprintf(`targets:
  - name: passing
    url: %s
    assertions:
      - status == 200
      - status < 300
  - name: failing
    url: %s
    assertions:
      - status == 200
      - status == 500
      - status == 404
`, server.URL, server.URL))

	results := resultsByName(summary)
	if !results["passing"].Up {
		t.Error("results[\"passing\"].Up = false, want true")
	}
	if got := results["passing"].FailedAssertion; got != "" {
		t.Errorf("results[\"passing\"].FailedAssertion = %q, want empty", got)
	}
	if results["failing"].Up {
		t.Error("results[\"failing\"].Up = true, want false")
	}
	if got, want := results["failing"].FailedAssertion, "status == 500"; got != want {
		t.Errorf("results[\"failing\"].FailedAssertion = %q, want %q", got, want)
	}
	if got := results["failing"].Error; got != "" {
		t.Errorf("results[\"failing\"].Error = %q, want empty", got)
	}
}

func TestPrepareExposesResponseVariablesToAssertions(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Probe", "ok")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("hello prober")) // test server response write
	}))
	t.Cleanup(server.Close)

	// The httptest certificate is issued by and to "Acme Co" for example.com.
	assertions := []struct {
		name string
		expr string
	}{
		{name: "status", expr: "status == 202"},
		{name: "body", expr: "body.contains('hello prober')"},
		{name: "headers", expr: "headers['X-Probe'] == 'ok'"},
		{name: "latency_ms", expr: "latency_ms >= 0 && latency_ms < 10000"},
		{name: "ssl_days_left", expr: "ssl_days_left > 0"},
		{name: "ssl_issuer", expr: "ssl_issuer.contains('Acme Co')"},
		{name: "ssl_subject", expr: "ssl_subject.contains('Acme Co')"},
		{name: "ssl_dns_names", expr: "ssl_dns_names.contains('example.com')"},
	}
	var b strings.Builder
	b.WriteString("targets:\n")
	for _, tc := range assertions {
		fmt.Fprintf(&b, "  - name: %s\n    url: %s\n    ssl_skip_verify: true\n    assertions:\n      - %q\n", tc.name, server.URL, tc.expr)
	}

	summary := prepareAndExecute(t, b.String())

	results := resultsByName(summary)
	if len(results) != len(assertions) {
		t.Fatalf("len(results) = %d, want %d", len(results), len(assertions))
	}
	for _, tc := range assertions {
		res := results[tc.name]
		if res.Error != "" {
			t.Errorf("target %q Error = %q, want empty", tc.name, res.Error)
		}
		if !res.Up {
			t.Errorf("target %q Up = false (failed assertion %q), want true", tc.name, res.FailedAssertion)
		}
	}
}

func TestPrepareRepeatedManifestReportsFailureOnce(t *testing.T) {
	t.Parallel()
	server := newStatusServer(t, http.StatusOK)
	path := writeManifestFile(t, fmt.Sprintf(`targets:
  - name: failing
    url: %s
    assertions:
      - status == 200
      - status == 500
  - name: defaulted
    url: %s
`, server.URL, server.URL))

	for i := range 2 {
		summary := preparePathAndExecute(t, path)

		if len(summary.Results) != 2 {
			t.Fatalf("run %d: len(summary.Results) = %d, want 2", i, len(summary.Results))
		}
		results := resultsByName(summary)
		if results["failing"].Up {
			t.Errorf("run %d: failing.Up = true, want false", i)
		}
		if got, want := results["failing"].FailedAssertion, "status == 500"; got != want {
			t.Errorf("run %d: failing.FailedAssertion = %q, want %q", i, got, want)
		}
		if summary.Failed != 1 {
			t.Errorf("run %d: summary.Failed = %d, want 1", i, summary.Failed)
		}
	}
}

func TestPrepareSkipsDisabledTargetsWithoutCompiling(t *testing.T) {
	t.Parallel()
	server := newStatusServer(t, http.StatusOK)

	summary := prepareAndExecute(t, fmt.Sprintf(`targets:
  - name: enabled
    url: %s
  - name: disabled-default
    url: %s
    disabled: true
    assertions:
      - status === 200
  - name: disabled-post
    url: %s
    method: POST
    disabled: true
`, server.URL, server.URL, server.URL))

	if summary.Total != 3 {
		t.Errorf("summary.Total = %d, want 3", summary.Total)
	}
	if summary.Passed != 1 {
		t.Errorf("summary.Passed = %d, want 1", summary.Passed)
	}
	if summary.Skipped != 2 {
		t.Errorf("summary.Skipped = %d, want 2", summary.Skipped)
	}
	if len(summary.SkippedResults) != 2 {
		t.Fatalf("len(summary.SkippedResults) = %d, want 2", len(summary.SkippedResults))
	}
	if got, want := summary.SkippedResults[0].Name, "disabled-default"; got != want {
		t.Errorf("SkippedResults[0].Name = %q, want %q", got, want)
	}
	if got, want := summary.SkippedResults[0].Method, http.MethodGet; got != want {
		t.Errorf("SkippedResults[0].Method = %q, want %q", got, want)
	}
	if got, want := summary.SkippedResults[1].Name, "disabled-post"; got != want {
		t.Errorf("SkippedResults[1].Name = %q, want %q", got, want)
	}
	if got, want := summary.SkippedResults[1].Method, http.MethodPost; got != want {
		t.Errorf("SkippedResults[1].Method = %q, want %q", got, want)
	}
}

func TestPrepareValidationErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		manifest string
		wantErr  string
	}{
		{
			name:     "empty_targets",
			manifest: "targets: []\n",
			wantErr:  "validate config: at least one target is required",
		},
		{
			name:     "missing_target_name",
			manifest: "targets:\n  - url: https://example.com\n",
			wantErr:  "validate config: target 0: name is required",
		},
		{
			name:     "whitespace_target_name",
			manifest: "targets:\n  - name: \"   \"\n    url: https://example.com\n",
			wantErr:  "validate config: target 0: name is required",
		},
		{
			name: "duplicate_target_name",
			manifest: `targets:
  - name: dup
    url: https://one.example.com
  - name: dup
    url: https://two.example.com
`,
			wantErr: `validate config: target "dup": duplicate name`,
		},
		{
			name:     "missing_url",
			manifest: "targets:\n  - name: api\n",
			wantErr:  `validate config: target "api": url is required`,
		},
		{
			name:     "whitespace_url",
			manifest: "targets:\n  - name: api\n    url: \"  \"\n",
			wantErr:  `validate config: target "api": url is required`,
		},
		{
			name:     "malformed_url",
			manifest: "targets:\n  - name: api\n    url: \"://bad\"\n",
			wantErr:  `validate config: target "api": invalid url "://bad"`,
		},
		{
			name:     "url_without_scheme",
			manifest: "targets:\n  - name: api\n    url: example.com\n",
			wantErr:  `validate config: target "api": invalid url "example.com"`,
		},
		{
			name:     "url_without_host",
			manifest: "targets:\n  - name: api\n    url: https://\n",
			wantErr:  `validate config: target "api": invalid url "https://"`,
		},
		{
			name:     "ftp_scheme",
			manifest: "targets:\n  - name: api\n    url: ftp://example.com/file\n",
			wantErr:  `validate config: target "api": unsupported url scheme "ftp"`,
		},
		{
			name:     "file_scheme",
			manifest: "targets:\n  - name: api\n    url: file://localhost/etc/passwd\n",
			wantErr:  `validate config: target "api": unsupported url scheme "file"`,
		},
		{
			name:     "lowercase_method",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    method: get\n",
			wantErr:  `validate config: target "api": method must be uppercase`,
		},
		{
			name:     "unsupported_method",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    method: TRACE\n",
			wantErr:  `validate config: target "api": unsupported method "TRACE"`,
		},
		{
			name:     "negative_timeout",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    timeout: -1\n",
			wantErr:  `validate config: target "api": timeout must be greater than or equal to 0`,
		},
		{
			name:     "negative_retries",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    retries: -1\n",
			wantErr:  `validate config: target "api": retries must be greater than or equal to 0`,
		},
		{
			name: "empty_header_name",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      "": x
`,
			wantErr: `validate config: target "api": header name cannot be empty`,
		},
		{
			name: "whitespace_header_name",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      "   ": x
`,
			wantErr: `validate config: target "api": header name cannot be empty`,
		},
		{
			name: "header_name_with_space",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      "X Bad": value
`,
			wantErr: `validate config: target "api": invalid header name "X Bad"`,
		},
		{
			name: "header_name_with_surrounding_space",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      " X-Test ": value
`,
			wantErr: `validate config: target "api": invalid header name " X-Test "`,
		},
		{
			name: "header_name_with_delimiter",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      "X-Test:Injected": value
`,
			wantErr: `validate config: target "api": invalid header name "X-Test:Injected"`,
		},
		{
			name: "header_name_non_ascii",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      "X-Café": value
`,
			wantErr: `validate config: target "api": invalid header name "X-Café"`,
		},
		{
			name:     "header_value_nul_byte",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    headers:\n      X-Test: \"bad\\0value\"\n",
			wantErr:  `validate config: target "api": invalid header value for "X-Test"`,
		},
		{
			name:     "header_value_backspace_byte",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    headers:\n      X-Test: \"bad\\bvalue\"\n",
			wantErr:  `validate config: target "api": invalid header value for "X-Test"`,
		},
		{
			name:     "header_value_crlf",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    headers:\n      X-Test: \"bad\\r\\nvalue\"\n",
			wantErr:  `validate config: target "api": invalid header value for "X-Test"`,
		},
		{
			name:     "header_value_0x1f",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    headers:\n      X-Test: \"bad\\x1fvalue\"\n",
			wantErr:  `validate config: target "api": invalid header value for "X-Test"`,
		},
		{
			name:     "header_value_del_0x7f",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    headers:\n      X-Test: \"bad\\x7fvalue\"\n",
			wantErr:  `validate config: target "api": invalid header value for "X-Test"`,
		},
		{
			name: "case_colliding_headers",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      X-Env: prod
      x-env: staging
`,
			wantErr: `validate config: target "api": duplicate header name "X-Env"`,
		},
		{
			name: "case_colliding_host_headers",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: one.example.com
      host: two.example.com
`,
			wantErr: `validate config: target "api": duplicate header name "Host"`,
		},
		{
			name: "case_colliding_user_agent_headers",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      User-Agent: one
      user-agent: two
`,
			wantErr: `validate config: target "api": duplicate header name "User-Agent"`,
		},
		{
			name: "empty_host_header",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: ""
`,
			wantErr: `validate config: target "api": Host header cannot be empty`,
		},
		{
			name: "empty_lowercase_host_header",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      host: ""
`,
			wantErr: `validate config: target "api": Host header cannot be empty`,
		},
		{
			name: "host_header_with_space",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "exa mple.com"
`,
			wantErr: `validate config: target "api": invalid Host header "exa mple.com"`,
		},
		{
			name:     "host_header_with_tab",
			manifest: "targets:\n  - name: api\n    url: https://example.com\n    headers:\n      Host: \"example.com\\t\"\n",
			wantErr:  `validate config: target "api": invalid Host header "example.com\t"`,
		},
		{
			name: "host_header_with_userinfo",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      HOST: user@example.com
`,
			wantErr: `validate config: target "api": invalid Host header "user@example.com"`,
		},
		{
			name: "host_header_with_path",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: example.com/path
`,
			wantErr: `validate config: target "api": invalid Host header "example.com/path"`,
		},
		{
			name: "host_header_with_query",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: example.com?a=1
`,
			wantErr: `validate config: target "api": invalid Host header "example.com?a=1"`,
		},
		{
			name: "host_header_with_fragment",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: example.com#frag
`,
			wantErr: `validate config: target "api": invalid Host header "example.com#frag"`,
		},
		{
			name: "host_header_unclosed_ipv6_bracket",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "[::1"
`,
			wantErr: `validate config: target "api": invalid Host header "[::1"`,
		},
		{
			name: "host_header_unopened_ipv6_bracket",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "::1]"
`,
			wantErr: `validate config: target "api": invalid Host header "::1]"`,
		},
		{
			name: "host_header_unbracketed_ipv6",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "::1"
`,
			wantErr: `validate config: target "api": invalid Host header "::1"`,
		},
		{
			name: "host_header_ipv4_in_brackets",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "[127.0.0.1]"
`,
			wantErr: `validate config: target "api": invalid Host header "[127.0.0.1]"`,
		},
		{
			name: "host_header_empty_port",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "example.com:"
`,
			wantErr: `validate config: target "api": invalid Host header "example.com:"`,
		},
		{
			name: "host_header_port_zero",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "example.com:0"
`,
			wantErr: `validate config: target "api": invalid Host header "example.com:0"`,
		},
		{
			name: "host_header_port_overflow",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "example.com:65536"
`,
			wantErr: `validate config: target "api": invalid Host header "example.com:65536"`,
		},
		{
			name: "host_header_ipv6_port_overflow",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: "[::1]:65536"
`,
			wantErr: `validate config: target "api": invalid Host header "[::1]:65536"`,
		},
		{
			name: "host_header_missing_hostname_before_port",
			manifest: `targets:
  - name: api
    url: https://example.com
    headers:
      Host: ":8080"
`,
			wantErr: `validate config: target "api": invalid Host header ":8080"`,
		},
		{
			name: "empty_dependency_name",
			manifest: `targets:
  - name: api
    url: https://example.com
    depends_on:
      - ""
`,
			wantErr: `validate config: target "api": dependency name cannot be empty`,
		},
		{
			name: "whitespace_dependency_name",
			manifest: `targets:
  - name: api
    url: https://example.com
    depends_on:
      - "   "
`,
			wantErr: `validate config: target "api": dependency name cannot be empty`,
		},
		{
			name: "self_dependency",
			manifest: `targets:
  - name: api
    url: https://example.com
    depends_on:
      - api
`,
			wantErr: `validate config: target "api": cannot depend on itself`,
		},
		{
			name: "duplicate_dependency",
			manifest: `targets:
  - name: auth
    url: https://example.com
  - name: api
    url: https://example.com
    depends_on:
      - auth
      - auth
`,
			wantErr: `validate config: target "api": duplicate dependency "auth"`,
		},
		{
			name: "always_run_without_depends_on",
			manifest: `targets:
  - name: cleanup
    url: https://example.com
    always_run: true
`,
			wantErr: `validate config: target "cleanup": always_run requires depends_on`,
		},
		{
			name: "always_run_with_empty_depends_on",
			manifest: `targets:
  - name: cleanup
    url: https://example.com
    depends_on: []
    always_run: true
`,
			wantErr: `validate config: target "cleanup": always_run requires depends_on`,
		},
		{
			name: "unknown_dependency",
			manifest: `targets:
  - name: api
    url: https://example.com
    depends_on:
      - missing
`,
			wantErr: `validate config: target "api": unknown dependency "missing"`,
		},
		{
			name: "unknown_dependency_with_whitespace",
			manifest: `targets:
  - name: auth
    url: https://example.com
  - name: api
    url: https://example.com
    depends_on:
      - " auth "
`,
			wantErr: `validate config: target "api": unknown dependency " auth "`,
		},
		{
			name: "two_node_cycle",
			manifest: `targets:
  - name: a
    url: https://example.com
    depends_on:
      - b
  - name: b
    url: https://example.com
    depends_on:
      - a
`,
			wantErr: `validate config: dependency cycle: "a" -> "b" -> "a"`,
		},
		{
			name: "multi_node_cycle",
			manifest: `targets:
  - name: a
    url: https://example.com
    depends_on:
      - b
  - name: b
    url: https://example.com
    depends_on:
      - c
  - name: c
    url: https://example.com
    depends_on:
      - a
`,
			wantErr: `validate config: dependency cycle: "a" -> "b" -> "c" -> "a"`,
		},
		{
			name: "cycle_with_non_cycle_prefix",
			manifest: `targets:
  - name: entry
    url: https://example.com
    depends_on:
      - a
  - name: a
    url: https://example.com
    depends_on:
      - b
  - name: b
    url: https://example.com
    depends_on:
      - a
`,
			wantErr: `validate config: dependency cycle: "a" -> "b" -> "a"`,
		},
		{
			name: "cycle_in_second_component",
			manifest: `targets:
  - name: root
    url: https://example.com
  - name: child
    url: https://example.com
    depends_on:
      - root
  - name: x
    url: https://example.com
    depends_on:
      - y
  - name: y
    url: https://example.com
    depends_on:
      - x
`,
			wantErr: `validate config: dependency cycle: "x" -> "y" -> "x"`,
		},
		{
			name: "enabled_depends_on_disabled",
			manifest: `targets:
  - name: auth
    url: https://example.com
    disabled: true
  - name: api
    url: https://example.com
    depends_on:
      - auth
`,
			wantErr: `validate config: target "api": cannot depend on disabled target "auth"`,
		},
		{
			name: "enabled_depends_on_disabled_forward_reference",
			manifest: `targets:
  - name: api
    url: https://example.com
    depends_on:
      - auth
  - name: auth
    url: https://example.com
    disabled: true
`,
			wantErr: `validate config: target "api": cannot depend on disabled target "auth"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Prepare(writeManifestFile(t, tc.manifest))
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("Prepare(%s) err = %v, want %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestPrepareAcceptsSupportedMethods(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			path := writeManifestFile(t, fmt.Sprintf("targets:\n  - name: api\n    url: https://example.com\n    method: %s\n", method))
			if _, err := Prepare(path); err != nil {
				t.Errorf("Prepare(method=%s) returned unexpected error: %v", method, err)
			}
		})
	}
}

func TestPrepareValidatesDisabledTargets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		manifest string
		wantErr  string
	}{
		{
			name: "lowercase_method",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    method: get
    disabled: true
`,
			wantErr: `validate config: target "disabled": method must be uppercase`,
		},
		{
			name: "invalid_header_name",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    headers:
      "X Bad": value
`,
			wantErr: `validate config: target "disabled": invalid header name "X Bad"`,
		},
		{
			name:     "control_byte_header_value",
			manifest: "targets:\n  - name: disabled\n    url: http://example.com\n    disabled: true\n    headers:\n      X-Test: \"bad\\nvalue\"\n",
			wantErr:  `validate config: target "disabled": invalid header value for "X-Test"`,
		},
		{
			name: "case_colliding_headers",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    headers:
      X-Env: prod
      x-env: staging
`,
			wantErr: `validate config: target "disabled": duplicate header name "X-Env"`,
		},
		{
			name: "empty_host_header",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    headers:
      host: ""
`,
			wantErr: `validate config: target "disabled": Host header cannot be empty`,
		},
		{
			name: "invalid_host_header",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    headers:
      HOST: example.com/bad
`,
			wantErr: `validate config: target "disabled": invalid Host header "example.com/bad"`,
		},
		{
			name: "empty_dependency_name",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    depends_on:
      - ""
`,
			wantErr: `validate config: target "disabled": dependency name cannot be empty`,
		},
		{
			name: "whitespace_dependency_name",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    depends_on:
      - "  \t "
`,
			wantErr: `validate config: target "disabled": dependency name cannot be empty`,
		},
		{
			name: "self_dependency",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    depends_on:
      - disabled
`,
			wantErr: `validate config: target "disabled": cannot depend on itself`,
		},
		{
			name: "duplicate_dependency",
			manifest: `targets:
  - name: upstream
    url: http://example.com
  - name: disabled
    url: http://example.com
    disabled: true
    depends_on:
      - upstream
      - upstream
`,
			wantErr: `validate config: target "disabled": duplicate dependency "upstream"`,
		},
		{
			name: "always_run_without_depends_on",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    always_run: true
`,
			wantErr: `validate config: target "disabled": always_run requires depends_on`,
		},
		{
			name: "unknown_dependency",
			manifest: `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    depends_on:
      - missing
`,
			wantErr: `validate config: target "disabled": unknown dependency "missing"`,
		},
		{
			name: "disabled_target_cycle",
			manifest: `targets:
  - name: d1
    url: http://example.com
    disabled: true
    depends_on:
      - d2
  - name: d2
    url: http://example.com
    disabled: true
    depends_on:
      - d1
`,
			wantErr: `validate config: dependency cycle: "d1" -> "d2" -> "d1"`,
		},
		{
			name: "cycle_across_enabled_and_disabled_targets",
			manifest: `targets:
  - name: enabled
    url: http://example.com
    depends_on:
      - disabled
  - name: disabled
    url: http://example.com
    disabled: true
    depends_on:
      - enabled
`,
			wantErr: `validate config: dependency cycle: "enabled" -> "disabled" -> "enabled"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Prepare(writeManifestFile(t, tc.manifest))
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("Prepare(%s) err = %v, want %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestPrepareAcceptsValidHostHeaders(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		host string
	}{
		{name: "bare_hostname", host: "example.com"},
		{name: "port_min", host: "example.com:1"},
		{name: "port_max", host: "example.com:65535"},
		{name: "trailing_dot", host: "example.com."},
		{name: "ipv4", host: "127.0.0.1"},
		{name: "ipv4_port", host: "127.0.0.1:8080"},
		{name: "ipv6", host: "[::1]"},
		{name: "ipv6_port", host: "[::1]:8443"},
		{name: "ipv6_full_port", host: "[2001:db8::1]:443"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := writeManifestFile(t, fmt.Sprintf("targets:\n  - name: api\n    url: https://example.com\n    headers:\n      host: %q\n", tc.host))
			if _, err := Prepare(path); err != nil {
				t.Errorf("Prepare(host=%q) returned unexpected error: %v", tc.host, err)
			}
		})
	}
}

func TestPrepareRejectsCaseCollidingHeadersDeterministically(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, `targets:
  - name: api
    url: https://example.com
    headers:
      Accept: application/json
      X-Trace: abc
      X-Env: prod
      x-env: staging
      Host: one.example.com
      host: two.example.com
`)
	var firstErr string
	for i := range 50 {
		_, err := Prepare(path)
		if err == nil {
			t.Fatalf("iteration %d: Prepare() returned nil error, want duplicate header error", i)
		}
		if firstErr == "" {
			firstErr = err.Error()
		}
		if err.Error() != firstErr {
			t.Errorf("iteration %d: Prepare() err = %q, want consistent %q", i, err.Error(), firstErr)
		}
	}
	if !strings.Contains(firstErr, "duplicate header name") {
		t.Errorf("Prepare() err = %q, want substring %q", firstErr, "duplicate header name")
	}
}

func TestPrepareNormalizesHeadersDeterministically(t *testing.T) {
	t.Parallel()
	type capturedRequest struct {
		Host       string
		UserAgent  string
		Accept     string
		XCustom    string
		XTab       string
		XEmpty     string
		XEmptySeen bool
	}
	var (
		mu       sync.Mutex
		captured []capturedRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		emptyVals, emptySeen := r.Header["X-Empty"]
		emptyVal := ""
		if len(emptyVals) > 0 {
			emptyVal = emptyVals[0]
		}
		mu.Lock()
		captured = append(captured, capturedRequest{
			Host:       r.Host,
			UserAgent:  r.Header.Get("User-Agent"),
			Accept:     r.Header.Get("Accept"),
			XCustom:    r.Header.Get("X-Custom"),
			XTab:       r.Header.Get("X-Tab"),
			XEmpty:     emptyVal,
			XEmptySeen: emptySeen,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	path := writeManifestFile(t, fmt.Sprintf("targets:\n  - name: api\n    url: %s\n    headers:\n      host: virtual.example.com:8080\n      user-agent: custom-probe/1.0\n      accept: application/json\n      x-custom: prod\n      x-tab: \"a\\tb\"\n      x-empty: \"\"\n", server.URL))

	for i := range 25 {
		summary := preparePathAndExecute(t, path)
		if summary.Passed != 1 {
			t.Errorf("run %d: summary.Passed = %d, want 1", i, summary.Passed)
		}
	}

	if len(captured) != 25 {
		t.Fatalf("len(captured) = %d, want 25", len(captured))
	}
	want := capturedRequest{
		Host:       "virtual.example.com:8080",
		UserAgent:  "custom-probe/1.0",
		Accept:     "application/json",
		XCustom:    "prod",
		XTab:       "a\tb",
		XEmpty:     "",
		XEmptySeen: true,
	}
	for i, got := range captured {
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("run %d captured request mismatch (-want +got):\n%s", i, diff)
		}
	}
}

func TestPrepareAcceptsValidRFC9110Headers(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, "targets:\n  - name: api\n    url: https://example.com\n    headers:\n      \"!#$%&'*+-.^_`|~09AZaz\": \"ok\"\n      X-Tab: \"a\\tb\"\n      X-Empty: \"\"\n      X-Obs-Text: \"café\"\n")
	if _, err := Prepare(path); err != nil {
		t.Errorf("Prepare() returned unexpected error: %v", err)
	}
}

func TestPrepareValidatesBeforeCompiling(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, `targets:
  - name: test
    url: http://example.com
    method: get
    assertions:
      - status === 200
`)
	_, err := Prepare(path)
	want := `validate config: target "test": method must be uppercase`
	if err == nil || err.Error() != want {
		t.Errorf("Prepare() err = %v, want %q", err, want)
	}
}

func TestPrepareValidatesAllTargetsBeforeCompiling(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, `targets:
  - name: first
    url: http://example.com
    assertions:
      - status === 200
  - name: second
    url: http://example.com
    method: get
`)
	_, err := Prepare(path)
	want := `validate config: target "second": method must be uppercase`
	if err == nil || err.Error() != want {
		t.Errorf("Prepare() err = %v, want %q", err, want)
	}
}

func TestPrepareCompileErrorsIncludeTargetAndExpr(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, `targets:
  - name: test
    url: http://example.com
    assertions:
      - status === 200
`)
	_, err := Prepare(path)
	if err == nil {
		t.Fatal("Prepare() returned nil error, want CEL compile error")
	}
	pattern := `^compile assertions: target "test" failed compiling assertion "status === 200": .*Syntax error`
	if matched, matchErr := regexp.MatchString(pattern, err.Error()); matchErr != nil || !matched {
		t.Errorf("Prepare() err = %q, want match for %q", err.Error(), pattern)
	}
}

func TestPrepareRejectsNonBooleanAssertion(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, `targets:
  - name: test
    url: http://example.com
    assertions:
      - status == 200
      - status + 1
`)
	_, err := Prepare(path)
	want := `compile assertions: target "test" assertion "status + 1" must return a boolean`
	if err == nil || err.Error() != want {
		t.Errorf("Prepare() err = %v, want %q", err, want)
	}
}

func TestPrepareAcceptsBooleanAndDynamicAssertions(t *testing.T) {
	t.Parallel()
	server := newStatusServer(t, http.StatusOK)

	summary := prepareAndExecute(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    assertions:
      - status == 200
      - dyn(status == 200)
`, server.URL))

	if summary.Passed != 1 {
		t.Errorf("summary.Passed = %d, want 1", summary.Passed)
	}
}

func TestPrepareDynamicNonBooleanFailsAtExecution(t *testing.T) {
	t.Parallel()
	server := newStatusServer(t, http.StatusOK)

	summary := prepareAndExecute(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    assertions:
      - dyn(status + 1)
`, server.URL))

	if len(summary.Results) != 1 {
		t.Fatalf("len(summary.Results) = %d, want 1", len(summary.Results))
	}
	res := summary.Results[0]
	if res.Up {
		t.Error("res.Up = true, want false")
	}
	if got, want := res.FailedAssertion, "dyn(status + 1)"; got != want {
		t.Errorf("res.FailedAssertion = %q, want %q", got, want)
	}
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if summary.Failed != 1 {
		t.Errorf("summary.Failed = %d, want 1", summary.Failed)
	}
}

func TestPrepareRuntimeCELErrorsFailAssertion(t *testing.T) {
	t.Parallel()
	server := newStatusServer(t, http.StatusOK)

	tests := []struct {
		name           string
		assertions     []string
		wantFailedExpr string
	}{
		{
			name: "missing_header_key",
			assertions: []string{
				"status == 200",
				"headers['X-Missing'] == 'ok'",
				"status == 500",
			},
			wantFailedExpr: "headers['X-Missing'] == 'ok'",
		},
		{
			name: "division_by_zero",
			assertions: []string{
				"status == 200",
				"status / 0 == 1",
				"status == 500",
			},
			wantFailedExpr: "status / 0 == 1",
		},
		{
			name: "dynamic_non_boolean",
			assertions: []string{
				"status == 200",
				"dyn(status + 1)",
				"status == 500",
			},
			wantFailedExpr: "dyn(status + 1)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var b strings.Builder
			fmt.Fprintf(&b, "targets:\n  - name: runtime-error\n    url: %s\n    assertions:\n", server.URL)
			for _, expr := range tc.assertions {
				fmt.Fprintf(&b, "      - %q\n", expr)
			}

			summary := prepareAndExecute(t, b.String())

			if len(summary.Results) != 1 {
				t.Fatalf("len(summary.Results) = %d, want 1", len(summary.Results))
			}
			res := summary.Results[0]
			if res.Up {
				t.Error("res.Up = true, want false")
			}
			if res.FailedAssertion != tc.wantFailedExpr {
				t.Errorf("res.FailedAssertion = %q, want %q", res.FailedAssertion, tc.wantFailedExpr)
			}
			if res.Error != "" {
				t.Errorf("res.Error = %q, want empty", res.Error)
			}
			if summary.Failed != 1 {
				t.Errorf("summary.Failed = %d, want 1", summary.Failed)
			}
		})
	}
}

func TestPrepareAllowsNonBooleanAssertionOnDisabledTarget(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, `targets:
  - name: disabled
    url: http://example.com
    disabled: true
    assertions:
      - status + 1
`)
	if _, err := Prepare(path); err != nil {
		t.Errorf("Prepare() returned unexpected error: %v", err)
	}
}

func TestPrepareAcceptsValidDependencyDAGs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		manifest string
	}{
		{
			name: "forward_reference",
			manifest: `targets:
  - name: update
    url: https://example.com/update
    depends_on:
      - create
  - name: create
    url: https://example.com/create
`,
		},
		{
			name: "diamond_with_cleanup_target",
			manifest: `targets:
  - name: create
    url: https://example.com/create
    method: POST
  - name: update-a
    url: https://example.com/a
    method: PUT
    depends_on:
      - create
  - name: update-b
    url: https://example.com/b
    method: PUT
    depends_on:
      - create
  - name: delete
    url: https://example.com/delete
    method: DELETE
    depends_on:
      - create
      - update-a
      - update-b
    always_run: true
`,
		},
		{
			name: "disabled_depends_on_enabled",
			manifest: `targets:
  - name: disabled-forward
    url: https://example.com/df
    disabled: true
    depends_on:
      - active
    assertions:
      - status === 200
  - name: active
    url: https://example.com/active
  - name: disabled-backward
    url: https://example.com/db
    disabled: true
    depends_on:
      - active
`,
		},
		{
			name: "disabled_depends_on_disabled_with_always_run",
			manifest: `targets:
  - name: disabled-cleanup
    url: https://example.com/cleanup
    disabled: true
    depends_on:
      - disabled-setup
    always_run: true
  - name: disabled-setup
    url: https://example.com/setup
    disabled: true
`,
		},
		{
			name: "explicit_always_run_false_without_depends_on",
			manifest: `targets:
  - name: standalone
    url: https://example.com/health
    always_run: false
`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Prepare(writeManifestFile(t, tc.manifest)); err != nil {
				t.Errorf("Prepare(%s) returned unexpected error: %v", tc.name, err)
			}
		})
	}
}

func TestPrepareRejectsDependencyCyclesDeterministically(t *testing.T) {
	t.Parallel()
	path := writeManifestFile(t, `targets:
  - name: first
    url: https://example.com
    depends_on:
      - third
      - second
  - name: second
    url: https://example.com
    depends_on:
      - first
  - name: third
    url: https://example.com
    depends_on:
      - fourth
  - name: fourth
    url: https://example.com
    depends_on:
      - third
`)
	want := `validate config: dependency cycle: "third" -> "fourth" -> "third"`
	for i := range 50 {
		_, err := Prepare(path)
		if err == nil || err.Error() != want {
			t.Fatalf("iteration %d: Prepare() err = %v, want %q", i, err, want)
		}
	}
}

func TestPrepareCycleRejectionMatchesReachability(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(133, 2026))

	cyclicCount := 0
	acyclicCount := 0

	for trial := range 200 {
		n := 2 + rng.IntN(11)
		edges := make([][]int, n)

		if trial%2 == 0 {
			// General random directed graph without self-edges or duplicate edges.
			edgePercent := 10 + rng.IntN(35)
			for i := range n {
				for j := range n {
					if i == j {
						continue
					}
					if rng.IntN(100) < edgePercent {
						edges[i] = append(edges[i], j)
					}
				}
				rng.Shuffle(len(edges[i]), func(a, b int) {
					edges[i][a], edges[i][b] = edges[i][b], edges[i][a]
				})
			}
		} else {
			// Random DAG in shuffled manifest order to exercise forward references.
			order := rng.Perm(n)
			edgePercent := 15 + rng.IntN(50)
			for pos := range n {
				u := order[pos]
				for prev := range pos {
					v := order[prev]
					if rng.IntN(100) < edgePercent {
						edges[u] = append(edges[u], v)
					}
				}
				rng.Shuffle(len(edges[u]), func(a, b int) {
					edges[u][a], edges[u][b] = edges[u][b], edges[u][a]
				})
			}
		}

		// Mark some targets disabled only when no enabled target depends on them.
		disabled := make([]bool, n)
		for i := range n {
			if rng.IntN(4) != 0 {
				continue
			}
			referencedByEnabled := false
			for u := range n {
				if disabled[u] {
					continue
				}
				for _, dep := range edges[u] {
					if dep == i {
						referencedByEnabled = true
						break
					}
				}
				if referencedByEnabled {
					break
				}
			}
			if !referencedByEnabled {
				disabled[i] = true
			}
		}

		var b strings.Builder
		b.WriteString("targets:\n")
		for i := range n {
			fmt.Fprintf(&b, "  - name: t%d\n    url: https://example.com/%d\n", i, i)
			if disabled[i] {
				b.WriteString("    disabled: true\n")
			}
			if len(edges[i]) > 0 {
				b.WriteString("    depends_on:\n")
				for _, dep := range edges[i] {
					fmt.Fprintf(&b, "      - t%d\n", dep)
				}
				if rng.IntN(3) == 0 {
					b.WriteString("    always_run: true\n")
				}
			}
		}

		hasCycle := graphHasCycleByReachability(n, edges)
		if hasCycle {
			cyclicCount++
		} else {
			acyclicCount++
		}

		_, err := Prepare(writeManifestFile(t, b.String()))
		if hasCycle {
			wantPrefix := "validate config: dependency cycle: "
			if err == nil || !strings.HasPrefix(err.Error(), wantPrefix) {
				t.Fatalf("trial %d (cyclic): Prepare() err = %v, want prefix %q\nmanifest:\n%s", trial, err, wantPrefix, b.String())
			}
		} else if err != nil {
			t.Fatalf("trial %d (acyclic): Prepare() returned unexpected error: %v\nmanifest:\n%s", trial, err, b.String())
		}
	}

	if cyclicCount == 0 || acyclicCount == 0 {
		t.Fatalf("property test coverage degenerate: cyclic=%d acyclic=%d", cyclicCount, acyclicCount)
	}
}

// graphHasCycleByReachability computes transitive closure via Floyd-Warshall
// as an independent oracle for cycle detection.
func graphHasCycleByReachability(n int, edges [][]int) bool {
	reach := make([][]bool, n)
	for i := range n {
		reach[i] = make([]bool, n)
		for _, dep := range edges[i] {
			reach[i][dep] = true
		}
	}
	for k := range n {
		for i := range n {
			if !reach[i][k] {
				continue
			}
			for j := range n {
				if reach[k][j] {
					reach[i][j] = true
				}
			}
		}
	}
	for i := range n {
		if reach[i][i] {
			return true
		}
	}
	return false
}
