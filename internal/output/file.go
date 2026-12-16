package output

import (
	"encoding/json"
	"io"
	"os"
	"time"

	"github.com/lnrdll/prober/internal/prober"
)

type filePublisher struct {
	file *os.File
}

func newFilePublisher(_ io.Writer, path string) (publisher, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- user-supplied output path from CLI
	if err != nil {
		return nil, err
	}
	return &filePublisher{file: f}, nil
}

type fileLogSchema struct {
	Timestamp       string            `json:"time"`
	URL             string            `json:"url"`
	Up              bool              `json:"up"`
	Status          int               `json:"status"`
	LatencyMS       int64             `json:"latency_ms"`
	Tags            map[string]string `json:"tags,omitempty"`
	FailedAssertion string            `json:"failed_assertion,omitempty"`
	Error           string            `json:"error,omitempty"`
}

func (p *filePublisher) Publish(res prober.Result) error {
	data, err := json.Marshal(fileLogSchema{
		Timestamp:       res.Timestamp.Format(time.RFC3339),
		URL:             res.URL,
		Up:              res.Up,
		Status:          res.Status,
		LatencyMS:       res.LatencyMS,
		Tags:            res.Tags,
		FailedAssertion: res.FailedAssertion,
		Error:           res.Error,
	})
	if err != nil {
		return err
	}
	_, err = p.file.Write(append(data, '\n'))
	return err
}

func (p *filePublisher) Close() error { return p.file.Close() }
