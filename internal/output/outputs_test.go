package output

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/lnrdll/prober/internal/prober"
	"github.com/spf13/pflag"
)

func bindTestFlags(t *testing.T, args ...string) *Flags {
	t.Helper()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags := BindFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("Setup: parse flags %v: %v", args, err)
	}
	return flags
}

func TestBindFlagsMetadata(t *testing.T) {
	t.Parallel()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	BindFlags(fs)

	type flagMeta struct {
		Shorthand string
		DefValue  string
		Usage     string
	}

	want := map[string]flagMeta{
		"output": {
			Shorthand: "o",
			DefValue:  "[]",
			Usage:     "Enable an output backend (repeatable): summary, junit, stdout, file, statsd-datadog, statsd-gcp",
		},
		"junit": {
			DefValue: "prober.xml",
			Usage:    "Write a JUnit XML report to a file",
		},
		"file": {
			DefValue: "prober.log",
			Usage:    "Append structured JSON log lines to a file",
		},
		"statsd-datadog": {
			DefValue: "127.0.0.1:8125",
			Usage:    "UDP network address location pointing to local Datadog daemon",
		},
		"statsd-gcp": {
			DefValue: "127.0.0.1:8125",
			Usage:    "UDP network address location pointing to local GCP Ops Agent",
		},
	}

	got := make(map[string]flagMeta, len(want))
	for name := range want {
		flag := fs.Lookup(name)
		if flag == nil {
			t.Errorf("fs.Lookup(%q) = nil, want flag", name)
			continue
		}
		got[name] = flagMeta{
			Shorthand: flag.Shorthand,
			DefValue:  flag.DefValue,
			Usage:     flag.Usage,
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("BindFlags metadata mismatch (-want +got):\n%s", diff)
	}

	for _, absent := range []string{"summary", "stdout"} {
		if flag := fs.Lookup(absent); flag != nil {
			t.Errorf("fs.Lookup(%q) = %+v, want nil", absent, flag)
		}
	}
}

func TestBindFlagsIsolation(t *testing.T) {
	t.Parallel()
	fs1 := pflag.NewFlagSet("first", pflag.ContinueOnError)
	BindFlags(fs1)
	if err := fs1.Parse([]string{"-o", "file", "--file", "first.log"}); err != nil {
		t.Fatalf("Setup: fs1.Parse: %v", err)
	}

	fs2 := pflag.NewFlagSet("second", pflag.ContinueOnError)
	BindFlags(fs2)
	if err := fs2.Parse(nil); err != nil {
		t.Fatalf("Setup: fs2.Parse: %v", err)
	}

	if !fs1.Changed("file") {
		t.Error("fs1.Changed(\"file\") = false, want true")
	}
	if got, want := fs1.Lookup("file").Value.String(), "first.log"; got != want {
		t.Errorf("fs1 --file value = %q, want %q", got, want)
	}
	if fs2.Changed("file") {
		t.Error("fs2.Changed(\"file\") = true, want false")
	}
	if got, want := fs2.Lookup("file").Value.String(), "prober.log"; got != want {
		t.Errorf("fs2 --file value = %q, want %q", got, want)
	}
}

func TestOpenUsesStdoutWhenNothingIsSelected(t *testing.T) {
	t.Parallel()
	buf := new(bytes.Buffer)
	outputs, err := bindTestFlags(t).Open(buf)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200})
	if err := outputs.Finish(prober.Summary{Total: 1, Passed: 1}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &line); err != nil {
		t.Fatalf("json.Unmarshal(%q) returned unexpected error: %v", buf.String(), err)
	}
	if got, want := line["url"], "http://example.com"; got != want {
		t.Errorf("stdout JSON url = %v, want %q", got, want)
	}
	if got, want := line["msg"], "Uptime check passed"; got != want {
		t.Errorf("stdout JSON msg = %v, want %q", got, want)
	}
	if strings.Contains(buf.String(), "Summary:") {
		t.Errorf("stdout output = %q, want no Summary line", buf.String())
	}
}

func TestOpenDefaultsNilWriterToStdout(t *testing.T) {
	t.Parallel()
	var gotWriter io.Writer
	builders := map[string]constructorFunc{
		outputStdout: func(w io.Writer, _ string) (publisher, error) {
			gotWriter = w
			return &fakeAdapter{}, nil
		},
	}

	outputs, err := bindTestFlags(t).openWith(nil, builders)
	if err != nil {
		t.Fatalf("openWith(nil) returned unexpected error: %v", err)
	}
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}
	if gotWriter != os.Stdout {
		t.Errorf("openWith(nil) writer = %v, want os.Stdout", gotWriter)
	}
}

func TestOpenDeduplicatesSingleSelection(t *testing.T) {
	t.Parallel()
	buf := new(bytes.Buffer)
	outputs, err := bindTestFlags(t, "-o", "stdout", "-o", " stdout ").Open(buf)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 1 {
		t.Errorf("stdout line count = %d, want 1\noutput:\n%s", len(lines), buf.String())
	}
}

func TestOpenDeduplicatesMultipleSelections(t *testing.T) {
	t.Parallel()
	buf := new(bytes.Buffer)
	path := filepath.Join(t.TempDir(), "out.log")
	outputs, err := bindTestFlags(t, "-o", " file ", "-o", "stdout", "-o", "file", "-o", " stdout ", "--file", path).Open(buf)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	stdoutLines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(stdoutLines) != 1 {
		t.Errorf("stdout line count = %d, want 1", len(stdoutLines))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) returned unexpected error: %v", path, err)
	}
	fileLines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(fileLines) != 1 {
		t.Errorf("file line count = %d, want 1", len(fileLines))
	}
}

func TestOpenPreservesSelectionOrderWhenDeduplicating(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantFirst  string
		wantSecond string
	}{
		{
			name:       "summary_before_junit",
			args:       []string{"-o", " summary ", "-o", "junit", "-o", "summary", "-o", " junit "},
			wantFirst:  "summary: publish summary failed: boom",
			wantSecond: "junit: publish summary failed:",
		},
		{
			name:       "junit_before_summary",
			args:       []string{"-o", " junit ", "-o", "summary", "-o", "junit", "-o", " summary "},
			wantFirst:  "junit: publish summary failed:",
			wantSecond: "summary: publish summary failed: boom",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := append(append([]string(nil), tc.args...), "--junit", t.TempDir())
			outputs, err := bindTestFlags(t, args...).Open(failingWriter{})
			if err != nil {
				t.Fatalf("Open(%v) returned unexpected error: %v", args, err)
			}
			err = outputs.Finish(prober.Summary{Duration: time.Second})
			if err == nil {
				t.Fatalf("Finish() returned nil error, want grouped output errors")
			}
			msg := err.Error()
			firstIdx := strings.Index(msg, tc.wantFirst)
			secondIdx := strings.Index(msg, tc.wantSecond)
			if firstIdx < 0 || secondIdx <= firstIdx {
				t.Errorf("Finish() err = %q, want %q before %q", msg, tc.wantFirst, tc.wantSecond)
			}
			if strings.Contains(msg, "failed 2 times") {
				t.Errorf("Finish() err = %q, want deduplicated single failure per output", msg)
			}
		})
	}
}

func TestOutputsWriteStdoutAndSummaryToWriter(t *testing.T) {
	t.Parallel()
	buf := new(bytes.Buffer)
	outputs, err := bindTestFlags(t, "-o", "stdout", "-o", "summary").Open(buf)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	res := prober.Result{URL: "https://bad.example.com", Up: false, Status: 500, Error: "boom"}
	outputs.Publish(res)
	err = outputs.Finish(prober.Summary{
		Total:    1,
		Failed:   1,
		Duration: 1234 * time.Millisecond,
		Results:  []prober.Result{res},
	})
	if err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("output line count = %d, want 3\noutput:\n%s", len(lines), buf.String())
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("json.Unmarshal(%q) returned unexpected error: %v", lines[0], err)
	}
	if got, want := first["msg"], "Uptime check failed"; got != want {
		t.Errorf("line 0 msg = %v, want %q", got, want)
	}
	if got, want := first["error"], "boom"; got != want {
		t.Errorf("line 0 error = %v, want %q", got, want)
	}
	if got, want := lines[1], "Summary: total=1 passed=0 failed=1 skipped=0 duration=1.234s"; got != want {
		t.Errorf("line 1 = %q, want %q", got, want)
	}
	if got, want := lines[2], "FAILED https://bad.example.com status=500 reason=boom"; got != want {
		t.Errorf("line 2 = %q, want %q", got, want)
	}
}

func TestOutputsWriteStdoutAttributes(t *testing.T) {
	t.Parallel()
	buf := new(bytes.Buffer)
	outputs, err := bindTestFlags(t, "-o", "stdout").Open(buf)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200, LatencyMS: 10, Tags: map[string]string{"service": "web"}})
	outputs.Publish(prober.Result{URL: "http://example.com/down", Up: false, Status: 500, LatencyMS: 20, Error: "boom", FailedAssertion: "status == 200"})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("stdout line count = %d, want 2", len(lines))
	}

	ignoreTime := cmpopts.IgnoreMapEntries(func(k string, _ any) bool { return k == "time" })

	var first map[string]any
	if err := json.Unmarshal(lines[0], &first); err != nil {
		t.Fatalf("json.Unmarshal(line 0) returned unexpected error: %v", err)
	}
	wantFirst := map[string]any{
		"msg":        "Uptime check passed",
		"level":      "INFO",
		"url":        "http://example.com",
		"up":         true,
		"status":     float64(200),
		"latency_ms": float64(10),
		"service":    "web",
	}
	if diff := cmp.Diff(wantFirst, first, ignoreTime); diff != "" {
		t.Errorf("passing stdout JSON mismatch (-want +got):\n%s", diff)
	}

	var second map[string]any
	if err := json.Unmarshal(lines[1], &second); err != nil {
		t.Fatalf("json.Unmarshal(line 1) returned unexpected error: %v", err)
	}
	wantSecond := map[string]any{
		"msg":              "Uptime check failed",
		"level":            "ERROR",
		"url":              "http://example.com/down",
		"up":               false,
		"status":           float64(500),
		"latency_ms":       float64(20),
		"error":            "boom",
		"failed_assertion": "status == 200",
	}
	if diff := cmp.Diff(wantSecond, second, ignoreTime); diff != "" {
		t.Errorf("failing stdout JSON mismatch (-want +got):\n%s", diff)
	}
}

func TestOutputsWriteSummaryOmitsPassingTargets(t *testing.T) {
	t.Parallel()
	buf := new(bytes.Buffer)
	outputs, err := bindTestFlags(t, "-o", "summary").Open(buf)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	err = outputs.Finish(prober.Summary{
		Total:    2,
		Passed:   1,
		Failed:   1,
		Duration: 1234 * time.Millisecond,
		Results: []prober.Result{
			{URL: "https://ok.example.com", Up: true, Status: 200},
			{URL: "https://bad.example.com", Up: false, Status: 500, FailedAssertion: "status == 200"},
		},
	})
	if err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}
	got := buf.String()
	want := "Summary: total=2 passed=1 failed=1 skipped=0 duration=1.234s\n" +
		"FAILED https://bad.example.com status=500 reason=status == 200\n"
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("summary output mismatch (-want +got):\n%s", diff)
	}
}

func TestOutputsWriteSummaryPropagatesWriterError(t *testing.T) {
	t.Parallel()
	outputs, err := bindTestFlags(t, "-o", "summary").Open(failingWriter{})
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	err = outputs.Finish(prober.Summary{Duration: time.Second})
	want := "output errors:\n  summary: publish summary failed: boom"
	if err == nil || err.Error() != want {
		t.Errorf("Finish() err = %v, want %q", err, want)
	}
}

func TestOutputsAppendFileLogPassing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "out.log")
	outputs, err := bindTestFlags(t, "-o", "file", "--file", path).Open(nil)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	outputs.Publish(prober.Result{
		URL:       "http://example.com",
		Up:        true,
		Status:    200,
		LatencyMS: 42,
		Tags:      map[string]string{"env": "test"},
		Timestamp: ts,
	})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) returned unexpected error: %v", path, err)
	}
	var got fileLogSchema
	if err := json.Unmarshal(bytes.TrimSpace(data), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) returned unexpected error: %v", data, err)
	}
	want := fileLogSchema{
		Timestamp: "2026-01-02T03:04:05Z",
		URL:       "http://example.com",
		Up:        true,
		Status:    200,
		LatencyMS: 42,
		Tags:      map[string]string{"env": "test"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("file log entry mismatch (-want +got):\n%s", diff)
	}
	var raw map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &raw); err != nil {
		t.Fatalf("json.Unmarshal raw returned unexpected error: %v", err)
	}
	for _, omitted := range []string{"failed_assertion", "error"} {
		if _, exists := raw[omitted]; exists {
			t.Errorf("file log JSON contains key %q, want omitted", omitted)
		}
	}
}

func TestOutputsAppendFileLogFailedAssertion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "out.log")
	outputs, err := bindTestFlags(t, "-o", "file", "--file", path).Open(nil)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	outputs.Publish(prober.Result{
		URL:             "http://example.com",
		Up:              false,
		Status:          500,
		LatencyMS:       42,
		FailedAssertion: "status == 200",
		Timestamp:       ts,
	})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) returned unexpected error: %v", path, err)
	}
	var got map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) returned unexpected error: %v", data, err)
	}
	want := map[string]any{
		"time":             "2026-01-02T03:04:05Z",
		"url":              "http://example.com",
		"up":               false,
		"status":           float64(500),
		"latency_ms":       float64(42),
		"failed_assertion": "status == 200",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("failed assertion file log JSON mismatch (-want +got):\n%s", diff)
	}
}

func TestOutputsWriteJUnitReport(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "report.xml")
	outputs, err := bindTestFlags(t, "-o", "junit", "--junit", path).Open(nil)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	passing := prober.Result{Name: "homepage", URL: "https://example.com", Up: true, Status: 200, LatencyMS: 15, Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Body: "ok"}
	failedAssertion := prober.Result{Name: "api", URL: "https://api.example.com", Up: false, Status: 500, LatencyMS: 35, FailedAssertion: "status == 200", Timestamp: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC), Body: "failure"}
	failedError := prober.Result{Name: "backend", URL: "https://backend.example.com", Up: false, LatencyMS: 50, Error: "connection refused", Timestamp: time.Date(2026, 1, 2, 3, 4, 7, 0, time.UTC)}
	skipped := prober.Result{Name: "disabled-target", URL: "https://disabled.example.com", Timestamp: time.Date(2026, 1, 2, 3, 4, 4, 0, time.UTC)}

	outputs.Publish(passing)
	outputs.Publish(failedAssertion)
	outputs.Publish(failedError)
	err = outputs.Finish(prober.Summary{
		Total:          3,
		Passed:         1,
		Failed:         2,
		Skipped:        1,
		Duration:       1500 * time.Millisecond,
		Results:        []prober.Result{passing, failedAssertion, failedError},
		SkippedResults: []prober.Result{skipped},
	})
	if err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) returned unexpected error: %v", path, err)
	}
	if !strings.HasPrefix(string(data), xml.Header) {
		t.Errorf("JUnit XML does not start with xml.Header %q:\n%s", xml.Header, data)
	}

	var got junitTestSuite
	if err := xml.Unmarshal(data, &got); err != nil {
		t.Fatalf("xml.Unmarshal returned unexpected error: %v", err)
	}
	want := junitTestSuite{
		XMLName:   xml.Name{Local: "testsuite"},
		Name:      "prober",
		Tests:     4,
		Failures:  2,
		Skipped:   1,
		Time:      "1.500",
		Timestamp: "2026-01-02T03:04:04Z",
		TestCases: []junitTestCase{
			{
				Name:      "disabled-target",
				ClassName: "prober",
				Time:      "0.000",
				Skipped:   &junitSkipped{Message: "target disabled"},
			},
			{
				Name:      "homepage",
				ClassName: "prober",
				Time:      "0.015",
				SystemOut: "ok",
			},
			{
				Name:      "api",
				ClassName: "prober",
				Time:      "0.035",
				Failure:   &junitFailure{Message: "status == 200", Type: "assertion", Body: "status == 200"},
				SystemOut: "failure",
			},
			{
				Name:      "backend",
				ClassName: "prober",
				Time:      "0.050",
				Failure:   &junitFailure{Message: "connection refused", Type: "error", Body: "connection refused"},
			},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("JUnit report mismatch (-want +got):\n%s", diff)
	}
}

func TestOutputsWriteJUnitSkipReasons(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "report.xml")
	outputs, err := bindTestFlags(t, "-o", "junit", "--junit", path).Open(nil)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	err = outputs.Finish(prober.Summary{
		Total:    4,
		Skipped:  4,
		Duration: 250 * time.Millisecond,
		SkippedResults: []prober.Result{
			{Name: "disabled-explicit", URL: "https://a.example.com", SkipReason: "target disabled", Timestamp: ts},
			{Name: "dep-failed", URL: "https://b.example.com", SkipReason: `dependency "create" failed`, Timestamp: ts},
			{Name: "dep-skipped", URL: "https://c.example.com", SkipReason: `dependency "update" skipped`, Timestamp: ts},
			{Name: "empty-reason", URL: "https://d.example.com", Timestamp: ts},
		},
	})
	if err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) returned unexpected error: %v", path, err)
	}

	var got junitTestSuite
	if err := xml.Unmarshal(data, &got); err != nil {
		t.Fatalf("xml.Unmarshal returned unexpected error: %v", err)
	}

	want := []junitTestCase{
		{Name: "disabled-explicit", ClassName: "prober", Time: "0.000", Skipped: &junitSkipped{Message: "target disabled"}},
		{Name: "dep-failed", ClassName: "prober", Time: "0.000", Skipped: &junitSkipped{Message: `dependency "create" failed`}},
		{Name: "dep-skipped", ClassName: "prober", Time: "0.000", Skipped: &junitSkipped{Message: `dependency "update" skipped`}},
		{Name: "empty-reason", ClassName: "prober", Time: "0.000", Skipped: &junitSkipped{Message: "target disabled"}},
	}
	if diff := cmp.Diff(want, got.TestCases); diff != "" {
		t.Errorf("JUnit skipped testcases mismatch (-want +got):\n%s", diff)
	}
}

func TestOutputsReportJUnitWriteFailureOnce(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(t *testing.T) string
	}{
		{
			name: "parent_is_regular_file",
			setup: func(t *testing.T) string {
				t.Helper()
				parent := filepath.Join(t.TempDir(), "regular-file")
				if err := os.WriteFile(parent, []byte("x"), 0o644); err != nil {
					t.Fatalf("Setup: write %q: %v", parent, err)
				}
				return filepath.Join(parent, "report.xml")
			},
		},
		{
			name: "path_is_directory",
			setup: func(t *testing.T) string {
				t.Helper()
				return t.TempDir()
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reportPath := tc.setup(t)
			outputs, err := bindTestFlags(t, "-o", "junit", "--junit", reportPath).Open(nil)
			if err != nil {
				t.Fatalf("Open() returned unexpected error: %v", err)
			}

			err = outputs.Finish(prober.Summary{Duration: time.Second})
			if err == nil {
				t.Fatal("Finish() returned nil error, want write error")
			}
			wantPrefix := "output errors:\n  junit: publish summary failed: "
			if !strings.HasPrefix(err.Error(), wantPrefix) {
				t.Errorf("Finish() err = %q, want prefix %q", err.Error(), wantPrefix)
			}
			if strings.Contains(err.Error(), "close failed") {
				t.Errorf("Finish() err = %q, want no duplicate close error", err.Error())
			}
		})
	}
}

func TestOutputsSendStatsDDatadogUp(t *testing.T) {
	t.Parallel()
	conn, addr := listenUDP(t)
	outputs, err := bindTestFlags(t, "-o", "statsd-datadog", "--statsd-datadog", addr).Open(nil)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	outputs.Publish(prober.Result{
		URL:         "https://example.com",
		Up:          true,
		Status:      200,
		LatencyMS:   42,
		SSLDaysLeft: 30,
		Tags:        map[string]string{"environment": "prod", "team": "web"},
	})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	raw := readDatagrams(t, conn,
		"custom_monitoring.uptime_prober.status:1|g",
		"custom_monitoring.uptime_prober.latency_ms:42|g",
		"custom_monitoring.uptime_prober.ssl_days_left:30|g",
	)
	got := parseStatsDMetrics(t, raw)
	wantTags := []string{"url:https://example.com", "environment:prod", "team:web"}
	want := map[string]parsedStatsDMetric{
		"custom_monitoring.uptime_prober.status":        {Value: "1|g", Tags: wantTags},
		"custom_monitoring.uptime_prober.latency_ms":    {Value: "42|g", Tags: wantTags},
		"custom_monitoring.uptime_prober.ssl_days_left": {Value: "30|g", Tags: wantTags},
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
		t.Errorf("Datadog StatsD metrics mismatch (-want +got):\n%s\nraw:\n%s", diff, raw)
	}
}

func TestOutputsSendStatsDDatadogDown(t *testing.T) {
	t.Parallel()
	conn, addr := listenUDP(t)
	outputs, err := bindTestFlags(t, "-o", "statsd-datadog", "--statsd-datadog", addr).Open(nil)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	outputs.Publish(prober.Result{
		URL:         "https://down.example.com",
		Up:          false,
		Status:      503,
		LatencyMS:   15,
		SSLDaysLeft: 0,
	})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	raw := readDatagrams(t, conn,
		"custom_monitoring.uptime_prober.status:0|g",
		"custom_monitoring.uptime_prober.latency_ms:15|g",
	)
	got := parseStatsDMetrics(t, raw)
	wantTags := []string{"url:https://down.example.com"}
	want := map[string]parsedStatsDMetric{
		"custom_monitoring.uptime_prober.status":     {Value: "0|g", Tags: wantTags},
		"custom_monitoring.uptime_prober.latency_ms": {Value: "15|g", Tags: wantTags},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Datadog down StatsD metrics mismatch (-want +got):\n%s\nraw:\n%s", diff, raw)
	}
}

func TestOutputsSendStatsDGCPWithEnvAndTeam(t *testing.T) {
	t.Parallel()
	conn, addr := listenUDP(t)
	outputs, err := bindTestFlags(t, "-o", "statsd-gcp", "--statsd-gcp", addr).Open(nil)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}

	outputs.Publish(prober.Result{
		URL:         "https://example.com",
		Up:          true,
		Status:      200,
		LatencyMS:   42,
		SSLDaysLeft: 30,
		Tags:        map[string]string{"environment": "prod", "team": "web", "region": "us"},
	})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	raw := readDatagrams(t, conn,
		"uptime_prober.status.env_prod.team_web:1|g",
		"uptime_prober.latency_ms.env_prod.team_web:42|g",
	)
	got := parseStatsDMetrics(t, raw)
	wantTags := []string{"url:https://example.com"}
	want := map[string]parsedStatsDMetric{
		"uptime_prober.status.env_prod.team_web":     {Value: "1|g", Tags: wantTags},
		"uptime_prober.latency_ms.env_prod.team_web": {Value: "42|g", Tags: wantTags},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("GCP StatsD metrics mismatch (-want +got):\n%s\nraw:\n%s", diff, raw)
	}
}

func TestOutputsSendStatsDGCPUnsuffixed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		tags map[string]string
	}{
		{name: "no_tags", tags: nil},
		{name: "only_environment", tags: map[string]string{"environment": "prod"}},
		{name: "only_team", tags: map[string]string{"team": "web"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn, addr := listenUDP(t)
			outputs, err := bindTestFlags(t, "-o", "statsd-gcp", "--statsd-gcp", addr).Open(nil)
			if err != nil {
				t.Fatalf("Open() returned unexpected error: %v", err)
			}

			outputs.Publish(prober.Result{
				URL:       "https://down.example.com",
				Up:        false,
				Status:    500,
				LatencyMS: 18,
				Tags:      tc.tags,
			})
			if err := outputs.Finish(prober.Summary{}); err != nil {
				t.Fatalf("Finish() returned unexpected error: %v", err)
			}

			raw := readDatagrams(t, conn,
				"uptime_prober.status:0|g",
				"uptime_prober.latency_ms:18|g",
			)
			got := parseStatsDMetrics(t, raw)
			wantTags := []string{"url:https://down.example.com"}
			want := map[string]parsedStatsDMetric{
				"uptime_prober.status":     {Value: "0|g", Tags: wantTags},
				"uptime_prober.latency_ms": {Value: "18|g", Tags: wantTags},
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("GCP unsuffixed StatsD metrics (%v) mismatch (-want +got):\n%s\nraw:\n%s", tc.tags, diff, raw)
			}
		})
	}
}

func TestOutputsReportStatsDBackgroundSendFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		output string
	}{
		{name: "statsd_datadog", output: outputStatsDDatadog},
		{name: "statsd_gcp", output: outputStatsDGCP},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Nothing listens on this socket, so every background write fails.
			addr := "unix://" + filepath.Join(t.TempDir(), "missing.sock")
			outputs, err := bindTestFlags(t, "-o", tc.output, "--"+tc.output, addr).Open(nil)
			if err != nil {
				t.Fatalf("Open(%s) returned unexpected error: %v", tc.output, err)
			}

			outputs.Publish(prober.Result{URL: "https://example.com", Up: true})
			err = outputs.Finish(prober.Summary{})
			if err == nil {
				t.Fatalf("Finish(%s) returned nil error, want send error", tc.output)
			}
			for _, want := range []string{tc.output, "missing.sock"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Finish(%s) err = %q, want substring %q", tc.output, err.Error(), want)
				}
			}
		})
	}
}

func TestOpenAppliesDefaults(t *testing.T) {
	// Serial: t.Chdir mutates process working directory.
	t.Chdir(t.TempDir())

	outputs, err := bindTestFlags(t, "-o", "file", "-o", "junit").Open(nil)
	if err != nil {
		t.Fatalf("Open() returned unexpected error: %v", err)
	}
	outputs.Publish(prober.Result{URL: "http://example.com", Up: true})
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	for _, wantFile := range []string{"prober.log", "prober.xml"} {
		if _, err := os.Stat(wantFile); err != nil {
			t.Errorf("os.Stat(%q) returned unexpected error: %v", wantFile, err)
		}
	}
}

func TestOpenAppliesStatsDDefaults(t *testing.T) {
	t.Parallel()
	var got []string
	builders := map[string]constructorFunc{
		outputStatsDDatadog: func(_ io.Writer, addr string) (publisher, error) {
			got = append(got, addr)
			return &fakeAdapter{}, nil
		},
		outputStatsDGCP: func(_ io.Writer, addr string) (publisher, error) {
			got = append(got, addr)
			return &fakeAdapter{}, nil
		},
	}

	outputs, err := bindTestFlags(t, "-o", "statsd-datadog", "-o", "statsd-gcp").openWith(nil, builders)
	if err != nil {
		t.Fatalf("openWith() returned unexpected error: %v", err)
	}
	if err := outputs.Finish(prober.Summary{}); err != nil {
		t.Fatalf("Finish() returned unexpected error: %v", err)
	}

	want := []string{"127.0.0.1:8125", "127.0.0.1:8125"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("StatsD default addresses mismatch (-want +got):\n%s", diff)
	}
}

func TestOpenRejectsBadSelections(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "unknown_output",
			args:    []string{"-o", "unknown"},
			wantErr: `invalid output "unknown" (allowed: summary, junit, stdout, file, statsd-datadog, statsd-gcp)`,
		},
		{
			name:    "unknown_output_before_setting",
			args:    []string{"-o", "unknown", "--file", "out.log"},
			wantErr: `invalid output "unknown" (allowed: summary, junit, stdout, file, statsd-datadog, statsd-gcp)`,
		},
		{
			name:    "setting_for_unselected_output",
			args:    []string{"-o", "stdout", "--file", "out.log"},
			wantErr: "--file requires -o file",
		},
		{
			name:    "setting_without_selection",
			args:    []string{"--statsd-datadog", "127.0.0.1:8125"},
			wantErr: "--statsd-datadog requires -o statsd-datadog",
		},
		{
			name:    "multiple_unselected_catalog_order",
			args:    []string{"-o", "stdout", "--file", "out.log", "--junit", "report.xml"},
			wantErr: "--junit requires -o junit",
		},
		{
			name:    "empty_setting_for_selected",
			args:    []string{"-o", "junit", "--junit", ""},
			wantErr: "--junit is required when -o junit is set",
		},
		{
			name:    "unselected_before_empty_in_catalog_order",
			args:    []string{"-o", "file", "--file", "", "--junit", "report.xml"},
			wantErr: "--junit requires -o junit",
		},
		{
			name:    "empty_before_unselected_in_catalog_order",
			args:    []string{"-o", "junit", "--junit", "", "--file", "out.log"},
			wantErr: "--junit is required when -o junit is set",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outputs, err := bindTestFlags(t, tc.args...).Open(nil)
			if outputs != nil {
				t.Errorf("Open(%v) outputs = %v, want nil", tc.args, outputs)
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("Open(%v) err = %v, want %q", tc.args, err, tc.wantErr)
			}
		})
	}
}

func TestOpenReportsInitErrorForUnwritablePath(t *testing.T) {
	t.Parallel()
	parent := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(parent, []byte("x"), 0o644); err != nil {
		t.Fatalf("Setup: write %q: %v", parent, err)
	}

	outputs, err := bindTestFlags(t, "-o", "file", "--file", filepath.Join(parent, "out.log")).Open(nil)
	if outputs != nil {
		t.Errorf("Open() outputs = %v, want nil", outputs)
	}
	if err == nil {
		t.Fatal("Open() returned nil error, want init error")
	}
	if wantPrefix := "output errors:\n  file: init failed: "; !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Errorf("Open() err = %q, want prefix %q", err.Error(), wantPrefix)
	}
	if !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("Open() err = %q, want substring %q", err.Error(), "not a directory")
	}
}

// fakeAdapter fails on demand. Each error func gets the call number, from 1.
type fakeAdapter struct {
	publishErr func(n int) error
	summaryErr error
	closeErr   error

	received []prober.Result
	closed   bool
}

func (f *fakeAdapter) Publish(res prober.Result) error {
	f.received = append(f.received, res)
	if f.publishErr != nil {
		return f.publishErr(len(f.received))
	}
	return nil
}

func (f *fakeAdapter) PublishSummary(prober.Summary) error { return f.summaryErr }

func (f *fakeAdapter) Close() error {
	f.closed = true
	return f.closeErr
}

// fakeBuilders builds a constructor map from fakes. A nil fake fails to start
// with startErr.
func fakeBuilders(fakes map[string]*fakeAdapter, startErr error) map[string]constructorFunc {
	builders := make(map[string]constructorFunc, len(fakes))
	for name, fake := range fakes {
		builders[name] = func(io.Writer, string) (publisher, error) {
			if fake == nil {
				return nil, startErr
			}
			return fake, nil
		}
	}
	return builders
}

func TestOpenClosesStartedOutputsWhenOneFailsToStart(t *testing.T) {
	t.Parallel()
	file := &fakeAdapter{closeErr: errors.New("flush prober.log: input/output error")}
	stdout := &fakeAdapter{}
	builders := fakeBuilders(map[string]*fakeAdapter{outputFile: file, outputStdout: stdout, outputSummary: nil}, errors.New("bad writer"))

	outputs, err := bindTestFlags(t, "-o", "stdout", "-o", "file", "-o", "summary").openWith(nil, builders)
	if outputs != nil {
		t.Errorf("openWith() outputs = %v, want nil", outputs)
	}
	want := "output errors:\n" +
		"  file: close failed: flush prober.log: input/output error\n" +
		"  summary: init failed: bad writer"
	if err == nil || err.Error() != want {
		t.Errorf("openWith() err = %v, want %q", err, want)
	}
	if !stdout.closed {
		t.Error("stdout.closed = false, want true")
	}
	if !file.closed {
		t.Error("file.closed = false, want true")
	}
}

func TestOutputsKeepPublishingWhenOneOutputFails(t *testing.T) {
	t.Parallel()
	file := &fakeAdapter{publishErr: func(int) error { return errors.New("write prober.log: no space left on device") }}
	stdout := &fakeAdapter{}
	builders := fakeBuilders(map[string]*fakeAdapter{outputFile: file, outputStdout: stdout}, nil)

	outputs, err := bindTestFlags(t, "-o", "file", "-o", "stdout").openWith(nil, builders)
	if err != nil {
		t.Fatalf("openWith() returned unexpected error: %v", err)
	}
	for _, rawURL := range []string{"https://a.example.com", "https://b.example.com", "https://c.example.com"} {
		outputs.Publish(prober.Result{URL: rawURL})
	}
	err = outputs.Finish(prober.Summary{})

	want := "output errors:\n  file: publish failed 3 times: write prober.log: no space left on device"
	if err == nil || err.Error() != want {
		t.Errorf("Finish() err = %v, want %q", err, want)
	}
	if got := len(stdout.received); got != 3 {
		t.Errorf("len(stdout.received) = %d, want 3", got)
	}
	if !file.closed {
		t.Error("file.closed = false, want true")
	}
	if !stdout.closed {
		t.Error("stdout.closed = false, want true")
	}
}

func TestOutputsReportFirstMessageOfRepeatedFailures(t *testing.T) {
	t.Parallel()
	statsd := &fakeAdapter{publishErr: func(n int) error {
		return errors.New("send " + string(rune('0'+n)) + ": connection refused")
	}}
	builders := fakeBuilders(map[string]*fakeAdapter{outputStatsDDatadog: statsd}, nil)

	outputs, err := bindTestFlags(t, "-o", "statsd-datadog").openWith(nil, builders)
	if err != nil {
		t.Fatalf("openWith() returned unexpected error: %v", err)
	}
	outputs.Publish(prober.Result{})
	outputs.Publish(prober.Result{})

	err = outputs.Finish(prober.Summary{})
	want := "output errors:\n  statsd-datadog: publish failed 2 times: send 1: connection refused"
	if err == nil || err.Error() != want {
		t.Errorf("Finish() err = %v, want %q", err, want)
	}
}

func TestOutputsReportSummaryFailureAndStillClose(t *testing.T) {
	t.Parallel()
	junit := &fakeAdapter{summaryErr: errors.New("write prober.xml: permission denied")}
	summary := &fakeAdapter{}
	builders := fakeBuilders(map[string]*fakeAdapter{outputJUnit: junit, outputSummary: summary}, nil)

	outputs, err := bindTestFlags(t, "-o", "junit", "-o", "summary").openWith(nil, builders)
	if err != nil {
		t.Fatalf("openWith() returned unexpected error: %v", err)
	}

	err = outputs.Finish(prober.Summary{})
	want := "output errors:\n  junit: publish summary failed: write prober.xml: permission denied"
	if err == nil || err.Error() != want {
		t.Errorf("Finish() err = %v, want %q", err, want)
	}
	if !junit.closed {
		t.Error("junit.closed = false, want true")
	}
	if !summary.closed {
		t.Error("summary.closed = false, want true")
	}
}

func TestOutputsCloseEveryOutputAfterACloseFails(t *testing.T) {
	t.Parallel()
	file := &fakeAdapter{closeErr: errors.New("close prober.log: bad file descriptor")}
	gcp := &fakeAdapter{closeErr: errors.New("statsd client already closed")}
	stdout := &fakeAdapter{publishErr: func(int) error { return errors.New("broken pipe") }}
	builders := fakeBuilders(map[string]*fakeAdapter{outputFile: file, outputStatsDGCP: gcp, outputStdout: stdout}, nil)

	outputs, err := bindTestFlags(t, "-o", "file", "-o", "statsd-gcp", "-o", "stdout").openWith(nil, builders)
	if err != nil {
		t.Fatalf("openWith() returned unexpected error: %v", err)
	}
	outputs.Publish(prober.Result{})

	err = outputs.Finish(prober.Summary{})
	want := "output errors:\n" +
		"  file: close failed: close prober.log: bad file descriptor\n" +
		"  statsd-gcp: close failed: statsd client already closed\n" +
		"  stdout: publish failed: broken pipe"
	if err == nil || err.Error() != want {
		t.Errorf("Finish() err = %v, want %q", err, want)
	}
	if !file.closed {
		t.Error("file.closed = false, want true")
	}
	if !gcp.closed {
		t.Error("gcp.closed = false, want true")
	}
	if !stdout.closed {
		t.Error("stdout.closed = false, want true")
	}
}

type parsedStatsDMetric struct {
	Value string
	Tags  []string
}

func parseStatsDMetrics(t *testing.T, raw string) map[string]parsedStatsDMetric {
	t.Helper()
	metrics := make(map[string]parsedStatsDMetric)
	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		head, tagPart, hasTags := strings.Cut(line, "|#")
		name, valAndType, ok := strings.Cut(head, ":")
		if !ok {
			t.Fatalf("Setup: malformed statsd line: %q", line)
		}
		var tags []string
		if hasTags && tagPart != "" {
			tags = strings.Split(tagPart, ",")
		}
		metrics[name] = parsedStatsDMetric{Value: valAndType, Tags: tags}
	}
	return metrics
}

func listenUDP(t *testing.T) (net.PacketConn, string) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Setup: listen UDP: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() }) // test socket teardown
	return conn, conn.LocalAddr().String()
}

func readDatagrams(t *testing.T, conn net.PacketConn, want ...string) string {
	t.Helper()
	var got bytes.Buffer
	buf := make([]byte, 65535)
	deadline := time.Now().Add(2 * time.Second)
	for len(want) > 0 && !containsAll(got.String(), want) {
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatalf("Setup: set UDP read deadline: %v", err)
		}
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return got.String()
			}
			t.Fatalf("Setup: read UDP datagram: %v", err)
		}
		got.Write(buf[:n])
		got.WriteByte('\n')
	}

	// Drain any remaining queued packets with an immediate read deadline.
	for {
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Millisecond)); err != nil {
			t.Fatalf("Setup: set UDP drain deadline: %v", err)
		}
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return got.String()
			}
			t.Fatalf("Setup: drain UDP datagram: %v", err)
		}
		got.Write(buf[:n])
		got.WriteByte('\n')
	}
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("boom") }
