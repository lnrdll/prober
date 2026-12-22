package prober

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func zeroJitter() time.Duration { return 0 }

func tlsServerRootCAs(server *httptest.Server) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	return pool
}

func executeSingleManifest(t *testing.T, content string) Result {
	t.Helper()
	plan, err := Prepare(writeManifestFile(t, content))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}
	summary := Execute(t.Context(), plan, nil, WithoutStagger())
	if len(summary.Results) != 1 {
		t.Fatalf("Execute() returned %d results, want 1", len(summary.Results))
	}
	return summary.Results[0]
}

func runSingleManifest(t *testing.T, r runner, content string) Result {
	t.Helper()
	plan, err := Prepare(writeManifestFile(t, content))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}
	summary := r.execute(t.Context(), plan, nil)
	if len(summary.Results) != 1 {
		t.Fatalf("runner.execute() returned %d results, want 1", len(summary.Results))
	}
	return summary.Results[0]
}

func TestProbeTargetDefaultsMethodToGet(t *testing.T) {
	t.Parallel()
	var gotMethod string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf("targets:\n  - name: test\n    url: %s\n", server.URL))
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if gotMethod != http.MethodGet {
		t.Errorf("received HTTP method = %q, want %q", gotMethod, http.MethodGet)
	}
	if res.Method != http.MethodGet {
		t.Errorf("res.Method = %q, want %q", res.Method, http.MethodGet)
	}
}

func TestProbeTargetSetsDefaultUserAgent(t *testing.T) {
	t.Parallel()
	var gotUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf("targets:\n  - name: test\n    url: %s\n", server.URL))
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if want := "prober"; gotUA != want {
		t.Errorf("User-Agent = %q, want %q", gotUA, want)
	}
}

func TestProbeTargetUserAgentOverridesAndEmptyHeaders(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		headerKey     string
		headerVal     string
		wantUserAgent string
	}{
		{
			name:          "canonical",
			headerKey:     "User-Agent",
			headerVal:     "custom-probe/1.0",
			wantUserAgent: "custom-probe/1.0",
		},
		{
			name:          "lowercase",
			headerKey:     "user-agent",
			headerVal:     "lower-probe/2.0",
			wantUserAgent: "lower-probe/2.0",
		},
		{
			name:          "uppercase",
			headerKey:     "USER-AGENT",
			headerVal:     "upper-probe/3.0",
			wantUserAgent: "upper-probe/3.0",
		},
		{
			name:          "empty_suppresses_default",
			headerKey:     "user-agent",
			headerVal:     "",
			wantUserAgent: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotUA           string
				gotEmptyPresent bool
				gotEmptyVal     string
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotUA = r.Header.Get("User-Agent")
				vals, ok := r.Header["X-Empty"]
				gotEmptyPresent = ok
				if len(vals) > 0 {
					gotEmptyVal = vals[0]
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)

			res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    headers:
      %s: %q
      x-empty: ""
`, server.URL, tc.headerKey, tc.headerVal))
			if res.Error != "" {
				t.Errorf("res.Error = %q, want empty", res.Error)
			}
			if !res.Up {
				t.Error("res.Up = false, want true")
			}
			if gotUA != tc.wantUserAgent {
				t.Errorf("User-Agent = %q, want %q", gotUA, tc.wantUserAgent)
			}
			if !gotEmptyPresent {
				t.Error("X-Empty header present = false, want true")
			}
			if gotEmptyVal != "" {
				t.Errorf("X-Empty header value = %q, want empty", gotEmptyVal)
			}
		})
	}
}

func TestProbeTargetClonesPreparedHeadersPerAttempt(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	r := runner{
		jitter: zeroJitter,
		roundTrip: func(req *http.Request) (*http.Response, error) {
			attempt := attempts.Add(1)
			if got, want := req.Host, "virtual.example.com:8080"; got != want {
				t.Errorf("attempt %d: req.Host = %q, want %q", attempt, got, want)
			}
			if got := req.Header["Host"]; got != nil {
				t.Errorf("attempt %d: req.Header[\"Host\"] = %v, want nil", attempt, got)
			}
			if got, want := req.Header.Get("User-Agent"), "prober"; got != want {
				t.Errorf("attempt %d: User-Agent = %q, want %q", attempt, got, want)
			}
			if got, want := req.Header.Get("X-Custom"), "alpha"; got != want {
				t.Errorf("attempt %d: X-Custom = %q, want %q", attempt, got, want)
			}
			if got := req.Header.Get("X-Mutated"); got != "" {
				t.Errorf("attempt %d: X-Mutated = %q, want empty", attempt, got)
			}

			// Mutate the outgoing request headers to prove each attempt gets a fresh clone.
			req.Header.Set("X-Custom", "mutated")
			req.Header.Set("X-Mutated", "yes")

			status := http.StatusOK
			if attempt == 1 {
				status = http.StatusInternalServerError
			}
			return &http.Response{
				StatusCode: status,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		},
	}

	plan, err := Prepare(writeManifestFile(t, `targets:
  - name: test
    url: http://example.com
    retries: 1
    headers:
      host: virtual.example.com:8080
      x-custom: alpha
    assertions:
      - status == 200
`))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	for run := range 2 {
		summary := r.execute(t.Context(), plan, nil)
		if len(summary.Results) != 1 {
			t.Fatalf("run %d: len(summary.Results) = %d, want 1", run, len(summary.Results))
		}
		if !summary.Results[0].Up {
			t.Errorf("run %d: res.Up = false, want true", run)
		}
	}
	if got, want := attempts.Load(), int32(3); got != want {
		t.Errorf("attempts = %d, want %d", got, want)
	}
}

func TestProbeTargetCustomHeaders(t *testing.T) {
	t.Parallel()
	var gotHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Custom-Header")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    headers:
      X-Custom-Header: custom-value
`, server.URL))
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if want := "custom-value"; gotHeader != want {
		t.Errorf("X-Custom-Header = %q, want %q", gotHeader, want)
	}
}

func TestProbeTargetPreservesTags(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    tags:
      env: prod
      service: api
`, server.URL))
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	wantTags := map[string]string{"env": "prod", "service": "api"}
	if diff := cmp.Diff(wantTags, res.Tags); diff != "" {
		t.Errorf("res.Tags mismatch (-want +got):\n%s", diff)
	}
}

func TestProbeTargetPreservesRawURLForUppercaseSchemes(t *testing.T) {
	t.Parallel()

	t.Run("HTTP", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		var gotPath string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			gotPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(server.Close)

		rawURL := "HTTP://" + strings.TrimPrefix(server.URL, "http://") + "/health"
		res := executeSingleManifest(t, fmt.Sprintf("targets:\n  - name: test\n    url: %q\n", rawURL))
		if res.Error != "" {
			t.Errorf("res.Error = %q, want empty", res.Error)
		}
		if !res.Up {
			t.Error("res.Up = false, want true")
		}
		if res.URL != rawURL {
			t.Errorf("res.URL = %q, want %q", res.URL, rawURL)
		}
		if gotPath != "/health" {
			t.Errorf("request path = %q, want %q", gotPath, "/health")
		}
		if got := requests.Load(); got != 1 {
			t.Errorf("requests = %d, want 1", got)
		}
	})

	t.Run("HTTPS", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		var gotPath string
		tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			gotPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(tlsServer.Close)

		rawURL := "HTTPS://" + strings.TrimPrefix(tlsServer.URL, "https://") + "/health"
		r := runner{
			jitter:  zeroJitter,
			rootCAs: tlsServerRootCAs(tlsServer),
		}
		res := runSingleManifest(t, r, fmt.Sprintf("targets:\n  - name: test\n    url: %q\n", rawURL))
		if res.Error != "" {
			t.Errorf("res.Error = %q, want empty", res.Error)
		}
		if !res.Up {
			t.Error("res.Up = false, want true")
		}
		if res.URL != rawURL {
			t.Errorf("res.URL = %q, want %q", res.URL, rawURL)
		}
		if gotPath != "/health" {
			t.Errorf("request path = %q, want %q", gotPath, "/health")
		}
		if got := requests.Load(); got != 1 {
			t.Errorf("requests = %d, want 1", got)
		}
	})
}

func TestProbeTargetTimeoutDeadlines(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		manifest string
		want     time.Duration
	}{
		{
			name:     "omitted_defaults_to_60s",
			manifest: "targets:\n  - name: test\n    url: http://example.com\n",
			want:     60 * time.Second,
		},
		{
			name:     "zero_defaults_to_60s",
			manifest: "targets:\n  - name: test\n    url: http://example.com\n    timeout: 0\n",
			want:     60 * time.Second,
		},
		{
			name:     "explicit_30s",
			manifest: "targets:\n  - name: test\n    url: http://example.com\n    timeout: 30\n",
			want:     30 * time.Second,
		},
		{
			name:     "explicit_120s",
			manifest: "targets:\n  - name: test\n    url: http://example.com\n    timeout: 120\n",
			want:     120 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				deadline   time.Time
				hasDL      bool
				capturedAt time.Time
			)
			r := runner{
				jitter: zeroJitter,
				roundTrip: func(req *http.Request) (*http.Response, error) {
					deadline, hasDL = req.Context().Deadline()
					capturedAt = time.Now()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				},
			}

			before := time.Now()
			res := runSingleManifest(t, r, tc.manifest)
			if res.Error != "" {
				t.Errorf("res.Error = %q, want empty", res.Error)
			}
			if !res.Up {
				t.Error("res.Up = false, want true")
			}
			if !hasDL {
				t.Fatal("req.Context().Deadline() hasDL = false, want true")
			}
			if minDL := before.Add(tc.want); deadline.Before(minDL) {
				t.Errorf("request deadline %v is earlier than %v", deadline, minDL)
			}
			if maxDL := capturedAt.Add(tc.want); deadline.After(maxDL) {
				t.Errorf("request deadline %v is later than %v", deadline, maxDL)
			}
		})
	}
}

func TestProbeTargetBlocksSSRFMetadataHosts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		rawURL string
	}{
		{name: "aws_ipv4", rawURL: "http://169.254.169.254/latest/meta-data/"},
		{name: "aws_ipv4_uppercase_scheme", rawURL: "HTTP://169.254.169.254/latest/meta-data/"},
		{name: "gcp_uppercase_host", rawURL: "http://METADATA.google.internal/computeMetadata/v1/"},
		{name: "gcp_trailing_dot", rawURL: "http://metadata.google.internal./computeMetadata/v1/"},
		{name: "gcp_short_host", rawURL: "http://metadata.goog/computeMetadata/v1/"},
		{name: "ipv4_mapped_ipv6", rawURL: "http://[::ffff:169.254.169.254]/latest/meta-data/"},
		{name: "aws_ipv6", rawURL: "http://[fd00:ec2::254]/latest/meta-data/"},
		{name: "ecs_metadata", rawURL: "http://169.254.170.2/v2/credentials"},
		{name: "alibaba_metadata", rawURL: "http://100.100.100.200/latest/meta-data/"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			r := runner{
				jitter: zeroJitter,
				roundTrip: func(req *http.Request) (*http.Response, error) {
					requests.Add(1)
					return nil, fmt.Errorf("unexpected request to %s", req.URL)
				},
			}

			res := runSingleManifest(t, r, fmt.Sprintf("targets:\n  - name: test\n    url: %q\n    retries: 2\n", tc.rawURL))
			if got, want := res.Error, errSSRFBlocked.Error(); got != want {
				t.Errorf("probe(%q) Error = %q, want %q", tc.rawURL, got, want)
			}
			if res.Up {
				t.Errorf("probe(%q) Up = true, want false", tc.rawURL)
			}
			if got := requests.Load(); got != 0 {
				t.Errorf("probe(%q) sent %d requests, want 0", tc.rawURL, got)
			}
		})
	}
}

func TestProbeTargetStopsRetryingOnWrappedSSRFError(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	r := runner{
		jitter: zeroJitter,
		roundTrip: func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, fmt.Errorf("dial blocked: %w", errSSRFBlocked)
		},
	}

	res := runSingleManifest(t, r, `targets:
  - name: test
    url: http://example.com
    retries: 2
`)
	if res.Up {
		t.Error("res.Up = true, want false")
	}
	if got, want := res.Error, errSSRFBlocked.Error(); got != want {
		t.Errorf("res.Error = %q, want %q", got, want)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
}

func TestProbeTargetRetriesUnrelatedSSRFAlertText(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	r := runner{
		jitter: zeroJitter,
		roundTrip: func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, errors.New("upstream proxy: SSRF Alert banner")
		},
	}

	res := runSingleManifest(t, r, `targets:
  - name: test
    url: http://example.com
    retries: 2
`)
	if res.Up {
		t.Error("res.Up = true, want false")
	}
	if want := "upstream proxy: SSRF Alert banner"; !strings.Contains(res.Error, want) {
		t.Errorf("res.Error = %q, want substring %q", res.Error, want)
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
}

func TestProbeTargetBlocksResolvedMetadataIPs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ip   string
	}{
		{name: "aws_ipv4", ip: "169.254.169.254"},
		{name: "ipv4_mapped_ipv6", ip: "::ffff:169.254.169.254"},
		{name: "aws_ipv6", ip: "fd00:ec2::254"},
		{name: "ecs_metadata", ip: "169.254.170.2"},
		{name: "alibaba_metadata", ip: "100.100.100.200"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var lookups atomic.Int32
			addr := netip.MustParseAddr(tc.ip)
			r := runner{
				jitter: zeroJitter,
				lookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
					lookups.Add(1)
					if host != "metadata-alias.test" {
						t.Errorf("lookupIP host = %q, want %q", host, "metadata-alias.test")
					}
					return []netip.Addr{addr}, nil
				},
			}

			res := runSingleManifest(t, r, `targets:
  - name: test
    url: http://metadata-alias.test:80/latest/meta-data/
    retries: 2
`)
			if res.Up {
				t.Error("res.Up = true, want false")
			}
			if got, want := res.Error, errSSRFBlocked.Error(); got != want {
				t.Errorf("res.Error = %q, want %q", got, want)
			}
			if got := lookups.Load(); got != 1 {
				t.Errorf("lookups = %d, want 1", got)
			}
		})
	}
}

func TestProbeTargetRejectsMultiIPResponseWithBlockedMetadataIP(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		addrs []netip.Addr
	}{
		{
			name: "allowed_then_blocked",
			addrs: []netip.Addr{
				netip.MustParseAddr("127.0.0.1"),
				netip.MustParseAddr("169.254.169.254"),
			},
		},
		{
			name: "blocked_then_allowed",
			addrs: []netip.Addr{
				netip.MustParseAddr("fd00:ec2::254"),
				netip.MustParseAddr("127.0.0.1"),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)

			_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
			if err != nil {
				t.Fatalf("Setup: net.SplitHostPort(%q): %v", server.URL, err)
			}

			var lookups atomic.Int32
			r := runner{
				jitter: zeroJitter,
				lookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
					lookups.Add(1)
					if host != "rebind.test" {
						t.Errorf("lookupIP host = %q, want %q", host, "rebind.test")
					}
					return tc.addrs, nil
				},
			}

			res := runSingleManifest(t, r, fmt.Sprintf(`targets:
  - name: test
    url: http://rebind.test:%s/
    retries: 2
`, port))
			if res.Up {
				t.Error("res.Up = true, want false")
			}
			if got, want := res.Error, errSSRFBlocked.Error(); got != want {
				t.Errorf("res.Error = %q, want %q", got, want)
			}
			if got := lookups.Load(); got != 1 {
				t.Errorf("lookups = %d, want 1", got)
			}
			if got := requests.Load(); got != 0 {
				t.Errorf("requests = %d, want 0", got)
			}
		})
	}
}

func TestProbeTargetAllowsResolvedIPv4Loopback(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatalf("Setup: net.SplitHostPort(%q): %v", server.URL, err)
	}

	var lookups atomic.Int32
	r := runner{
		jitter: zeroJitter,
		lookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			lookups.Add(1)
			if host != "allowed.test" {
				t.Errorf("lookupIP host = %q, want %q", host, "allowed.test")
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
	}

	res := runSingleManifest(t, r, fmt.Sprintf("targets:\n  - name: test\n    url: http://allowed.test:%s/\n", port))
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if got := lookups.Load(); got != 1 {
		t.Errorf("lookups = %d, want 1", got)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}

func TestProbeTargetAllowsResolvedIPv6Loopback(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Fatalf("Setup: net.Listen(tcp6): %v", err)
	}

	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	server.Listener = ln
	server.Start()
	t.Cleanup(server.Close)

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("Setup: net.SplitHostPort(%q): %v", ln.Addr().String(), err)
	}

	var lookups atomic.Int32
	r := runner{
		jitter: zeroJitter,
		lookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			lookups.Add(1)
			if host != "allowed-v6.test" {
				t.Errorf("lookupIP host = %q, want %q", host, "allowed-v6.test")
			}
			return []netip.Addr{netip.MustParseAddr("::1")}, nil
		},
	}

	res := runSingleManifest(t, r, fmt.Sprintf("targets:\n  - name: test\n    url: http://allowed-v6.test:%s/\n", port))
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if got := lookups.Load(); got != 1 {
		t.Errorf("lookups = %d, want 1", got)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}

func TestProbeTargetDialsFallbackCandidate(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatalf("Setup: net.SplitHostPort(%q): %v", server.URL, err)
	}

	r := runner{
		jitter: zeroJitter,
		lookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "fallback.test" {
				t.Errorf("lookupIP host = %q, want %q", host, "fallback.test")
			}
			return []netip.Addr{
				netip.MustParseAddr("::1"),
				netip.MustParseAddr("127.0.0.1"),
			}, nil
		},
	}

	res := runSingleManifest(t, r, fmt.Sprintf("targets:\n  - name: test\n    url: http://fallback.test:%s/\n", port))
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}

func TestProbeTargetCapturesResponseBasics(t *testing.T) {
	t.Parallel()
	wantBody := "Hello, Prober!"
	wantHeaderKey := "X-Response-Header"
	wantHeaderValue := "response-value"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wantHeaderKey, wantHeaderValue)
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(wantBody)) // test server response write
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf("targets:\n  - name: test\n    url: %s\n", server.URL))

	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if res.Up {
		t.Error("res.Up = true for 418, want false")
	}
	if got, want := res.FailedAssertion, "status >= 200 && status < 400"; got != want {
		t.Errorf("res.FailedAssertion = %q, want %q", got, want)
	}
	if res.Status != http.StatusTeapot {
		t.Errorf("res.Status = %d, want %d", res.Status, http.StatusTeapot)
	}
	if !strings.Contains(res.Body, wantBody) {
		t.Errorf("res.Body = %q, want substring %q", res.Body, wantBody)
	}
	if got, ok := res.Headers[wantHeaderKey]; !ok || got != wantHeaderValue {
		t.Errorf("res.Headers[%q] = (%q, %v), want (%q, true)", wantHeaderKey, got, ok, wantHeaderValue)
	}
	if res.LatencyMS < 0 {
		t.Errorf("res.LatencyMS = %d, want >= 0", res.LatencyMS)
	}
}

func TestProbeTargetFailedAssertion(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    assertions:
      - status == 404
`, server.URL))

	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if res.Up {
		t.Error("res.Up = true, want false")
	}
	if got, want := res.FailedAssertion, "status == 404"; got != want {
		t.Errorf("res.FailedAssertion = %q, want %q", got, want)
	}
}

func TestProbeTargetTimeoutAndCancel(t *testing.T) {
	t.Parallel()
	r := runner{
		jitter: zeroJitter,
		roundTrip: func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	plan, err := Prepare(writeManifestFile(t, "targets:\n  - name: slow\n    url: http://example.com\n    timeout: 10\n"))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}
	summary := r.execute(ctx, plan, nil)
	if len(summary.Results) != 1 {
		t.Fatalf("len(summary.Results) = %d, want 1", len(summary.Results))
	}
	res := summary.Results[0]

	if !strings.Contains(res.Error, "context deadline exceeded") {
		t.Errorf("res.Error = %q, want substring %q", res.Error, "context deadline exceeded")
	}
	if res.Up {
		t.Error("res.Up = true, want false")
	}
}

func TestProbeTargetBodyReadError(t *testing.T) {
	t.Parallel()
	r := runner{
		jitter: zeroJitter,
		roundTrip: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       failingReadCloser{err: errors.New("connection reset by peer")},
			}, nil
		},
	}

	res := runSingleManifest(t, r, "targets:\n  - name: test\n    url: http://example.com\n")
	if res.Up {
		t.Error("res.Up = true, want false")
	}
	if want := "connection reset by peer"; !strings.Contains(res.Error, want) {
		t.Errorf("res.Error = %q, want substring %q", res.Error, want)
	}
}

func TestProbeTargetRequestBody(t *testing.T) {
	t.Parallel()
	wantBody := "request body content"
	var gotBody string
	var readErr error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		readErr = err
		gotBody = string(data)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    method: POST
    body: %q
`, server.URL, wantBody))
	if readErr != nil {
		t.Errorf("server io.ReadAll(r.Body) returned error: %v", readErr)
	}
	if gotBody != wantBody {
		t.Errorf("request body = %q, want %q", gotBody, wantBody)
	}
	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
}

func TestProbeTargetCapturesSSLInfo(t *testing.T) {
	t.Parallel()
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(tlsServer.Close)

	r := runner{
		jitter:  zeroJitter,
		rootCAs: tlsServerRootCAs(tlsServer),
	}
	res := runSingleManifest(t, r, fmt.Sprintf("targets:\n  - name: test\n    url: %s\n", tlsServer.URL))

	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if res.SSLDaysLeft < 0 {
		t.Errorf("res.SSLDaysLeft = %d, want >= 0", res.SSLDaysLeft)
	}
	if res.SSLIssuer == "" {
		t.Error("res.SSLIssuer = \"\", want non-empty")
	}
	if res.SSLSubject == "" {
		t.Error("res.SSLSubject = \"\", want non-empty")
	}
}

func TestProbeTargetVerifiedTLSUsesSafeDial(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(tlsServer.Close)

	_, port, err := net.SplitHostPort(strings.TrimPrefix(tlsServer.URL, "https://"))
	if err != nil {
		t.Fatalf("Setup: net.SplitHostPort(%q): %v", tlsServer.URL, err)
	}

	var allowedLookups atomic.Int32
	allowedRunner := runner{
		jitter:  zeroJitter,
		rootCAs: tlsServerRootCAs(tlsServer),
		lookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			allowedLookups.Add(1)
			if host != "example.com" {
				t.Errorf("allowed lookupIP host = %q, want %q", host, "example.com")
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
	}
	allowedRes := runSingleManifest(t, allowedRunner, fmt.Sprintf("targets:\n  - name: verified-tls\n    url: https://example.com:%s/\n", port))
	if allowedRes.Error != "" {
		t.Errorf("allowedRes.Error = %q, want empty", allowedRes.Error)
	}
	if !allowedRes.Up {
		t.Error("allowedRes.Up = false, want true")
	}
	if got := allowedLookups.Load(); got != 1 {
		t.Errorf("allowedLookups = %d, want 1", got)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("requests after allowed probe = %d, want 1", got)
	}

	var blockedLookups atomic.Int32
	blockedRunner := runner{
		jitter:  zeroJitter,
		rootCAs: tlsServerRootCAs(tlsServer),
		lookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			blockedLookups.Add(1)
			if host != "example.com" {
				t.Errorf("blocked lookupIP host = %q, want %q", host, "example.com")
			}
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		},
	}
	blockedRes := runSingleManifest(t, blockedRunner, fmt.Sprintf("targets:\n  - name: blocked-tls\n    url: https://example.com:%s/\n    retries: 2\n", port))
	if blockedRes.Up {
		t.Error("blockedRes.Up = true, want false")
	}
	if got, want := blockedRes.Error, errSSRFBlocked.Error(); got != want {
		t.Errorf("blockedRes.Error = %q, want %q", got, want)
	}
	if got := blockedLookups.Load(); got != 1 {
		t.Errorf("blockedLookups = %d, want 1", got)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("requests after blocked probe = %d, want 1", got)
	}
}

func TestProbeTargetSSLSkipVerify(t *testing.T) {
	t.Parallel()
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(tlsServer.Close)

	res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    ssl_skip_verify: true
`, tlsServer.URL))

	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if res.SSLDaysLeft < 0 {
		t.Errorf("res.SSLDaysLeft = %d, want >= 0", res.SSLDaysLeft)
	}
	if res.SSLIssuer == "" {
		t.Error("res.SSLIssuer = \"\", want non-empty")
	}
	if res.SSLSubject == "" {
		t.Error("res.SSLSubject = \"\", want non-empty")
	}
}

func TestProbeTargetStripsPortFromHostForSNI(t *testing.T) {
	t.Parallel()
	var gotHost, gotSNI string
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		if r.TLS != nil {
			gotSNI = r.TLS.ServerName
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(tlsServer.Close)

	r := runner{
		jitter:  zeroJitter,
		rootCAs: tlsServerRootCAs(tlsServer),
	}
	res := runSingleManifest(t, r, fmt.Sprintf(`targets:
  - name: test
    url: %s
    headers:
      Host: example.com:8443
`, tlsServer.URL))

	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if want := "example.com:8443"; gotHost != want {
		t.Errorf("r.Host = %q, want %q", gotHost, want)
	}
	if want := "example.com"; gotSNI != want {
		t.Errorf("TLS ServerName = %q, want %q", gotSNI, want)
	}
}

func TestProbeTargetHTTPSHostOverrides(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		headerKey string
		hostVal   string
		wantSNI   string
	}{
		{
			name:      "bare_hostname",
			headerKey: "Host",
			hostVal:   "example.com",
			wantSNI:   "example.com",
		},
		{
			name:      "lowercase_with_port",
			headerKey: "host",
			hostVal:   "example.com:8443",
			wantSNI:   "example.com",
		},
		{
			name:      "uppercase_ipv6_with_port",
			headerKey: "HOST",
			hostVal:   "[::1]:8443",
			wantSNI:   "",
		},
		{
			name:      "mixed_case_ipv6",
			headerKey: "hOsT",
			hostVal:   "[::1]",
			wantSNI:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gotHost, gotSNI string
			tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHost = r.Host
				if r.TLS != nil {
					gotSNI = r.TLS.ServerName
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(tlsServer.Close)

			r := runner{
				jitter:  zeroJitter,
				rootCAs: tlsServerRootCAs(tlsServer),
			}
			res := runSingleManifest(t, r, fmt.Sprintf(`targets:
  - name: test
    url: %s
    headers:
      %s: %q
`, tlsServer.URL, tc.headerKey, tc.hostVal))

			if res.Error != "" {
				t.Errorf("res.Error = %q, want empty", res.Error)
			}
			if !res.Up {
				t.Error("res.Up = false, want true")
			}
			if gotHost != tc.hostVal {
				t.Errorf("r.Host = %q, want %q", gotHost, tc.hostVal)
			}
			if gotSNI != tc.wantSNI {
				t.Errorf("TLS ServerName = %q, want %q", gotSNI, tc.wantSNI)
			}
		})
	}
}

func TestProbeTargetRejectsMismatchedHTTPSHost(t *testing.T) {
	t.Parallel()
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(tlsServer.Close)

	r := runner{
		jitter:  zeroJitter,
		rootCAs: tlsServerRootCAs(tlsServer),
	}
	res := runSingleManifest(t, r, fmt.Sprintf(`targets:
  - name: test
    url: %s
    headers:
      host: wrong.invalid
`, tlsServer.URL))

	if res.Up {
		t.Error("res.Up = true, want false")
	}
	if want := "certificate is valid for"; !strings.Contains(res.Error, want) {
		t.Errorf("res.Error = %q, want substring %q", res.Error, want)
	}
}

func TestProbeTargetPlainHTTPHostOverride(t *testing.T) {
	t.Parallel()
	var gotHost string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    headers:
      host: virtual.example.com:8080
`, server.URL))

	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if want := "virtual.example.com:8080"; gotHost != want {
		t.Errorf("r.Host = %q, want %q", gotHost, want)
	}
}

type recordedTLSRequests struct {
	mu    sync.Mutex
	addrs []string
	hosts []string
	snis  []string
}

func (rec *recordedTLSRequests) record(r *http.Request) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.addrs = append(rec.addrs, r.RemoteAddr)
	rec.hosts = append(rec.hosts, r.Host)
	if r.TLS != nil {
		rec.snis = append(rec.snis, r.TLS.ServerName)
	}
}

func newConnCountingTLSServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var newConns atomic.Int32
	tlsServer := httptest.NewUnstartedServer(handler)
	tlsServer.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	tlsServer.StartTLS()
	t.Cleanup(tlsServer.Close)
	return tlsServer, &newConns
}

func TestProbeTargetRetriesReusePooledTLSConnection(t *testing.T) {
	t.Parallel()
	var (
		requests atomic.Int32
		rec      recordedTLSRequests
	)
	tlsServer, newConns := newConnCountingTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		attempt := requests.Add(1)
		rec.record(r)
		if attempt == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	r := runner{
		jitter:  zeroJitter,
		rootCAs: tlsServerRootCAs(tlsServer),
	}
	res := runSingleManifest(t, r, fmt.Sprintf(`targets:
  - name: test
    url: %s
    retries: 1
    headers:
      host: example.com:8443
    assertions:
      - status == 200
`, tlsServer.URL))

	if res.Error != "" {
		t.Errorf("res.Error = %q, want empty", res.Error)
	}
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("requests = %d, want 2", got)
	}
	if got := newConns.Load(); got != 1 {
		t.Errorf("new TLS connections = %d, want 1", got)
	}
	if len(rec.addrs) != 2 {
		t.Fatalf("len(rec.addrs) = %d, want 2", len(rec.addrs))
	}
	if rec.addrs[0] != rec.addrs[1] {
		t.Errorf("remote addresses = %v, want identical pooled connection", rec.addrs)
	}
	if diff := cmp.Diff([]string{"example.com:8443", "example.com:8443"}, rec.hosts); diff != "" {
		t.Errorf("recorded Host headers mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"example.com", "example.com"}, rec.snis); diff != "" {
		t.Errorf("recorded SNI values mismatch (-want +got):\n%s", diff)
	}
}

func TestProbeTargetTargetsSharingHostReusePooledTLSConnection(t *testing.T) {
	t.Parallel()
	var (
		requests atomic.Int32
		rec      recordedTLSRequests
	)
	tlsServer, newConns := newConnCountingTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		rec.record(r)
		w.WriteHeader(http.StatusOK)
	})

	r := runner{
		jitter:         zeroJitter,
		maxConcurrency: 1,
		rootCAs:        tlsServerRootCAs(tlsServer),
	}
	plan, err := Prepare(writeManifestFile(t, fmt.Sprintf(`targets:
  - name: first
    url: %s
    headers:
      host: example.com
  - name: second
    url: %s
    headers:
      HOST: example.com:8443
`, tlsServer.URL, tlsServer.URL)))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	summary := r.execute(t.Context(), plan, nil)
	if summary.Passed != 2 || summary.Failed != 0 {
		t.Errorf("summary (Passed, Failed) = (%d, %d), want (2, 0)", summary.Passed, summary.Failed)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("requests = %d, want 2", got)
	}
	if got := newConns.Load(); got != 1 {
		t.Errorf("new TLS connections = %d, want 1", got)
	}
	if len(rec.addrs) != 2 {
		t.Fatalf("len(rec.addrs) = %d, want 2", len(rec.addrs))
	}
	if rec.addrs[0] != rec.addrs[1] {
		t.Errorf("remote addresses = %v, want identical pooled connection", rec.addrs)
	}
	if diff := cmp.Diff([]string{"example.com", "example.com:8443"}, rec.hosts); diff != "" {
		t.Errorf("recorded Host headers mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"example.com", "example.com"}, rec.snis); diff != "" {
		t.Errorf("recorded SNI values mismatch (-want +got):\n%s", diff)
	}
}

func TestProbeTargetIPLiteralHostOverridesShareTLSConnection(t *testing.T) {
	t.Parallel()
	var (
		requests atomic.Int32
		rec      recordedTLSRequests
	)
	tlsServer, newConns := newConnCountingTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		rec.record(r)
		w.WriteHeader(http.StatusOK)
	})

	r := runner{
		jitter:         zeroJitter,
		maxConcurrency: 1,
		rootCAs:        tlsServerRootCAs(tlsServer),
	}
	plan, err := Prepare(writeManifestFile(t, fmt.Sprintf(`targets:
  - name: default-host
    url: %s
  - name: ipv4-host
    url: %s
    headers:
      host: 127.0.0.1:8443
  - name: ipv6-host
    url: %s
    headers:
      HOST: "[::1]:8443"
`, tlsServer.URL, tlsServer.URL, tlsServer.URL)))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	summary := r.execute(t.Context(), plan, nil)
	if summary.Passed != 3 || summary.Failed != 0 {
		t.Errorf("summary (Passed, Failed) = (%d, %d), want (3, 0)", summary.Passed, summary.Failed)
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("requests = %d, want 3", got)
	}
	if got := newConns.Load(); got != 1 {
		t.Errorf("new TLS connections = %d, want 1", got)
	}
	if len(rec.addrs) != 3 {
		t.Fatalf("len(rec.addrs) = %d, want 3", len(rec.addrs))
	}
	if rec.addrs[0] != rec.addrs[1] || rec.addrs[0] != rec.addrs[2] {
		t.Errorf("remote addresses = %v, want identical pooled connection", rec.addrs)
	}
	if diff := cmp.Diff([]string{"", "", ""}, rec.snis); diff != "" {
		t.Errorf("recorded SNI values mismatch (-want +got):\n%s", diff)
	}
	if got, want := rec.hosts[1], "127.0.0.1:8443"; got != want {
		t.Errorf("rec.hosts[1] = %q, want %q", got, want)
	}
	if got, want := rec.hosts[2], "[::1]:8443"; got != want {
		t.Errorf("rec.hosts[2] = %q, want %q", got, want)
	}
}

func TestProbeTargetRetriesUntilSuccess(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    retries: 1
    assertions:
      - status == 200
`, server.URL))
	if !res.Up {
		t.Error("res.Up = false, want true")
	}
	if got := attempts.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
}

func TestProbeTargetReturnsFailureAfterExhaustingRetries(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	res := executeSingleManifest(t, fmt.Sprintf(`targets:
  - name: test
    url: %s
    retries: 2
    assertions:
      - status == 200
`, server.URL))
	if res.Up {
		t.Error("res.Up = true, want false")
	}
	if got, want := res.FailedAssertion, "status == 200"; got != want {
		t.Errorf("res.FailedAssertion = %q, want %q", got, want)
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
}

func TestRunnerBoundsMaxConcurrency(t *testing.T) {
	t.Parallel()
	var inFlight, maxInFlight atomic.Int32
	entered := make(chan struct{}, 6)
	release := make(chan struct{})

	r := runner{
		jitter:         zeroJitter,
		maxConcurrency: 2,
		roundTrip: func(*http.Request) (*http.Response, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			inFlight.Add(-1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		},
	}

	var b strings.Builder
	b.WriteString("targets:\n")
	for i := range 6 {
		fmt.Fprintf(&b, "  - name: t-%d\n    url: http://example.com\n", i)
	}
	plan, err := Prepare(writeManifestFile(t, b.String()))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	done := make(chan Summary, 1)
	go func() {
		done <- r.execute(t.Context(), plan, nil)
	}()

	<-entered
	<-entered
	if got := inFlight.Load(); got != 2 {
		t.Errorf("inFlight while blocked = %d, want 2", got)
	}
	close(release)

	summary := <-done
	if summary.Passed != 6 {
		t.Errorf("summary.Passed = %d, want 6", summary.Passed)
	}
	if got := maxInFlight.Load(); got != 2 {
		t.Errorf("maxInFlight = %d, want 2", got)
	}
}

func TestRunnerCancelsDuringJitter(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	r := runner{
		jitter: func() time.Duration { return 10 * time.Second },
	}

	plan, err := Prepare(writeManifestFile(t, fmt.Sprintf(`targets:
  - name: a
    url: %s
  - name: b
    url: %s
    disabled: true
`, server.URL, server.URL)))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	summary := r.execute(ctx, plan, nil)
	if got := requests.Load(); got != 0 {
		t.Errorf("requests = %d, want 0", got)
	}
	if summary.Total != 2 || summary.Passed != 0 || summary.Failed != 1 || summary.Skipped != 1 {
		t.Errorf("summary counts (Total, Passed, Failed, Skipped) = (%d, %d, %d, %d), want (2, 0, 1, 1)",
			summary.Total, summary.Passed, summary.Failed, summary.Skipped)
	}
	if len(summary.Results) != 1 {
		t.Fatalf("len(summary.Results) = %d, want 1", len(summary.Results))
	}
	if !strings.Contains(summary.Results[0].Error, "context canceled") {
		t.Errorf("Results[0].Error = %q, want substring %q", summary.Results[0].Error, "context canceled")
	}
	if got, want := summary.Results[0].Method, http.MethodGet; got != want {
		t.Errorf("Results[0].Method = %q, want %q", got, want)
	}
}

func TestRunnerUsesInjectedClock(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var ticks atomic.Int64
	r := runner{
		jitter: zeroJitter,
		now: func() time.Time {
			return base.Add(time.Duration(ticks.Add(1)) * 10 * time.Millisecond)
		},
	}

	plan, err := Prepare(writeManifestFile(t, fmt.Sprintf("targets:\n  - name: a\n    url: %s\n", server.URL)))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	summary := r.execute(t.Context(), plan, nil)
	if len(summary.Results) != 1 {
		t.Fatalf("len(summary.Results) = %d, want 1", len(summary.Results))
	}
	if got := summary.Results[0].Timestamp.Year(); got != 2026 {
		t.Errorf("Results[0].Timestamp.Year() = %d, want 2026", got)
	}
	if summary.Results[0].LatencyMS <= 0 {
		t.Errorf("Results[0].LatencyMS = %d, want > 0", summary.Results[0].LatencyMS)
	}
	if summary.Duration <= 0 {
		t.Errorf("summary.Duration = %v, want > 0", summary.Duration)
	}
}

func TestRunnerStampsSkippedTargetsWithInjectedClock(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var ticks atomic.Int64
	r := runner{
		jitter: zeroJitter,
		now: func() time.Time {
			return base.Add(time.Duration(ticks.Add(1)) * 10 * time.Millisecond)
		},
	}

	plan, err := Prepare(writeManifestFile(t, `targets:
  - name: first-skip
    url: http://example.com/first
    method: POST
    disabled: true
    tags:
      env: prod
  - name: second-skip
    url: http://example.com/second
    disabled: true
`))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	var published int
	summary := r.execute(t.Context(), plan, func(Result) {
		published++
	})
	if published != 0 {
		t.Errorf("published = %d, want 0", published)
	}
	want := Summary{
		Total:    2,
		Skipped:  2,
		Duration: 30 * time.Millisecond,
		SkippedResults: []Result{
			{
				Name:       "first-skip",
				URL:        "http://example.com/first",
				Method:     http.MethodPost,
				SkipReason: "target disabled",
				Timestamp:  base.Add(20 * time.Millisecond),
				Tags:       map[string]string{"env": "prod"},
			},
			{
				Name:       "second-skip",
				URL:        "http://example.com/second",
				Method:     http.MethodGet,
				SkipReason: "target disabled",
				Timestamp:  base.Add(30 * time.Millisecond),
			},
		},
	}
	if diff := cmp.Diff(want, summary); diff != "" {
		t.Errorf("summary mismatch (-want +got):\n%s", diff)
	}
}

func TestExecuteSummary(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	plan, err := Prepare(writeManifestFile(t, fmt.Sprintf(`targets:
  - name: pass
    url: %s
    assertions:
      - status == 200
  - name: fail
    url: %s
    assertions:
      - status == 500
  - name: skip
    url: %s
    disabled: true
`, server.URL, server.URL, server.URL)))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	var published []string
	summary := Execute(t.Context(), plan, func(res Result) {
		published = append(published, res.Name)
	}, nil, WithoutStagger())

	if summary.Total != 3 || summary.Passed != 1 || summary.Failed != 1 || summary.Skipped != 1 {
		t.Errorf("summary counts (Total, Passed, Failed, Skipped) = (%d, %d, %d, %d), want (3, 1, 1, 1)",
			summary.Total, summary.Passed, summary.Failed, summary.Skipped)
	}
	if len(summary.Results) != 2 {
		t.Errorf("len(summary.Results) = %d, want 2", len(summary.Results))
	}
	if len(summary.SkippedResults) != 1 {
		t.Fatalf("len(summary.SkippedResults) = %d, want 1", len(summary.SkippedResults))
	}
	if got, want := summary.SkippedResults[0].Method, http.MethodGet; got != want {
		t.Errorf("SkippedResults[0].Method = %q, want %q", got, want)
	}
	if diff := cmp.Diff([]string{"pass", "fail"}, published, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
		t.Errorf("published target names mismatch (-want +got):\n%s", diff)
	}
	if summary.Duration < 0 {
		t.Errorf("summary.Duration = %v, want >= 0", summary.Duration)
	}
}

func TestExecuteSetsSkipReasonForDisabledTargets(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	plan, err := Prepare(writeManifestFile(t, fmt.Sprintf(`targets:
  - name: active
    url: %s
  - name: disabled-first
    url: %s/first
    disabled: true
  - name: disabled-second
    url: %s/second
    method: POST
    disabled: true
`, server.URL, server.URL, server.URL)))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	summary := Execute(t.Context(), plan, nil, WithoutStagger())
	if len(summary.Results) != 1 {
		t.Fatalf("len(summary.Results) = %d, want 1", len(summary.Results))
	}
	if !summary.Results[0].Up {
		t.Errorf("Results[0].Up = false (error=%q), want true", summary.Results[0].Error)
	}
	if got := summary.Results[0].SkipReason; got != "" {
		t.Errorf("Results[0].SkipReason = %q, want empty", got)
	}
	if len(summary.SkippedResults) != 2 {
		t.Fatalf("len(summary.SkippedResults) = %d, want 2", len(summary.SkippedResults))
	}
	for i, res := range summary.SkippedResults {
		if got, want := res.SkipReason, "target disabled"; got != want {
			t.Errorf("SkippedResults[%d] (%s) SkipReason = %q, want %q", i, res.Name, got, want)
		}
	}
}

func TestExecuteWithoutStagger(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	plan, err := Prepare(writeManifestFile(t, fmt.Sprintf("targets:\n  - name: a\n    url: %s\n", server.URL)))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	var staggerCalled atomic.Bool
	withSlowStagger := Option(func(r *runner) {
		r.jitter = func() time.Duration {
			staggerCalled.Store(true)
			return 0
		}
	})

	summary := Execute(t.Context(), plan, nil, withSlowStagger, WithoutStagger())
	if staggerCalled.Load() {
		t.Error("staggerCalled = true, want false (WithoutStagger must override earlier stagger option)")
	}
	if summary.Passed != 1 {
		t.Errorf("summary.Passed = %d, want 1", summary.Passed)
	}
}

func TestExecuteRespectsCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	plan, err := Prepare(writeManifestFile(t, "targets:\n  - name: a\n    url: http://example.com\n"))
	if err != nil {
		t.Fatalf("Setup: Prepare(): %v", err)
	}

	summary := Execute(ctx, plan, nil)
	if summary.Total != 1 || summary.Failed != 1 {
		t.Errorf("summary (Total, Failed) = (%d, %d), want (1, 1)", summary.Total, summary.Failed)
	}
	if len(summary.Results) != 1 {
		t.Fatalf("len(summary.Results) = %d, want 1", len(summary.Results))
	}
	if !strings.Contains(summary.Results[0].Error, "context canceled") {
		t.Errorf("Results[0].Error = %q, want substring %q", summary.Results[0].Error, "context canceled")
	}
}

type failingReadCloser struct {
	err error
}

func (f failingReadCloser) Read([]byte) (int, error) { return 0, f.err }
func (failingReadCloser) Close() error               { return nil }
