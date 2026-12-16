package output

import (
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/lnrdll/prober/internal/prober"
)

// statsdPublisher wraps a StatsD client, formats probe results into gauges,
// and keeps the errors its background sender reports so Publish and Close can
// return them.
type statsdPublisher struct {
	client      *statsd.Client
	buildGauges func(prober.Result) []statsdGauge

	mu   sync.Mutex
	errs []error
}

type statsdGauge struct {
	name  string
	value float64
	tags  []string
}

func newStatsDPublisher(addr string, buildGauges func(prober.Result) []statsdGauge, options ...statsd.Option) (publisher, error) {
	p := &statsdPublisher{buildGauges: buildGauges}
	c, err := statsd.New(addr, append(options, statsd.WithErrorHandler(p.recordError))...)
	if err != nil {
		return nil, err
	}
	p.client = c
	return p, nil
}

func newDatadogPublisher(_ io.Writer, addr string) (publisher, error) {
	return newStatsDPublisher(addr, datadogGauges, statsd.WithNamespace("custom_monitoring."))
}

func newGCPPublisher(_ io.Writer, addr string) (publisher, error) {
	return newStatsDPublisher(addr, gcpGauges)
}

func (p *statsdPublisher) Publish(res prober.Result) error {
	gauges := p.buildGauges(res)
	errs := make([]error, 0, len(gauges)+1)
	for _, g := range gauges {
		errs = append(errs, p.client.Gauge(g.name, g.value, g.tags, 1.0))
	}
	errs = append(errs, p.takeErrors())
	return errors.Join(errs...)
}

func (p *statsdPublisher) Close() error {
	err := p.client.Close()
	return errors.Join(err, p.takeErrors())
}

// recordError runs on the client's background goroutines.
func (p *statsdPublisher) recordError(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.errs = append(p.errs, err)
}

func (p *statsdPublisher) takeErrors() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	err := errors.Join(p.errs...)
	p.errs = nil
	return err
}

func statusGaugeValue(up bool) float64 {
	if up {
		return 1.0
	}
	return 0.0
}

func datadogGauges(res prober.Result) []statsdGauge {
	tags := make([]string, 0, len(res.Tags)+1)
	tags = append(tags, "url:"+res.URL)
	for k, v := range res.Tags {
		tags = append(tags, k+":"+v)
	}

	gauges := []statsdGauge{
		{name: "uptime_prober.status", value: statusGaugeValue(res.Up), tags: tags},
		{name: "uptime_prober.latency_ms", value: float64(res.LatencyMS), tags: tags},
	}
	if res.SSLDaysLeft > 0 {
		gauges = append(gauges, statsdGauge{name: "uptime_prober.ssl_days_left", value: float64(res.SSLDaysLeft), tags: tags})
	}
	return gauges
}

func gcpGauges(res prober.Result) []statsdGauge {
	statusMetric := "uptime_prober.status"
	latencyMetric := "uptime_prober.latency_ms"

	// Embed metadata labels into the metric name to match GCP Ops Agent processor regex rules.
	env := res.Tags["environment"]
	team := res.Tags["team"]
	if env != "" && team != "" {
		statusMetric = fmt.Sprintf("uptime_prober.status.env_%s.team_%s", env, team)
		latencyMetric = fmt.Sprintf("uptime_prober.latency_ms.env_%s.team_%s", env, team)
	}

	tags := []string{"url:" + res.URL}
	return []statsdGauge{
		{name: statusMetric, value: statusGaugeValue(res.Up), tags: tags},
		{name: latencyMetric, value: float64(res.LatencyMS), tags: tags},
	}
}
