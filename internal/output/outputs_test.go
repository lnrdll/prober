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

	"github.com/lnrdll/prober/internal/prober"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bindTestFlags(t *testing.T, args ...string) *Flags {
	t.Helper()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags := BindFlags(fs)
	require.NoError(t, fs.Parse(args))
	return flags
}

func TestBindFlags(t *testing.T) {
	t.Parallel()

	t.Run("registers output selection and configurable setting flags with expected metadata", func(t *testing.T) {
		t.Parallel()
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		BindFlags(fs)

		outputFlag := fs.Lookup("output")
		require.NotNil(t, outputFlag)
		assert.Equal(t, "o", outputFlag.Shorthand)
		assert.Equal(t, "Enable an output backend (repeatable): summary, junit, stdout, file, statsd-datadog, statsd-gcp", outputFlag.Usage)

		expected := []struct {
			name        string
			defValue    string
			description string
		}{
			{
				name:        "junit",
				defValue:    "prober.xml",
				description: "Write a JUnit XML report to a file",
			},
			{
				name:        "file",
				defValue:    "prober.log",
				description: "Append structured JSON log lines to a file",
			},
			{
				name:        "statsd-datadog",
				defValue:    "127.0.0.1:8125",
				description: "UDP network address location pointing to local Datadog daemon",
			},
			{
				name:        "statsd-gcp",
				defValue:    "127.0.0.1:8125",
				description: "UDP network address location pointing to local GCP Ops Agent",
			},
		}
		for _, tc := range expected {
			flag := fs.Lookup(tc.name)
			require.NotNil(t, flag, "missing flag --%s", tc.name)
			assert.Equal(t, tc.defValue, flag.DefValue)
			assert.Equal(t, tc.description, flag.Usage)
		}

		assert.Nil(t, fs.Lookup("summary"))
		assert.Nil(t, fs.Lookup("stdout"))
	})

	t.Run("isolates bound flag values across flag sets", func(t *testing.T) {
		t.Parallel()
		fs1 := pflag.NewFlagSet("first", pflag.ContinueOnError)
		BindFlags(fs1)
		require.NoError(t, fs1.Parse([]string{"-o", "file", "--file", "first.log"}))

		fs2 := pflag.NewFlagSet("second", pflag.ContinueOnError)
		BindFlags(fs2)
		require.NoError(t, fs2.Parse(nil))

		assert.True(t, fs1.Changed("file"))
		assert.Equal(t, "first.log", fs1.Lookup("file").Value.String())
		assert.False(t, fs2.Changed("file"))
		assert.Equal(t, "prober.log", fs2.Lookup("file").Value.String())
	})
}

func TestOpenUsesStdoutWhenNothingIsSelected(t *testing.T) {
	t.Parallel()

	t.Run("writes stdout json when no output flag is set", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		outputs, err := bindTestFlags(t).Open(&buf)
		require.NoError(t, err)

		outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200})
		require.NoError(t, outputs.Finish(prober.Summary{Total: 1, Passed: 1}))

		var line map[string]any
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &line))
		assert.Equal(t, "http://example.com", line["url"])
		assert.Equal(t, "Uptime check passed", line["msg"])
		assert.NotContains(t, buf.String(), "Summary:")
	})

	t.Run("defaults nil writer to os.Stdout", func(t *testing.T) {
		t.Parallel()
		var gotWriter io.Writer
		builders := map[string]constructorFunc{
			outputStdout: func(w io.Writer, _ string) (publisher, error) {
				gotWriter = w
				return &fakeAdapter{}, nil
			},
		}

		outputs, err := bindTestFlags(t).openWith(nil, builders)
		require.NoError(t, err)
		require.NoError(t, outputs.Finish(prober.Summary{}))
		assert.Equal(t, os.Stdout, gotWriter)
	})
}

func TestOpenDeduplicatesSelections(t *testing.T) {
	t.Parallel()

	t.Run("deduplicates single output with surrounding whitespace", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		outputs, err := bindTestFlags(t, "-o", "stdout", "-o", " stdout ").Open(&buf)
		require.NoError(t, err)

		outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200})
		require.NoError(t, outputs.Finish(prober.Summary{}))

		assert.Len(t, bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")), 1)
	})

	t.Run("deduplicates multiple outputs with surrounding whitespace", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		path := filepath.Join(t.TempDir(), "out.log")
		outputs, err := bindTestFlags(t, "-o", " file ", "-o", "stdout", "-o", "file", "-o", " stdout ", "--file", path).Open(&buf)
		require.NoError(t, err)

		outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200})
		require.NoError(t, outputs.Finish(prober.Summary{}))

		assert.Len(t, bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")), 1)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Len(t, bytes.Split(bytes.TrimSpace(data), []byte("\n")), 1)
	})

	t.Run("preserves selection order when deduplicating multiple outputs", func(t *testing.T) {
		t.Parallel()
		junitDir := t.TempDir()

		outputs, err := bindTestFlags(t, "-o", " summary ", "-o", "junit", "-o", "summary", "-o", " junit ", "--junit", junitDir).Open(failingWriter{})
		require.NoError(t, err)
		err = outputs.Finish(prober.Summary{Duration: time.Second})
		require.Error(t, err)
		summaryIdx := strings.Index(err.Error(), "summary: publish summary failed: boom")
		junitIdx := strings.Index(err.Error(), "junit: publish summary failed:")
		assert.Greater(t, summaryIdx, -1, err.Error())
		assert.Greater(t, junitIdx, summaryIdx, err.Error())
		assert.NotContains(t, err.Error(), "failed 2 times")

		outputs, err = bindTestFlags(t, "-o", " junit ", "-o", "summary", "-o", "junit", "-o", " summary ", "--junit", junitDir).Open(failingWriter{})
		require.NoError(t, err)
		err = outputs.Finish(prober.Summary{Duration: time.Second})
		require.Error(t, err)
		summaryIdx = strings.Index(err.Error(), "summary: publish summary failed: boom")
		junitIdx = strings.Index(err.Error(), "junit: publish summary failed:")
		assert.Greater(t, junitIdx, -1, err.Error())
		assert.Greater(t, summaryIdx, junitIdx, err.Error())
		assert.NotContains(t, err.Error(), "failed 2 times")
	})
}

func TestOutputsWriteStdoutAndSummaryToWriter(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	outputs, err := bindTestFlags(t, "-o", "stdout", "-o", "summary").Open(&buf)
	require.NoError(t, err)

	outputs.Publish(prober.Result{URL: "https://bad.example.com", Up: false, Status: 500, Error: "boom"})
	err = outputs.Finish(prober.Summary{
		Total:    1,
		Failed:   1,
		Duration: 1234 * time.Millisecond,
		Results:  []prober.Result{{URL: "https://bad.example.com", Up: false, Status: 500, Error: "boom"}},
	})
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 3)
	var first map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	assert.Equal(t, "Uptime check failed", first["msg"])
	assert.Equal(t, "boom", first["error"])
	assert.Equal(t, "Summary: total=1 passed=0 failed=1 skipped=0 duration=1.234s", lines[1])
	assert.Equal(t, "FAILED https://bad.example.com status=500 reason=boom", lines[2])
}

func TestOutputsWriteStdoutAttributes(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	outputs, err := bindTestFlags(t, "-o", "stdout").Open(&buf)
	require.NoError(t, err)

	outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200, LatencyMS: 10, Tags: map[string]string{"service": "web"}})
	outputs.Publish(prober.Result{URL: "http://example.com/down", Up: false, Status: 500, LatencyMS: 20, Error: "boom", FailedAssertion: "status == 200"})
	require.NoError(t, outputs.Finish(prober.Summary{}))

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	require.Len(t, lines, 2)

	var first map[string]any
	var second map[string]any
	require.NoError(t, json.Unmarshal(lines[0], &first))
	require.NoError(t, json.Unmarshal(lines[1], &second))

	assert.Equal(t, "Uptime check passed", first["msg"])
	assert.Equal(t, "INFO", first["level"])
	assert.Equal(t, "http://example.com", first["url"])
	assert.Equal(t, true, first["up"])
	assert.Equal(t, float64(200), first["status"])
	assert.Equal(t, float64(10), first["latency_ms"])
	assert.Equal(t, "web", first["service"])
	assert.NotContains(t, first, "error")
	assert.NotContains(t, first, "failed_assertion")

	assert.Equal(t, "Uptime check failed", second["msg"])
	assert.Equal(t, "ERROR", second["level"])
	assert.Equal(t, "http://example.com/down", second["url"])
	assert.Equal(t, false, second["up"])
	assert.Equal(t, float64(500), second["status"])
	assert.Equal(t, float64(20), second["latency_ms"])
	assert.Equal(t, "boom", second["error"])
	assert.Equal(t, "status == 200", second["failed_assertion"])
}

func TestOutputsWriteSummary(t *testing.T) {
	t.Parallel()

	t.Run("omits passing targets from failed lines", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		outputs, err := bindTestFlags(t, "-o", "summary").Open(&buf)
		require.NoError(t, err)

		err = outputs.Finish(prober.Summary{
			Total:    2,
			Passed:   1,
			Failed:   1,
			Skipped:  0,
			Duration: 1234 * time.Millisecond,
			Results: []prober.Result{
				{URL: "https://ok.example.com", Up: true, Status: 200},
				{URL: "https://bad.example.com", Up: false, Status: 500, FailedAssertion: "status == 200"},
			},
		})
		require.NoError(t, err)
		assert.Contains(t, buf.String(), "Summary: total=2 passed=1 failed=1 skipped=0 duration=1.234s")
		assert.Contains(t, buf.String(), "FAILED https://bad.example.com status=500 reason=status == 200")
		assert.NotContains(t, buf.String(), "ok.example.com")
	})

	t.Run("propagates writer errors", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "-o", "summary").Open(failingWriter{})
		require.NoError(t, err)

		err = outputs.Finish(prober.Summary{Duration: time.Second})
		assert.EqualError(t, err, "output errors:\n  summary: publish summary failed: boom")
	})
}

func TestOutputsAppendFileLog(t *testing.T) {
	t.Parallel()

	t.Run("writes passing result without failed_assertion or error keys", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "out.log")
		outputs, err := bindTestFlags(t, "-o", "file", "--file", path).Open(nil)
		require.NoError(t, err)

		ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		outputs.Publish(prober.Result{URL: "http://example.com", Up: true, Status: 200, LatencyMS: 42, Tags: map[string]string{"env": "test"}, Timestamp: ts})
		require.NoError(t, outputs.Finish(prober.Summary{}))

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var got fileLogSchema
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(data), &got))
		assert.Equal(t, fileLogSchema{
			Timestamp: "2026-01-02T03:04:05Z",
			URL:       "http://example.com",
			Up:        true,
			Status:    200,
			LatencyMS: 42,
			Tags:      map[string]string{"env": "test"},
		}, got)
		assert.NotContains(t, string(data), `"failed_assertion"`)
		assert.NotContains(t, string(data), `"error"`)
	})

	t.Run("records failed assertion without error key", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "out.log")
		outputs, err := bindTestFlags(t, "-o", "file", "--file", path).Open(nil)
		require.NoError(t, err)

		ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		outputs.Publish(prober.Result{
			URL:             "http://example.com",
			Up:              false,
			Status:          500,
			LatencyMS:       42,
			FailedAssertion: "status == 200",
			Timestamp:       ts,
		})
		require.NoError(t, outputs.Finish(prober.Summary{}))

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var got map[string]any
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(data), &got))
		assert.Equal(t, false, got["up"])
		assert.Equal(t, "status == 200", got["failed_assertion"])
		assert.NotContains(t, got, "error")
	})
}

func TestOutputsWriteJUnitReport(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "report.xml")
	outputs, err := bindTestFlags(t, "-o", "junit", "--junit", path).Open(nil)
	require.NoError(t, err)

	passing := prober.Result{Name: "homepage", URL: "https://example.com", Up: true, Status: 200, LatencyMS: 15, Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Body: "ok"}
	failedAssertion := prober.Result{Name: "api", URL: "https://api.example.com", Up: false, Status: 500, LatencyMS: 35, FailedAssertion: "status == 200", Timestamp: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC), Body: "failure"}
	failedError := prober.Result{Name: "backend", URL: "https://backend.example.com", Up: false, Status: 0, LatencyMS: 50, Error: "connection refused", Timestamp: time.Date(2026, 1, 2, 3, 4, 7, 0, time.UTC)}
	skipped := prober.Result{Name: "disabled-target", URL: "https://disabled.example.com", Timestamp: time.Date(2026, 1, 2, 3, 4, 4, 0, time.UTC)}

	outputs.Publish(passing)
	outputs.Publish(failedAssertion)
	outputs.Publish(failedError)
	require.NoError(t, outputs.Finish(prober.Summary{
		Total:          3,
		Passed:         1,
		Failed:         2,
		Skipped:        1,
		Duration:       1500 * time.Millisecond,
		Results:        []prober.Result{passing, failedAssertion, failedError},
		SkippedResults: []prober.Result{skipped},
	}))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), xml.Header)

	var report junitTestSuite
	require.NoError(t, xml.Unmarshal(data, &report))
	assert.Equal(t, "prober", report.Name)
	assert.Equal(t, 4, report.Tests)
	assert.Equal(t, 2, report.Failures)
	assert.Equal(t, 1, report.Skipped)
	assert.Equal(t, "1.500", report.Time)
	assert.Equal(t, "2026-01-02T03:04:04Z", report.Timestamp)
	require.Len(t, report.TestCases, 4)

	assert.Equal(t, "disabled-target", report.TestCases[0].Name)
	assert.NotNil(t, report.TestCases[0].Skipped)

	assert.Equal(t, "homepage", report.TestCases[1].Name)
	assert.Nil(t, report.TestCases[1].Failure)
	assert.Equal(t, "ok", report.TestCases[1].SystemOut)

	assert.Equal(t, "api", report.TestCases[2].Name)
	if assert.NotNil(t, report.TestCases[2].Failure) {
		assert.Equal(t, "status == 200", report.TestCases[2].Failure.Message)
		assert.Equal(t, "assertion", report.TestCases[2].Failure.Type)
	}
	assert.Equal(t, "failure", report.TestCases[2].SystemOut)

	assert.Equal(t, "backend", report.TestCases[3].Name)
	if assert.NotNil(t, report.TestCases[3].Failure) {
		assert.Equal(t, "connection refused", report.TestCases[3].Failure.Message)
		assert.Equal(t, "error", report.TestCases[3].Failure.Type)
	}
	assert.Empty(t, report.TestCases[3].SystemOut)
}

func TestOutputsReportJUnitWriteFailureOnce(t *testing.T) {
	t.Parallel()

	t.Run("parent path is a regular file", func(t *testing.T) {
		t.Parallel()
		parent := filepath.Join(t.TempDir(), "regular-file")
		require.NoError(t, os.WriteFile(parent, []byte("x"), 0o644))

		outputs, err := bindTestFlags(t, "-o", "junit", "--junit", filepath.Join(parent, "report.xml")).Open(nil)
		require.NoError(t, err)

		err = outputs.Finish(prober.Summary{Duration: time.Second})
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "output errors:\n  junit: publish summary failed: "), err.Error())
		assert.NotContains(t, err.Error(), "close failed")
	})

	t.Run("report path is a directory", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "-o", "junit", "--junit", t.TempDir()).Open(nil)
		require.NoError(t, err)

		err = outputs.Finish(prober.Summary{Duration: time.Second})
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "output errors:\n  junit: publish summary failed: "), err.Error())
		assert.NotContains(t, err.Error(), "close failed")
	})
}

func TestOutputsSendStatsDGauges(t *testing.T) {
	t.Parallel()

	t.Run("datadog emits namespace, tags, and ssl_days_left when positive", func(t *testing.T) {
		t.Parallel()
		conn, addr := listenUDP(t)
		outputs, err := bindTestFlags(t, "-o", "statsd-datadog", "--statsd-datadog", addr).Open(nil)
		require.NoError(t, err)

		res := prober.Result{
			URL:         "https://example.com",
			Up:          true,
			Status:      200,
			LatencyMS:   42,
			SSLDaysLeft: 30,
			Tags:        map[string]string{"environment": "prod", "team": "web"},
		}
		outputs.Publish(res)
		require.NoError(t, outputs.Finish(prober.Summary{}))

		got := readDatagrams(t, conn,
			"custom_monitoring.uptime_prober.status:1|g",
			"custom_monitoring.uptime_prober.latency_ms:42|g",
			"custom_monitoring.uptime_prober.ssl_days_left:30|g",
		)
		metrics := parseStatsDMetrics(t, got)
		wantTags := []string{"url:https://example.com", "environment:prod", "team:web"}

		status, ok := metrics["custom_monitoring.uptime_prober.status"]
		require.True(t, ok, "missing status metric in %q", got)
		assert.Equal(t, "1|g", status.value)
		assert.ElementsMatch(t, wantTags, status.tags)

		latency, ok := metrics["custom_monitoring.uptime_prober.latency_ms"]
		require.True(t, ok, "missing latency_ms metric in %q", got)
		assert.Equal(t, "42|g", latency.value)
		assert.ElementsMatch(t, wantTags, latency.tags)

		ssl, ok := metrics["custom_monitoring.uptime_prober.ssl_days_left"]
		require.True(t, ok, "missing ssl_days_left metric in %q", got)
		assert.Equal(t, "30|g", ssl.value)
		assert.ElementsMatch(t, wantTags, ssl.tags)
	})

	t.Run("datadog emits zero status when down and omits ssl_days_left when non-positive", func(t *testing.T) {
		t.Parallel()
		conn, addr := listenUDP(t)
		outputs, err := bindTestFlags(t, "-o", "statsd-datadog", "--statsd-datadog", addr).Open(nil)
		require.NoError(t, err)

		outputs.Publish(prober.Result{
			URL:         "https://down.example.com",
			Up:          false,
			Status:      503,
			LatencyMS:   15,
			SSLDaysLeft: 0,
		})
		require.NoError(t, outputs.Finish(prober.Summary{}))

		got := readDatagrams(t, conn,
			"custom_monitoring.uptime_prober.status:0|g",
			"custom_monitoring.uptime_prober.latency_ms:15|g",
		)
		metrics := parseStatsDMetrics(t, got)
		wantTags := []string{"url:https://down.example.com"}

		status, ok := metrics["custom_monitoring.uptime_prober.status"]
		require.True(t, ok, "missing status metric in %q", got)
		assert.Equal(t, "0|g", status.value)
		assert.ElementsMatch(t, wantTags, status.tags)

		latency, ok := metrics["custom_monitoring.uptime_prober.latency_ms"]
		require.True(t, ok, "missing latency_ms metric in %q", got)
		assert.Equal(t, "15|g", latency.value)
		assert.ElementsMatch(t, wantTags, latency.tags)

		assert.NotContains(t, got, "ssl_days_left")
	})

	t.Run("gcp appends environment and team suffix, tags only url, and omits ssl_days_left", func(t *testing.T) {
		t.Parallel()
		conn, addr := listenUDP(t)
		outputs, err := bindTestFlags(t, "-o", "statsd-gcp", "--statsd-gcp", addr).Open(nil)
		require.NoError(t, err)

		outputs.Publish(prober.Result{
			URL:         "https://example.com",
			Up:          true,
			Status:      200,
			LatencyMS:   42,
			SSLDaysLeft: 30,
			Tags:        map[string]string{"environment": "prod", "team": "web", "region": "us"},
		})
		require.NoError(t, outputs.Finish(prober.Summary{}))

		got := readDatagrams(t, conn,
			"uptime_prober.status.env_prod.team_web:1|g",
			"uptime_prober.latency_ms.env_prod.team_web:42|g",
		)
		metrics := parseStatsDMetrics(t, got)
		wantTags := []string{"url:https://example.com"}

		status, ok := metrics["uptime_prober.status.env_prod.team_web"]
		require.True(t, ok, "missing status metric in %q", got)
		assert.Equal(t, "1|g", status.value)
		assert.Equal(t, wantTags, status.tags)

		latency, ok := metrics["uptime_prober.latency_ms.env_prod.team_web"]
		require.True(t, ok, "missing latency_ms metric in %q", got)
		assert.Equal(t, "42|g", latency.value)
		assert.Equal(t, wantTags, latency.tags)

		assert.NotContains(t, got, "ssl_days_left")
		assert.NotContains(t, got, "custom_monitoring.")
	})

	t.Run("gcp uses unsuffixed names without both environment and team tags and emits zero status when down", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			label string
			tags  map[string]string
		}{
			{label: "no tags", tags: nil},
			{label: "only environment", tags: map[string]string{"environment": "prod"}},
			{label: "only team", tags: map[string]string{"team": "web"}},
		} {
			t.Run(tc.label, func(t *testing.T) {
				t.Parallel()
				conn, addr := listenUDP(t)
				outputs, err := bindTestFlags(t, "-o", "statsd-gcp", "--statsd-gcp", addr).Open(nil)
				require.NoError(t, err)

				outputs.Publish(prober.Result{
					URL:       "https://down.example.com",
					Up:        false,
					Status:    500,
					LatencyMS: 18,
					Tags:      tc.tags,
				})
				require.NoError(t, outputs.Finish(prober.Summary{}))

				got := readDatagrams(t, conn,
					"uptime_prober.status:0|g",
					"uptime_prober.latency_ms:18|g",
				)
				metrics := parseStatsDMetrics(t, got)
				wantTags := []string{"url:https://down.example.com"}

				status, ok := metrics["uptime_prober.status"]
				require.True(t, ok, "missing status metric in %q", got)
				assert.Equal(t, "0|g", status.value)
				assert.Equal(t, wantTags, status.tags)

				latency, ok := metrics["uptime_prober.latency_ms"]
				require.True(t, ok, "missing latency_ms metric in %q", got)
				assert.Equal(t, "18|g", latency.value)
				assert.Equal(t, wantTags, latency.tags)

				assert.NotContains(t, got, ".env_")
				assert.NotContains(t, got, ".team_")
			})
		}
	})
}

func TestOutputsReportStatsDBackgroundSendFailure(t *testing.T) {
	t.Parallel()
	for _, name := range []string{outputStatsdDatadog, outputStatsdGCP} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Nothing listens on this socket, so every background write fails.
			addr := "unix://" + filepath.Join(t.TempDir(), "missing.sock")
			outputs, err := bindTestFlags(t, "-o", name, "--"+name, addr).Open(nil)
			require.NoError(t, err)

			outputs.Publish(prober.Result{URL: "https://example.com", Up: true})
			err = outputs.Finish(prober.Summary{})
			require.Error(t, err)
			assert.ErrorContains(t, err, name)
			assert.ErrorContains(t, err, "missing.sock")
		})
	}
}

func TestOpenAppliesDefaults(t *testing.T) {
	// Serial: t.Chdir mutates process working directory.
	t.Chdir(t.TempDir())

	outputs, err := bindTestFlags(t, "-o", "file", "-o", "junit").Open(nil)
	require.NoError(t, err)
	outputs.Publish(prober.Result{URL: "http://example.com", Up: true})
	require.NoError(t, outputs.Finish(prober.Summary{}))

	assert.FileExists(t, "prober.log")
	assert.FileExists(t, "prober.xml")
}

func TestOpenAppliesStatsDDefaults(t *testing.T) {
	t.Parallel()
	var got []string
	builders := map[string]constructorFunc{
		outputStatsdDatadog: func(_ io.Writer, addr string) (publisher, error) {
			got = append(got, addr)
			return &fakeAdapter{}, nil
		},
		outputStatsdGCP: func(_ io.Writer, addr string) (publisher, error) {
			got = append(got, addr)
			return &fakeAdapter{}, nil
		},
	}

	outputs, err := bindTestFlags(t, "-o", "statsd-datadog", "-o", "statsd-gcp").openWith(nil, builders)
	require.NoError(t, err)
	require.NoError(t, outputs.Finish(prober.Summary{}))

	assert.Equal(t, []string{"127.0.0.1:8125", "127.0.0.1:8125"}, got)
}

func TestOpenRejectsBadSelections(t *testing.T) {
	t.Parallel()

	t.Run("unknown output", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "-o", "unknown").Open(nil)
		assert.Nil(t, outputs)
		assert.EqualError(t, err, `invalid output "unknown" (allowed: summary, junit, stdout, file, statsd-datadog, statsd-gcp)`)
	})

	t.Run("unknown output takes precedence over unselected setting", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "-o", "unknown", "--file", "out.log").Open(nil)
		assert.Nil(t, outputs)
		assert.EqualError(t, err, `invalid output "unknown" (allowed: summary, junit, stdout, file, statsd-datadog, statsd-gcp)`)
	})

	t.Run("setting for unselected output", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "-o", "stdout", "--file", "out.log").Open(nil)
		assert.Nil(t, outputs)
		assert.EqualError(t, err, "--file requires -o file")
	})

	t.Run("setting without any selection", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "--statsd-datadog", "127.0.0.1:8125").Open(nil)
		assert.Nil(t, outputs)
		assert.EqualError(t, err, "--statsd-datadog requires -o statsd-datadog")
	})

	t.Run("multiple unselected settings fail in catalog order", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "-o", "stdout", "--file", "out.log", "--junit", "report.xml").Open(nil)
		assert.Nil(t, outputs)
		assert.EqualError(t, err, "--junit requires -o junit")
	})

	t.Run("empty setting for selected output", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "-o", "junit", "--junit", "").Open(nil)
		assert.Nil(t, outputs)
		assert.EqualError(t, err, "--junit is required when -o junit is set")
	})

	t.Run("mixed unselected and empty selected settings fail in catalog order", func(t *testing.T) {
		t.Parallel()
		outputs, err := bindTestFlags(t, "-o", "file", "--file", "", "--junit", "report.xml").Open(nil)
		assert.Nil(t, outputs)
		assert.EqualError(t, err, "--junit requires -o junit")

		outputs, err = bindTestFlags(t, "-o", "junit", "--junit", "", "--file", "out.log").Open(nil)
		assert.Nil(t, outputs)
		assert.EqualError(t, err, "--junit is required when -o junit is set")
	})
}

func TestOpenReportsInitErrorForUnwritablePath(t *testing.T) {
	t.Parallel()
	parent := filepath.Join(t.TempDir(), "regular-file")
	require.NoError(t, os.WriteFile(parent, []byte("x"), 0o644))

	outputs, err := bindTestFlags(t, "-o", "file", "--file", filepath.Join(parent, "out.log")).Open(nil)
	assert.Nil(t, outputs)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "output errors:\n  file: init failed: "), err.Error())
	assert.Contains(t, err.Error(), "not a directory")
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
	assert.Nil(t, outputs)
	assert.EqualError(t, err, "output errors:\n"+
		"  file: close failed: flush prober.log: input/output error\n"+
		"  summary: init failed: bad writer")
	assert.True(t, stdout.closed)
	assert.True(t, file.closed)
}

func TestOutputsKeepPublishingWhenOneOutputFails(t *testing.T) {
	t.Parallel()
	file := &fakeAdapter{publishErr: func(int) error { return errors.New("write prober.log: no space left on device") }}
	stdout := &fakeAdapter{}
	builders := fakeBuilders(map[string]*fakeAdapter{outputFile: file, outputStdout: stdout}, nil)

	outputs, err := bindTestFlags(t, "-o", "file", "-o", "stdout").openWith(nil, builders)
	require.NoError(t, err)
	for _, url := range []string{"https://a.example.com", "https://b.example.com", "https://c.example.com"} {
		outputs.Publish(prober.Result{URL: url})
	}
	err = outputs.Finish(prober.Summary{})

	assert.EqualError(t, err, "output errors:\n  file: publish failed 3 times: write prober.log: no space left on device")
	assert.Len(t, stdout.received, 3)
	assert.True(t, file.closed)
	assert.True(t, stdout.closed)
}

func TestOutputsReportFirstMessageOfRepeatedFailures(t *testing.T) {
	t.Parallel()
	statsd := &fakeAdapter{publishErr: func(n int) error {
		return errors.New("send " + string(rune('0'+n)) + ": connection refused")
	}}
	builders := fakeBuilders(map[string]*fakeAdapter{outputStatsdDatadog: statsd}, nil)

	outputs, err := bindTestFlags(t, "-o", "statsd-datadog").openWith(nil, builders)
	require.NoError(t, err)
	outputs.Publish(prober.Result{})
	outputs.Publish(prober.Result{})

	assert.EqualError(t, outputs.Finish(prober.Summary{}), "output errors:\n  statsd-datadog: publish failed 2 times: send 1: connection refused")
}

func TestOutputsReportSummaryFailureAndStillClose(t *testing.T) {
	t.Parallel()
	junit := &fakeAdapter{summaryErr: errors.New("write prober.xml: permission denied")}
	summary := &fakeAdapter{}
	builders := fakeBuilders(map[string]*fakeAdapter{outputJunit: junit, outputSummary: summary}, nil)

	outputs, err := bindTestFlags(t, "-o", "junit", "-o", "summary").openWith(nil, builders)
	require.NoError(t, err)

	assert.EqualError(t, outputs.Finish(prober.Summary{}), "output errors:\n  junit: publish summary failed: write prober.xml: permission denied")
	assert.True(t, junit.closed)
	assert.True(t, summary.closed)
}

func TestOutputsCloseEveryOutputAfterACloseFails(t *testing.T) {
	t.Parallel()
	file := &fakeAdapter{closeErr: errors.New("close prober.log: bad file descriptor")}
	gcp := &fakeAdapter{closeErr: errors.New("statsd client already closed")}
	stdout := &fakeAdapter{publishErr: func(int) error { return errors.New("broken pipe") }}
	builders := fakeBuilders(map[string]*fakeAdapter{outputFile: file, outputStatsdGCP: gcp, outputStdout: stdout}, nil)

	outputs, err := bindTestFlags(t, "-o", "file", "-o", "statsd-gcp", "-o", "stdout").openWith(nil, builders)
	require.NoError(t, err)
	outputs.Publish(prober.Result{})

	assert.EqualError(t, outputs.Finish(prober.Summary{}), "output errors:\n"+
		"  file: close failed: close prober.log: bad file descriptor\n"+
		"  statsd-gcp: close failed: statsd client already closed\n"+
		"  stdout: publish failed: broken pipe")
	assert.True(t, file.closed)
	assert.True(t, gcp.closed)
	assert.True(t, stdout.closed)
}

type parsedStatsDMetric struct {
	value string
	tags  []string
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
		require.True(t, ok, "malformed statsd line: %q", line)
		var tags []string
		if hasTags && tagPart != "" {
			tags = strings.Split(tagPart, ",")
		}
		metrics[name] = parsedStatsDMetric{value: valAndType, tags: tags}
	}
	return metrics
}

func listenUDP(t *testing.T) (net.PacketConn, string) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, conn.LocalAddr().String()
}

func readDatagrams(t *testing.T, conn net.PacketConn, expected ...string) string {
	t.Helper()
	var got bytes.Buffer
	buf := make([]byte, 65535)
	deadline := time.Now().Add(2 * time.Second)
	for len(expected) > 0 && !containsAll(got.String(), expected) {
		require.NoError(t, conn.SetReadDeadline(deadline))
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return got.String()
			}
			require.NoError(t, err)
		}
		got.Write(buf[:n])
		got.WriteByte('\n')
	}

	// Drain any remaining queued packets with an immediate read deadline.
	for {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Millisecond)))
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return got.String()
			}
			require.NoError(t, err)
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
