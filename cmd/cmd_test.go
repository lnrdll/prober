package cmd

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/lnrdll/prober/internal/prober"
	"github.com/spf13/cobra"
)

// executeRoot runs a fresh root command with args and returns what it wrote to
// stdout and the error it returned.
func executeRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRootCmd(currentBuildInfo(), prober.WithoutStagger())
	out := new(bytes.Buffer)
	root.SetArgs(args)
	root.SetOut(out)
	root.SetErr(io.Discard)
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

// newTargetServer starts a local server that answers every request with 200.
func newTargetServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server
}

// manifestTarget is one target in a test manifest. An empty assertion leaves
// the target on the default assertion.
type manifestTarget struct {
	name      string
	assertion string
}

// writeManifest writes a manifest whose targets all probe rawURL and returns
// its path.
func writeManifest(t *testing.T, rawURL string, targets ...manifestTarget) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("targets:\n")
	for _, target := range targets {
		b.WriteString("  - name: ")
		b.WriteString(target.name)
		b.WriteString("\n    url: ")
		b.WriteString(rawURL)
		b.WriteByte('\n')
		if target.assertion != "" {
			b.WriteString("    assertions:\n      - ")
			b.WriteString(target.assertion)
			b.WriteByte('\n')
		}
	}
	path := filepath.Join(t.TempDir(), "targets.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("Setup: write manifest %q: %v", path, err)
	}
	return path
}

func TestRunCmdSummaryAllowedFailures(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "failing", assertion: "status == 500"})
	filePath := filepath.Join(t.TempDir(), "prober.log")

	out, err := executeRoot(t, "run", "-c", path, "-o", "summary", "-o", "file", "--file", filePath)
	if err != nil {
		t.Fatalf("prober run returned unexpected error: %v", err)
	}
	for _, want := range []string{"Summary: total=1", "FAILED " + server.URL} {
		if !strings.Contains(out, want) {
			t.Errorf("prober run stdout = %q, want substring %q", out, want)
		}
	}
}

func TestRunCmdSummarySuppressesDefaultStdout(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "failing", assertion: "status == 500"})

	out, err := executeRoot(t, "run", "-c", path, "-o", "summary")
	if err != nil {
		t.Fatalf("prober run -o summary returned unexpected error: %v", err)
	}
	for _, want := range []string{"Summary: total=1", "FAILED " + server.URL} {
		if !strings.Contains(out, want) {
			t.Errorf("prober run -o summary stdout = %q, want substring %q", out, want)
		}
	}
	if strings.Contains(out, "{") {
		t.Errorf("prober run -o summary stdout = %q, want no JSON output", out)
	}
}

func TestRunCmdDefaultStdoutJSON(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "passing", assertion: "status == 200"})

	out, err := executeRoot(t, "run", "-c", path)
	if err != nil {
		t.Fatalf("prober run returned unexpected error: %v", err)
	}
	if want := `"msg":"Uptime check passed"`; !strings.Contains(out, want) {
		t.Errorf("prober run stdout = %q, want substring %q", out, want)
	}
	if strings.Contains(out, "Summary:") {
		t.Errorf("prober run stdout = %q, want no Summary line", out)
	}
}

func TestRunCmdFailOnTargetFailure(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "failing", assertion: "status == 500"})
	filePath := filepath.Join(t.TempDir(), "prober.log")

	out, err := executeRoot(t, "run", "-c", path, "--fail-on-target-failure", "-o", "summary", "-o", "file", "--file", filePath)
	if err == nil || !strings.Contains(err.Error(), "1 target(s) failed") {
		t.Errorf("prober run --fail-on-target-failure err = %v, want substring %q", err, "1 target(s) failed")
	}
	if !strings.Contains(out, "Summary: total=1") {
		t.Errorf("prober run --fail-on-target-failure stdout = %q, want substring %q", out, "Summary: total=1")
	}
}

func TestRunCmdNoSummaryWhenNotSelected(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "passing", assertion: "status == 200"})
	filePath := filepath.Join(t.TempDir(), "prober.log")

	out, err := executeRoot(t, "run", "-c", path, "--fail-on-target-failure", "-o", "file", "--file", filePath)
	if err != nil {
		t.Fatalf("prober run -o file returned unexpected error: %v", err)
	}
	if out != "" {
		t.Errorf("prober run -o file stdout = %q, want empty", out)
	}
}

func TestRunCmdJUnitReport(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL,
		manifestTarget{name: "homepage", assertion: "status == 200"},
		manifestTarget{name: "api", assertion: "status == 500"},
	)
	reportPath := filepath.Join(t.TempDir(), "report.xml")

	out, err := executeRoot(t, "run", "-c", path, "-o", "junit", "--junit", reportPath)
	if err != nil {
		t.Fatalf("prober run -o junit returned unexpected error: %v", err)
	}
	if out != "" {
		t.Errorf("prober run -o junit stdout = %q, want empty", out)
	}

	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) returned unexpected error: %v", reportPath, err)
	}
	got := string(data)
	for _, want := range []string{"<testsuite", `name="homepage"`, `name="api"`, "status == 500"} {
		if !strings.Contains(got, want) {
			t.Errorf("JUnit report = %q, want substring %q", got, want)
		}
	}
}

func TestRunCmdUnknownOutput(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "passing"})

	_, err := executeRoot(t, "run", "-c", path, "-o", "unknown")
	want := `invalid output "unknown" (allowed: summary, junit, stdout, file, statsd-datadog, statsd-gcp)`
	if err == nil || err.Error() != want {
		t.Errorf("prober run -o unknown err = %v, want %q", err, want)
	}
}

func TestRunCmdDefaultOutputPaths(t *testing.T) {
	// Serial: t.Chdir mutates process working directory.
	server := newTargetServer(t)
	tests := []struct {
		name     string
		output   string
		wantFile string
	}{
		{name: "file", output: "file", wantFile: "prober.log"},
		{name: "junit", output: "junit", wantFile: "prober.xml"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeManifest(t, server.URL, manifestTarget{name: "passing"})
			t.Chdir(t.TempDir())

			if _, err := executeRoot(t, "run", "-c", path, "-o", tc.output); err != nil {
				t.Fatalf("prober run -o %s returned unexpected error: %v", tc.output, err)
			}
			if _, err := os.Stat(tc.wantFile); err != nil {
				t.Errorf("os.Stat(%q) after -o %s returned error: %v", tc.wantFile, tc.output, err)
			}
		})
	}
}

func TestRunCmdOutputSettingRequiresSelection(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "passing"})

	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "file",
			args:    []string{"--file", filepath.Join(t.TempDir(), "prober.log")},
			wantErr: "--file requires -o file",
		},
		{
			name:    "statsd_datadog",
			args:    []string{"--statsd-datadog", "127.0.0.1:9125"},
			wantErr: "--statsd-datadog requires -o statsd-datadog",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"run", "-c", path}, tc.args...)
			_, err := executeRoot(t, args...)
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("prober %v err = %v, want %q", args, err, tc.wantErr)
			}
		})
	}
}

func TestRunCmdRejectsEmptyOutputSetting(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "passing"})

	tests := []struct {
		name    string
		output  string
		wantErr string
	}{
		{
			name:    "junit",
			output:  "junit",
			wantErr: "--junit is required when -o junit is set",
		},
		{
			name:    "statsd_gcp",
			output:  "statsd-gcp",
			wantErr: "--statsd-gcp is required when -o statsd-gcp is set",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := executeRoot(t, "run", "-c", path, "-o", tc.output, "--"+tc.output, "")
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("prober run -o %s --%s \"\" err = %v, want %q", tc.output, tc.output, err, tc.wantErr)
			}
		})
	}
}

func TestRunCmdHelpMetadata(t *testing.T) {
	t.Parallel()
	runCmd, _, err := NewRootCmd().Find([]string{"run"})
	if err != nil {
		t.Fatalf("NewRootCmd().Find(run) returned unexpected error: %v", err)
	}

	type flagMeta struct {
		Shorthand string
		DefValue  string
		Usage     string
	}

	wantFlags := map[string]flagMeta{
		"output": {
			Shorthand: "o",
			DefValue:  "[]",
			Usage:     "Enable an output backend (repeatable): summary, junit, stdout, file, statsd-datadog, statsd-gcp",
		},
		"file": {
			DefValue: "prober.log",
			Usage:    "Append structured JSON log lines to a file",
		},
		"junit": {
			DefValue: "prober.xml",
			Usage:    "Write a JUnit XML report to a file",
		},
		"statsd-datadog": {
			DefValue: "127.0.0.1:8125",
			Usage:    "UDP network address location pointing to local Datadog daemon",
		},
		"statsd-gcp": {
			DefValue: "127.0.0.1:8125",
			Usage:    "UDP network address location pointing to local GCP Ops Agent",
		},
		"fail-on-target-failure": {
			DefValue: "false",
			Usage:    "Exit non-zero when any target fails",
		},
	}

	gotFlags := make(map[string]flagMeta, len(wantFlags))
	for name := range wantFlags {
		flag := runCmd.Flags().Lookup(name)
		if flag == nil {
			t.Errorf("runCmd.Flags().Lookup(%q) = nil, want flag", name)
			continue
		}
		gotFlags[name] = flagMeta{
			Shorthand: flag.Shorthand,
			DefValue:  flag.DefValue,
			Usage:     flag.Usage,
		}
	}

	if diff := cmp.Diff(wantFlags, gotFlags); diff != "" {
		t.Errorf("run command flag metadata mismatch (-want +got):\n%s", diff)
	}
}

func TestRunCmdIsolatesInvocations(t *testing.T) {
	t.Parallel()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "failing", assertion: "status == 500"})
	reportPath := filepath.Join(t.TempDir(), "report.xml")
	filePath := filepath.Join(t.TempDir(), "prober.log")

	out, err := executeRoot(t, "run", "-c", path, "--fail-on-target-failure", "-o", "summary", "-o", "junit", "--junit", reportPath)
	if err == nil || !strings.Contains(err.Error(), "1 target(s) failed") {
		t.Errorf("first invocation err = %v, want substring %q", err, "1 target(s) failed")
	}
	if !strings.Contains(out, "Summary: total=1") {
		t.Errorf("first invocation stdout = %q, want substring %q", out, "Summary: total=1")
	}
	if err := os.Remove(reportPath); err != nil {
		t.Fatalf("Setup: remove %q: %v", reportPath, err)
	}

	out, err = executeRoot(t, "run", "-c", path, "-o", "file", "--file", filePath)
	if err != nil {
		t.Fatalf("second invocation returned unexpected error: %v", err)
	}
	if out != "" {
		t.Errorf("second invocation stdout = %q, want empty", out)
	}
	if _, err := os.Stat(reportPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("os.Stat(%q) = %v, want os.ErrNotExist", reportPath, err)
	}
	if _, err := os.Stat(filePath); err != nil {
		t.Errorf("os.Stat(%q) returned unexpected error: %v", filePath, err)
	}

	first, _, err := NewRootCmd().Find([]string{"run"})
	if err != nil {
		t.Fatalf("first NewRootCmd().Find(run) returned unexpected error: %v", err)
	}
	if err := first.ParseFlags([]string{"--file", filePath}); err != nil {
		t.Fatalf("first.ParseFlags returned unexpected error: %v", err)
	}
	if !first.Flags().Changed("file") {
		t.Error("first.Flags().Changed(\"file\") = false, want true")
	}
	if got := first.Flags().Lookup("file").Value.String(); got != filePath {
		t.Errorf("first --file value = %q, want %q", got, filePath)
	}

	second, _, err := NewRootCmd().Find([]string{"run"})
	if err != nil {
		t.Fatalf("second NewRootCmd().Find(run) returned unexpected error: %v", err)
	}
	if second.Flags().Changed("file") {
		t.Error("second.Flags().Changed(\"file\") = true, want false")
	}
	if got, want := second.Flags().Lookup("file").Value.String(), "prober.log"; got != want {
		t.Errorf("second --file value = %q, want %q", got, want)
	}
}

func TestRunCmdReturnsOutputFailureWhenTargetFailuresAreAllowed(t *testing.T) {
	t.Parallel()
	out, err := runWithUnwritableJUnit(t, false)
	if err == nil {
		t.Fatal("runWithUnwritableJUnit(false) returned nil error, want output error")
	}
	if want := "output errors:\n  junit: publish summary failed: "; !strings.Contains(err.Error(), want) {
		t.Errorf("runWithUnwritableJUnit(false) err = %q, want substring %q", err.Error(), want)
	}
	if strings.Contains(err.Error(), "target(s) failed") {
		t.Errorf("runWithUnwritableJUnit(false) err = %q, want no target failure suffix", err.Error())
	}
	if want := "Summary: total=1 passed=0 failed=1"; !strings.Contains(out, want) {
		t.Errorf("runWithUnwritableJUnit(false) stdout = %q, want substring %q", out, want)
	}
}

func TestRunCmdReportsOutputFailureBeforeTargetFailures(t *testing.T) {
	t.Parallel()
	_, err := runWithUnwritableJUnit(t, true)
	if err == nil {
		t.Fatal("runWithUnwritableJUnit(true) returned nil error, want combined error")
	}
	pattern := `^output errors:\n  junit: publish summary failed: .+\n1 target\(s\) failed$`
	if matched, matchErr := regexp.MatchString(pattern, err.Error()); matchErr != nil || !matched {
		t.Errorf("runWithUnwritableJUnit(true) err = %q, want match for %q", err.Error(), pattern)
	}
}

// runWithUnwritableJUnit runs one failing target against a local server with
// the JUnit report pointed under a regular file, and returns the run's stdout
// and error.
func runWithUnwritableJUnit(t *testing.T, failOnTargets bool) (string, error) {
	t.Helper()
	server := newTargetServer(t)
	path := writeManifest(t, server.URL, manifestTarget{name: "failing", assertion: "status == 500"})
	regularFile := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(regularFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("Setup: write %q: %v", regularFile, err)
	}

	args := []string{"run", "-c", path, "-o", "summary", "-o", "junit", "--junit", filepath.Join(regularFile, "report.xml")}
	if failOnTargets {
		args = append(args, "--fail-on-target-failure")
	}
	return executeRoot(t, args...)
}

func TestAddConfigFlag(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE:          func(*cobra.Command, []string) error { return nil },
	}
	var configPath string
	addConfigFlag(cmd, &configPath)

	flag := cmd.Flags().Lookup("config")
	if flag == nil {
		t.Fatal("cmd.Flags().Lookup(\"config\") = nil, want flag")
	}
	if got, want := flag.Shorthand, "c"; got != want {
		t.Errorf("config flag Shorthand = %q, want %q", got, want)
	}

	cmd.SetArgs(nil)
	err := cmd.ExecuteContext(t.Context())
	if want := `required flag(s) "config" not set`; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("cmd.ExecuteContext() without -c err = %v, want substring %q", err, want)
	}

	cmd.SetArgs([]string{"-c", "targets.yaml"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("cmd.ExecuteContext(-c targets.yaml) returned unexpected error: %v", err)
	}
	if got, want := configPath, "targets.yaml"; got != want {
		t.Errorf("configPath = %q, want %q", got, want)
	}
}

func TestLintCmdValidConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "valid.yaml")
	manifest := "targets:\n  - name: test\n    url: http://example.com\n    assertions:\n      - status == 200\n"
	if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
		t.Fatalf("Setup: write %q: %v", path, err)
	}

	out, err := executeRoot(t, "lint", "-c", path)
	if err != nil {
		t.Fatalf("prober lint returned unexpected error: %v", err)
	}
	if want := "Configuration schema and CEL expressions are valid.\n"; out != want {
		t.Errorf("prober lint stdout = %q, want %q", out, want)
	}
}

func TestLintCmdValidDependencyDAG(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "valid-dag.yaml")
	manifest := `targets:
  - name: update
    url: http://example.com/update
    method: PUT
    depends_on:
      - create
  - name: create
    url: http://example.com/create
    method: POST
  - name: delete
    url: http://example.com/delete
    method: DELETE
    depends_on:
      - create
      - update
    always_run: true
  - name: disabled-after-enabled
    url: http://example.com/d1
    disabled: true
    depends_on:
      - create
  - name: disabled-after-disabled
    url: http://example.com/d2
    disabled: true
    depends_on:
      - disabled-after-enabled
`
	if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
		t.Fatalf("Setup: write %q: %v", path, err)
	}

	out, err := executeRoot(t, "lint", "-c", path)
	if err != nil {
		t.Fatalf("prober lint returned unexpected error: %v", err)
	}
	if want := "Configuration schema and CEL expressions are valid.\n"; out != want {
		t.Errorf("prober lint stdout = %q, want %q", out, want)
	}
}

func TestLintCmdInvalidConfigPath(t *testing.T) {
	t.Parallel()
	_, err := executeRoot(t, "lint", "-c", filepath.Join(t.TempDir(), "missing.yaml"))
	if err == nil || !strings.Contains(err.Error(), "read config") {
		t.Errorf("prober lint on missing file err = %v, want substring %q", err, "read config")
	}
}

// TestRunAndLintRejectSameManifests checks that run and lint reject the same
// bad manifest with the same error text before opening outputs or probing.
func TestRunAndLintRejectSameManifests(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	tests := []struct {
		name        string
		manifest    string
		missing     bool
		wantPattern string
	}{
		{
			name:        "missing_manifest",
			missing:     true,
			wantPattern: `^read config ".+missing\.yaml": `,
		},
		{
			name:        "malformed_yaml",
			manifest:    "targets: [",
			wantPattern: `^parse config ".+targets\.yaml": `,
		},
		{
			name:        "lowercase_method",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    method: get\n",
			wantPattern: `^validate config: target "test": method must be uppercase$`,
		},
		{
			name:        "malformed_header_name",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    headers:\n      \"X Bad\": value\n",
			wantPattern: `^validate config: target "test": invalid header name "X Bad"$`,
		},
		{
			name:        "control_byte_header_value",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    headers:\n      X-Test: \"bad\\r\\nvalue\"\n",
			wantPattern: `^validate config: target "test": invalid header value for "X-Test"$`,
		},
		{
			name:        "empty_host_header",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    headers:\n      host: \"\"\n",
			wantPattern: `^validate config: target "test": Host header cannot be empty$`,
		},
		{
			name:        "invalid_host_header",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    headers:\n      Host: example.com/path\n",
			wantPattern: `^validate config: target "test": invalid Host header "example\.com/path"$`,
		},
		{
			name:        "case_colliding_header_keys",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    headers:\n      X-Env: prod\n      x-env: staging\n",
			wantPattern: `^validate config: target "test": duplicate header name "X-Env"$`,
		},
		{
			name:        "case_colliding_host_header_keys",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    headers:\n      Host: one.example.com\n      host: two.example.com\n",
			wantPattern: `^validate config: target "test": duplicate header name "Host"$`,
		},
		{
			name:        "disabled_target_malformed_header",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    disabled: true\n    headers:\n      Host: \"example.com:65536\"\n",
			wantPattern: `^validate config: target "test": invalid Host header "example\.com:65536"$`,
		},
		{
			name:        "empty_dependency_name",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    depends_on:\n      - \"\"\n",
			wantPattern: `^validate config: target "test": dependency name cannot be empty$`,
		},
		{
			name:        "whitespace_dependency_name",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    depends_on:\n      - \"   \"\n",
			wantPattern: `^validate config: target "test": dependency name cannot be empty$`,
		},
		{
			name:        "duplicate_dependency",
			manifest:    "targets:\n  - name: upstream\n    url: " + server.URL + "\n  - name: test\n    url: " + server.URL + "\n    depends_on:\n      - upstream\n      - upstream\n",
			wantPattern: `^validate config: target "test": duplicate dependency "upstream"$`,
		},
		{
			name:        "self_dependency",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    depends_on:\n      - test\n",
			wantPattern: `^validate config: target "test": cannot depend on itself$`,
		},
		{
			name:        "unknown_dependency",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    depends_on:\n      - missing\n",
			wantPattern: `^validate config: target "test": unknown dependency "missing"$`,
		},
		{
			name:        "two_node_cycle",
			manifest:    "targets:\n  - name: a\n    url: " + server.URL + "\n    depends_on:\n      - b\n  - name: b\n    url: " + server.URL + "\n    depends_on:\n      - a\n",
			wantPattern: `^validate config: dependency cycle: "a" -> "b" -> "a"$`,
		},
		{
			name:        "multi_node_cycle",
			manifest:    "targets:\n  - name: a\n    url: " + server.URL + "\n    depends_on:\n      - b\n  - name: b\n    url: " + server.URL + "\n    depends_on:\n      - c\n  - name: c\n    url: " + server.URL + "\n    depends_on:\n      - a\n",
			wantPattern: `^validate config: dependency cycle: "a" -> "b" -> "c" -> "a"$`,
		},
		{
			name:        "disabled_target_cycle",
			manifest:    "targets:\n  - name: d1\n    url: " + server.URL + "\n    disabled: true\n    depends_on:\n      - d2\n  - name: d2\n    url: " + server.URL + "\n    disabled: true\n    depends_on:\n      - d1\n",
			wantPattern: `^validate config: dependency cycle: "d1" -> "d2" -> "d1"$`,
		},
		{
			name:        "cycle_across_enabled_and_disabled_targets",
			manifest:    "targets:\n  - name: enabled\n    url: " + server.URL + "\n    depends_on:\n      - disabled\n  - name: disabled\n    url: " + server.URL + "\n    disabled: true\n    depends_on:\n      - enabled\n",
			wantPattern: `^validate config: dependency cycle: "enabled" -> "disabled" -> "enabled"$`,
		},
		{
			name:        "enabled_depends_on_disabled",
			manifest:    "targets:\n  - name: upstream\n    url: " + server.URL + "\n    disabled: true\n  - name: test\n    url: " + server.URL + "\n    depends_on:\n      - upstream\n",
			wantPattern: `^validate config: target "test": cannot depend on disabled target "upstream"$`,
		},
		{
			name:        "always_run_without_depends_on",
			manifest:    "targets:\n  - name: cleanup\n    url: " + server.URL + "\n    always_run: true\n",
			wantPattern: `^validate config: target "cleanup": always_run requires depends_on$`,
		},
		{
			name:        "invalid_cel",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    assertions:\n      - status === 200\n",
			wantPattern: `^compile assertions: target "test" failed compiling assertion "status === 200": .*Syntax error`,
		},
		{
			name:        "non_boolean_assertion",
			manifest:    "targets:\n  - name: test\n    url: " + server.URL + "\n    assertions:\n      - status + 1\n",
			wantPattern: `^compile assertions: target "test" assertion "status \+ 1" must return a boolean$`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "targets.yaml")
			if tc.missing {
				path = filepath.Join(dir, "missing.yaml")
			} else if err := os.WriteFile(path, []byte(tc.manifest), 0o644); err != nil {
				t.Fatalf("Setup: write %q: %v", path, err)
			}
			outputPath := filepath.Join(dir, "prober.log")

			runOut, runErr := executeRoot(t, "run", "-c", path, "-o", "summary", "-o", "file", "--file", outputPath)
			lintOut, lintErr := executeRoot(t, "lint", "-c", path)

			if runErr == nil {
				t.Fatal("prober run returned nil error, want validation error")
			}
			if lintErr == nil {
				t.Fatal("prober lint returned nil error, want validation error")
			}
			if matched, err := regexp.MatchString(tc.wantPattern, runErr.Error()); err != nil || !matched {
				t.Errorf("prober run err = %q, want match for %q", runErr.Error(), tc.wantPattern)
			}
			if got, want := lintErr.Error(), runErr.Error(); got != want {
				t.Errorf("prober lint err = %q, want same as run %q", got, want)
			}
			if runOut != "" {
				t.Errorf("prober run stdout = %q, want empty", runOut)
			}
			if lintOut != "" {
				t.Errorf("prober lint stdout = %q, want empty", lintOut)
			}
			if _, err := os.Stat(outputPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("os.Stat(%q) = %v, want os.ErrNotExist", outputPath, err)
			}
		})
	}

	if got := requests.Load(); got != 0 {
		t.Errorf("target server received %d requests, want 0", got)
	}
}

func TestRunCmdDependencyLifecycle(t *testing.T) {
	t.Parallel()

	type xmlSkipped struct {
		Message string `xml:"message,attr"`
	}
	type xmlFailure struct {
		Message string `xml:"message,attr"`
	}
	type xmlTestCase struct {
		Name    string      `xml:"name,attr"`
		Failure *xmlFailure `xml:"failure"`
		Skipped *xmlSkipped `xml:"skipped"`
	}
	type xmlTestSuite struct {
		Tests     int           `xml:"tests,attr"`
		Failures  int           `xml:"failures,attr"`
		Skipped   int           `xml:"skipped,attr"`
		TestCases []xmlTestCase `xml:"testcase"`
	}

	parseStreamedURLs := func(t *testing.T, raw string) []string {
		t.Helper()
		var urls []string
		for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var entry struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("parse JSON log line %q: %v", line, err)
			}
			urls = append(urls, entry.URL)
		}
		return urls
	}

	readJUnit := func(t *testing.T, path string) xmlTestSuite {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("os.ReadFile(%q): %v", path, err)
		}
		var suite xmlTestSuite
		if err := xml.Unmarshal(data, &suite); err != nil {
			t.Fatalf("xml.Unmarshal(%q): %v\ncontent:\n%s", path, err, data)
		}
		return suite
	}

	t.Run("happy_path", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			exists   bool
			updated  bool
			sequence []string
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch r.URL.Path {
			case "/health":
				w.WriteHeader(http.StatusOK)
			case "/items":
				sequence = append(sequence, r.Method)
				switch r.Method {
				case http.MethodPost:
					exists = true
					w.WriteHeader(http.StatusCreated)
				case http.MethodPut:
					if !exists {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					updated = true
					w.WriteHeader(http.StatusOK)
				case http.MethodDelete:
					if !exists || !updated {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					exists = false
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)

		dir := t.TempDir()
		manifestPath := filepath.Join(dir, "targets.yaml")
		manifest := fmt.Sprintf(`targets:
  - name: delete
    url: %s/items
    method: DELETE
    depends_on:
      - create
      - update
    always_run: true
    assertions:
      - status == 204
  - name: update
    url: %s/items
    method: PUT
    depends_on:
      - create
    assertions:
      - status == 200
  - name: create
    url: %s/items
    method: POST
    assertions:
      - status == 201
  - name: health
    url: %s/health
  - name: disabled-check
    url: %s/disabled
    disabled: true
`, server.URL, server.URL, server.URL, server.URL, server.URL)
		if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
			t.Fatalf("Setup: write manifest: %v", err)
		}

		junitPath := filepath.Join(dir, "report.xml")
		logPath := filepath.Join(dir, "prober.log")
		out, err := executeRoot(t, "run", "-c", manifestPath, "--fail-on-target-failure",
			"-o", "summary", "-o", "junit", "--junit", junitPath, "-o", "stdout", "-o", "file", "--file", logPath)
		if err != nil {
			t.Fatalf("prober run returned unexpected error: %v\nstdout:\n%s", err, out)
		}

		if diff := cmp.Diff([]string{http.MethodPost, http.MethodPut, http.MethodDelete}, sequence); diff != "" {
			t.Errorf("lifecycle method sequence mismatch (-want +got):\n%s", diff)
		}
		if exists {
			t.Error("resource still exists after DELETE cleanup, want removed")
		}
		if want := "Summary: total=5 passed=4 failed=0 skipped=1"; !strings.Contains(out, want) {
			t.Errorf("stdout = %q, want substring %q", out, want)
		}

		logData, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("os.ReadFile(%q): %v", logPath, err)
		}
		if got := len(parseStreamedURLs(t, out)); got != 4 {
			t.Errorf("stdout streamed probe count = %d, want 4", got)
		}
		if got := len(parseStreamedURLs(t, string(logData))); got != 4 {
			t.Errorf("file streamed probe count = %d, want 4", got)
		}
		if strings.Contains(string(logData), "/disabled") {
			t.Errorf("file stream unexpectedly contains disabled target: %s", logData)
		}

		suite := readJUnit(t, junitPath)
		if suite.Tests != 5 || suite.Failures != 0 || suite.Skipped != 1 {
			t.Fatalf("JUnit counts (tests, failures, skipped) = (%d, %d, %d), want (5, 0, 1)",
				suite.Tests, suite.Failures, suite.Skipped)
		}
		for _, tc := range suite.TestCases {
			if tc.Name == "disabled-check" {
				if tc.Skipped == nil || tc.Skipped.Message != "target disabled" {
					t.Errorf("disabled-check skipped = %+v, want message %q", tc.Skipped, "target disabled")
				}
			}
		}
	})

	t.Run("create_failure_skips_dependents_and_runs_cleanup", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			sequence []string
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			sequence = append(sequence, r.Method+" "+r.URL.Path)
			mu.Unlock()

			switch r.URL.Path {
			case "/create":
				w.WriteHeader(http.StatusInternalServerError)
			case "/delete":
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected request to skipped target %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(server.Close)

		dir := t.TempDir()
		manifestPath := filepath.Join(dir, "targets.yaml")
		manifest := fmt.Sprintf(`targets:
  - name: disabled-check
    url: %s/disabled
    disabled: true
  - name: create
    url: %s/create
    method: POST
    assertions:
      - status == 201
  - name: update
    url: %s/update
    method: PUT
    depends_on:
      - create
  - name: verify
    url: %s/verify
    method: GET
    depends_on:
      - update
  - name: delete
    url: %s/delete
    method: DELETE
    depends_on:
      - create
      - update
      - verify
    always_run: true
    assertions:
      - status == 204
`, server.URL, server.URL, server.URL, server.URL, server.URL)
		if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
			t.Fatalf("Setup: write manifest: %v", err)
		}

		junitPath := filepath.Join(dir, "report.xml")
		logPath := filepath.Join(dir, "prober.log")
		out, err := executeRoot(t, "run", "-c", manifestPath, "--fail-on-target-failure",
			"-o", "summary", "-o", "junit", "--junit", junitPath, "-o", "stdout", "-o", "file", "--file", logPath)
		if err == nil || !strings.Contains(err.Error(), "1 target(s) failed") {
			t.Fatalf("prober run err = %v, want substring %q", err, "1 target(s) failed")
		}

		if diff := cmp.Diff([]string{"POST /create", "DELETE /delete"}, sequence); diff != "" {
			t.Errorf("request sequence mismatch (-want +got):\n%s", diff)
		}
		if want := "Summary: total=5 passed=1 failed=1 skipped=3"; !strings.Contains(out, want) {
			t.Errorf("stdout = %q, want substring %q", out, want)
		}

		logData, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("os.ReadFile(%q): %v", logPath, err)
		}
		wantStreamed := []string{server.URL + "/create", server.URL + "/delete"}
		if diff := cmp.Diff(wantStreamed, parseStreamedURLs(t, out)); diff != "" {
			t.Errorf("stdout streamed URLs mismatch (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(wantStreamed, parseStreamedURLs(t, string(logData))); diff != "" {
			t.Errorf("file streamed URLs mismatch (-want +got):\n%s", diff)
		}

		suite := readJUnit(t, junitPath)
		if suite.Tests != 5 || suite.Failures != 1 || suite.Skipped != 3 {
			t.Fatalf("JUnit counts (tests, failures, skipped) = (%d, %d, %d), want (5, 1, 3)",
				suite.Tests, suite.Failures, suite.Skipped)
		}
		skipMessages := make(map[string]string)
		for _, tc := range suite.TestCases {
			if tc.Skipped != nil {
				skipMessages[tc.Name] = tc.Skipped.Message
			}
		}
		wantSkipMessages := map[string]string{
			"disabled-check": "target disabled",
			"update":         `dependency "create" failed`,
			"verify":         `dependency "update" skipped`,
		}
		if diff := cmp.Diff(wantSkipMessages, skipMessages); diff != "" {
			t.Errorf("JUnit skip messages mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("update_failure_still_cleans_up_created_resource", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			exists   bool
			sequence []string
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			sequence = append(sequence, r.Method+" "+r.URL.Path)
			switch r.Method {
			case http.MethodPost:
				exists = true
				w.WriteHeader(http.StatusCreated)
			case http.MethodPut:
				w.WriteHeader(http.StatusInternalServerError)
			case http.MethodDelete:
				if !exists {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				exists = false
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(server.Close)

		dir := t.TempDir()
		manifestPath := filepath.Join(dir, "targets.yaml")
		manifest := fmt.Sprintf(`targets:
  - name: create
    url: %s/items
    method: POST
    assertions:
      - status == 201
  - name: update
    url: %s/items
    method: PUT
    depends_on:
      - create
    assertions:
      - status == 200
  - name: verify
    url: %s/verify
    method: GET
    depends_on:
      - update
  - name: delete
    url: %s/items
    method: DELETE
    depends_on:
      - create
      - update
    always_run: true
    assertions:
      - status == 204
`, server.URL, server.URL, server.URL, server.URL)
		if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
			t.Fatalf("Setup: write manifest: %v", err)
		}

		junitPath := filepath.Join(dir, "report.xml")
		logPath := filepath.Join(dir, "prober.log")
		out, err := executeRoot(t, "run", "-c", manifestPath, "--fail-on-target-failure",
			"-o", "summary", "-o", "junit", "--junit", junitPath, "-o", "file", "--file", logPath)
		if err == nil || !strings.Contains(err.Error(), "1 target(s) failed") {
			t.Fatalf("prober run err = %v, want substring %q", err, "1 target(s) failed")
		}
		if exists {
			t.Error("created resource was not cleaned up by always_run DELETE target")
		}
		if diff := cmp.Diff([]string{"POST /items", "PUT /items", "DELETE /items"}, sequence); diff != "" {
			t.Errorf("request sequence mismatch (-want +got):\n%s", diff)
		}
		if want := "Summary: total=4 passed=2 failed=1 skipped=1"; !strings.Contains(out, want) {
			t.Errorf("stdout = %q, want substring %q", out, want)
		}

		logData, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("os.ReadFile(%q): %v", logPath, err)
		}
		if got := len(parseStreamedURLs(t, string(logData))); got != 3 {
			t.Errorf("file streamed probe count = %d, want 3", got)
		}

		suite := readJUnit(t, junitPath)
		if suite.Tests != 4 || suite.Failures != 1 || suite.Skipped != 1 {
			t.Fatalf("JUnit counts (tests, failures, skipped) = (%d, %d, %d), want (4, 1, 1)",
				suite.Tests, suite.Failures, suite.Skipped)
		}
		for _, tc := range suite.TestCases {
			if tc.Name == "verify" {
				if tc.Skipped == nil || tc.Skipped.Message != `dependency "update" failed` {
					t.Errorf("verify skipped = %+v, want message %q", tc.Skipped, `dependency "update" failed`)
				}
			}
		}
	})
}
