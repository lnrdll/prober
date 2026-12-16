package output

import (
	"context"
	"io"
	"log/slog"

	"github.com/lnrdll/prober/internal/prober"
)

type stdoutPublisher struct {
	logger *slog.Logger
}

func newStdoutPublisher(w io.Writer, _ string) (publisher, error) {
	return &stdoutPublisher{logger: slog.New(slog.NewJSONHandler(w, nil))}, nil
}

func (p *stdoutPublisher) Publish(res prober.Result) error {
	attrs := []slog.Attr{
		slog.String("url", res.URL),
		slog.Bool("up", res.Up),
		slog.Int("status", res.Status),
		slog.Int64("latency_ms", res.LatencyMS),
	}
	for k, v := range res.Tags {
		attrs = append(attrs, slog.String(k, v))
	}
	if res.FailedAssertion != "" {
		attrs = append(attrs, slog.String("failed_assertion", res.FailedAssertion))
	}
	if res.Error != "" {
		attrs = append(attrs, slog.String("error", res.Error))
	}

	level := slog.LevelError
	msg := "Uptime check failed"
	if res.Up {
		level = slog.LevelInfo
		msg = "Uptime check passed"
	}
	p.logger.LogAttrs(context.Background(), level, msg, attrs...)
	return nil
}

func (*stdoutPublisher) Close() error { return nil }
