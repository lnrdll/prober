package output

import (
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/lnrdll/prober/internal/prober"
)

type junitOutput struct {
	path string
}

type junitTestSuite struct {
	XMLName   xml.Name        `xml:"testsuite"`
	Name      string          `xml:"name,attr"`
	Tests     int             `xml:"tests,attr"`
	Failures  int             `xml:"failures,attr"`
	Skipped   int             `xml:"skipped,attr"`
	Time      string          `xml:"time,attr"`
	Timestamp string          `xml:"timestamp,attr,omitempty"`
	TestCases []junitTestCase `xml:"testcase"`
}

type junitTestCase struct {
	Name      string        `xml:"name,attr"`
	ClassName string        `xml:"classname,attr,omitempty"`
	Time      string        `xml:"time,attr"`
	Failure   *junitFailure `xml:"failure,omitempty"`
	Skipped   *junitSkipped `xml:"skipped,omitempty"`
	SystemOut string        `xml:"system-out,omitempty"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr,omitempty"`
	Body    string `xml:",chardata"`
}

type junitSkipped struct {
	Message string `xml:"message,attr,omitempty"`
}

func newJUnitOutput(_ io.Writer, path string) (publisher, error) {
	return &junitOutput{path: path}, nil
}

func (*junitOutput) Publish(prober.Result) error { return nil }

func (j *junitOutput) PublishSummary(summary prober.Summary) error {
	if err := os.MkdirAll(filepath.Dir(j.path), 0o750); err != nil {
		return err
	}

	report := junitTestSuite{
		Name:      "prober",
		Tests:     len(summary.Results) + len(summary.SkippedResults),
		Failures:  summary.Failed,
		Skipped:   len(summary.SkippedResults),
		Time:      formatJUnitDuration(summary.Duration),
		Timestamp: earliestTimestamp(summary.Results, summary.SkippedResults),
		TestCases: make([]junitTestCase, 0, len(summary.Results)+len(summary.SkippedResults)),
	}

	for _, res := range summary.SkippedResults {
		report.TestCases = append(report.TestCases, junitTestCase{
			Name:      junitCaseName(res),
			ClassName: "prober",
			Time:      formatJUnitDuration(0),
			Skipped:   &junitSkipped{Message: junitSkipReason(res)},
		})
	}

	for _, res := range summary.Results {
		testCase := junitTestCase{
			Name:      junitCaseName(res),
			ClassName: "prober",
			Time:      formatJUnitDuration(time.Duration(res.LatencyMS) * time.Millisecond),
		}

		if !res.Up {
			reason := failureReason(res)
			testCase.Failure = &junitFailure{
				Message: reason,
				Type:    junitFailureType(res),
				Body:    reason,
			}
		}

		if res.Body != "" {
			testCase.SystemOut = res.Body
		}

		report.TestCases = append(report.TestCases, testCase)
	}

	data, err := xml.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}

	data = append([]byte(xml.Header), append(data, '\n')...)
	return os.WriteFile(j.path, data, 0o600)
}

// Close returns nil: a failed write is reported once, by PublishSummary.
func (*junitOutput) Close() error { return nil }

func formatJUnitDuration(duration time.Duration) string {
	return strconv.FormatFloat(duration.Seconds(), 'f', 3, 64)
}

func earliestTimestamp(resultSets ...[]prober.Result) string {
	var earliest time.Time
	for _, results := range resultSets {
		for _, res := range results {
			if res.Timestamp.IsZero() {
				continue
			}
			if earliest.IsZero() || res.Timestamp.Before(earliest) {
				earliest = res.Timestamp
			}
		}
	}

	if earliest.IsZero() {
		return ""
	}

	return earliest.Format(time.RFC3339)
}

func junitCaseName(res prober.Result) string {
	if res.Name != "" {
		return res.Name
	}

	return res.URL
}

func junitFailureType(res prober.Result) string {
	if res.Error != "" {
		return "error"
	}

	return "assertion"
}

func junitSkipReason(res prober.Result) string {
	if res.SkipReason != "" {
		return res.SkipReason
	}

	return "target disabled"
}
