package output

import (
	"fmt"
	"io"
	"time"

	"github.com/lnrdll/prober/internal/prober"
)

type summaryOutput struct {
	writer io.Writer
}

func newSummaryOutput(w io.Writer, _ string) (publisher, error) {
	return &summaryOutput{writer: w}, nil
}

func (s *summaryOutput) Publish(prober.Result) error { return nil }

func (s *summaryOutput) PublishSummary(summary prober.Summary) error {
	_, err := fmt.Fprintf(s.writer, "Summary: total=%d passed=%d failed=%d skipped=%d duration=%s\n", summary.Total, summary.Passed, summary.Failed, summary.Skipped, summary.Duration.Round(time.Millisecond))
	if err != nil {
		return err
	}

	for _, res := range summary.Results {
		if res.Up {
			continue
		}

		reason := failureReason(res)

		if _, err := fmt.Fprintf(s.writer, "FAILED %s status=%d reason=%s\n", res.URL, res.Status, reason); err != nil {
			return err
		}
	}

	return nil
}

func (s *summaryOutput) Close() error { return nil }

func failureReason(res prober.Result) string {
	reason := res.Error
	if reason == "" {
		reason = res.FailedAssertion
	}
	if reason == "" {
		reason = "unknown failure"
	}

	return reason
}
