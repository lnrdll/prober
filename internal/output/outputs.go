// Package output manages probe result and summary output adapters and their
// CLI flags.
package output

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/lnrdll/prober/internal/prober"
	"github.com/spf13/pflag"
)

const (
	defaultFilePath   = "prober.log"
	defaultJUnitPath  = "prober.xml"
	defaultStatsDAddr = "127.0.0.1:8125"

	outputSummary       = "summary"
	outputJUnit         = "junit"
	outputStdout        = "stdout"
	outputFile          = "file"
	outputStatsDDatadog = "statsd-datadog"
	outputStatsDGCP     = "statsd-gcp"
)

// publisher receives individual probe results and releases resources on Close.
type publisher interface {
	// Publish writes one probe result to the underlying destination.
	Publish(res prober.Result) error
	// Close flushes and releases resources held by the publisher.
	Close() error
}

// summaryPublisher is optionally implemented by publishers that also emit a
// final run summary before Close.
type summaryPublisher interface {
	PublishSummary(summary prober.Summary) error
}

type constructorFunc func(w io.Writer, setting string) (publisher, error)

type settingSpec struct {
	defaultValue string
	description  string
}

type catalogEntry struct {
	name      string
	construct constructorFunc
	setting   *settingSpec
}

// catalog is the single ordered registry for all built-in outputs.
var catalog = []catalogEntry{
	{
		name:      outputSummary,
		construct: newSummaryOutput,
	},
	{
		name:      outputJUnit,
		construct: newJUnitOutput,
		setting: &settingSpec{
			defaultValue: defaultJUnitPath,
			description:  "Write a JUnit XML report to a file",
		},
	},
	{
		name:      outputStdout,
		construct: newStdoutPublisher,
	},
	{
		name:      outputFile,
		construct: newFilePublisher,
		setting: &settingSpec{
			defaultValue: defaultFilePath,
			description:  "Append structured JSON log lines to a file",
		},
	},
	{
		name:      outputStatsDDatadog,
		construct: newDatadogPublisher,
		setting: &settingSpec{
			defaultValue: defaultStatsDAddr,
			description:  "UDP network address location pointing to local Datadog daemon",
		},
	},
	{
		name:      outputStatsDGCP,
		construct: newGCPPublisher,
		setting: &settingSpec{
			defaultValue: defaultStatsDAddr,
			description:  "UDP network address location pointing to local GCP Ops Agent",
		},
	},
}

func findCatalogEntry(name string) (catalogEntry, bool) {
	for _, entry := range catalog {
		if entry.name == name {
			return entry, true
		}
	}
	return catalogEntry{}, false
}

func allowedOutputs() string {
	names := make([]string, 0, len(catalog))
	for _, entry := range catalog {
		names = append(names, entry.name)
	}
	return strings.Join(names, ", ")
}

func invalidOutputError(value string) error {
	return fmt.Errorf("invalid output %q (allowed: %s)", value, allowedOutputs())
}

func parseSelections(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	selected := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, value := range raw {
		name := strings.TrimSpace(value)
		if _, ok := findCatalogEntry(name); !ok {
			return nil, invalidOutputError(value)
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		selected = append(selected, name)
	}

	return selected, nil
}

// Flags holds the output selection and setting flags bound to a FlagSet.
type Flags struct {
	fs         *pflag.FlagSet
	selections []string
	settings   map[string]*string
}

// BindFlags registers the output selection and setting flags on fs and returns
// a handle that opens the selected outputs after flag parsing.
func BindFlags(fs *pflag.FlagSet) *Flags {
	f := &Flags{
		fs:       fs,
		settings: make(map[string]*string),
	}
	fs.StringArrayVarP(&f.selections, "output", "o", nil, "Enable an output backend (repeatable): "+allowedOutputs())
	for _, entry := range catalog {
		if entry.setting == nil {
			continue
		}
		var value string
		f.settings[entry.name] = &value
		fs.StringVar(&value, entry.name, entry.setting.defaultValue, entry.setting.description)
	}
	return f
}

// Open validates the bound flags, applies defaults, and starts every selected
// output, or stdout alone when nothing is selected. If an output fails to
// start, Open closes the ones it already started and reports both.
func (f *Flags) Open(w io.Writer) (*Outputs, error) {
	return f.openWith(w, nil)
}

func (f *Flags) openWith(w io.Writer, overrides map[string]constructorFunc) (*Outputs, error) {
	selected, err := parseSelections(f.selections)
	if err != nil {
		return nil, err
	}
	if err := f.validateSettings(selected); err != nil {
		return nil, err
	}
	if w == nil {
		w = os.Stdout
	}
	if len(selected) == 0 {
		selected = []string{outputStdout}
	}

	o := &Outputs{failures: newFailures(selected)}
	for _, name := range selected {
		construct := overrides[name]
		if construct == nil {
			entry, _ := findCatalogEntry(name)
			construct = entry.construct
		}
		var setting string
		if ptr := f.settings[name]; ptr != nil {
			setting = *ptr
		}
		pub, err := construct(w, setting)
		if err != nil {
			o.failures.record(name, opInit, err)
			o.closeAll()
			return nil, o.failures.report()
		}
		o.adapters = append(o.adapters, namedPublisher{name: name, pub: pub})
	}
	return o, nil
}

func (f *Flags) validateSettings(selected []string) error {
	for _, entry := range catalog {
		if entry.setting == nil {
			continue
		}
		isSelected := slices.Contains(selected, entry.name)
		if !isSelected && f.fs.Changed(entry.name) {
			return fmt.Errorf("--%s requires -o %s", entry.name, entry.name)
		}
		if isSelected && *f.settings[entry.name] == "" {
			return fmt.Errorf("--%s is required when -o %s is set", entry.name, entry.name)
		}
	}
	return nil
}

// Outputs publishes results to every started adapter and keeps their failures
// until Finish reports them.
type Outputs struct {
	adapters []namedPublisher
	failures failures
}

type namedPublisher struct {
	name string
	pub  publisher
}

// Publish sends res to every output and records each failure.
func (o *Outputs) Publish(res prober.Result) {
	for _, a := range o.adapters {
		if err := a.pub.Publish(res); err != nil {
			o.failures.record(a.name, opPublish, err)
		}
	}
}

// Finish publishes the summary to every output that takes one, closes every
// output and returns the grouped failure report, or nil.
func (o *Outputs) Finish(summary prober.Summary) error {
	for _, a := range o.adapters {
		if sp, ok := a.pub.(summaryPublisher); ok {
			if err := sp.PublishSummary(summary); err != nil {
				o.failures.record(a.name, opPublishSummary, err)
			}
		}
	}
	o.closeAll()
	return o.failures.report()
}

func (o *Outputs) closeAll() {
	for _, a := range o.adapters {
		if err := a.pub.Close(); err != nil {
			o.failures.record(a.name, opClose, err)
		}
	}
	o.adapters = nil
}

type operation int

const (
	opInit operation = iota
	opPublish
	opPublishSummary
	opClose
	operationCount
)

func (op operation) String() string {
	return [...]string{"init", "publish", "publish summary", "close"}[op]
}

type failureKey struct {
	name string
	op   operation
}

type failure struct {
	count int
	first error
}

// failures counts errors per output and operation and keeps the first one.
type failures struct {
	order []string
	byKey map[failureKey]*failure
}

func newFailures(order []string) failures {
	return failures{order: order, byKey: make(map[failureKey]*failure)}
}

func (f *failures) record(name string, op operation, err error) {
	key := failureKey{name: name, op: op}
	if entry, ok := f.byKey[key]; ok {
		entry.count++
		return
	}
	f.byKey[key] = &failure{count: 1, first: err}
}

// report returns one error with a line per failing output and operation, in
// selection order and then operation order, or nil when nothing failed.
func (f *failures) report() error {
	if len(f.byKey) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("output errors:")
	for _, name := range f.order {
		for op := opInit; op < operationCount; op++ {
			entry, ok := f.byKey[failureKey{name: name, op: op}]
			if !ok {
				continue
			}
			if entry.count > 1 {
				fmt.Fprintf(&b, "\n  %s: %s failed %d times: %v", name, op, entry.count, entry.first)
			} else {
				fmt.Fprintf(&b, "\n  %s: %s failed: %v", name, op, entry.first)
			}
		}
	}
	return errors.New(b.String())
}
