// Package metrics is a minimal Prometheus text-format registry: labelled
// counters and callback gauges, enough for the pages server without pulling
// in client_golang. Copied from gateway/internal/metrics (separate module),
// with Add for byte counters.
package metrics

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

type Registry struct {
	mu       sync.Mutex
	counters []*CounterVec
	gauges   []*GaugeFunc
}

func NewRegistry() *Registry { return &Registry{} }

type CounterVec struct {
	name, help string
	labels     []string
	mu         sync.Mutex
	values     map[string]float64 // key: label values joined by \xff
}

func (r *Registry) Counter(name, help string, labels ...string) *CounterVec {
	c := &CounterVec{name: name, help: help, labels: labels, values: map[string]float64{}}
	r.mu.Lock()
	r.counters = append(r.counters, c)
	r.mu.Unlock()
	return c
}

// Inc adds one for the given label values, which must match the labels
// given at registration.
func (c *CounterVec) Inc(values ...string) {
	if len(values) != len(c.labels) {
		panic(fmt.Sprintf("metrics: %s wants %d labels, got %d", c.name, len(c.labels), len(values)))
	}
	c.mu.Lock()
	c.values[strings.Join(values, "\xff")]++
	c.mu.Unlock()
}

// Add adds v (which should be non-negative) for the given label values.
func (c *CounterVec) Add(v float64, values ...string) {
	if len(values) != len(c.labels) {
		panic(fmt.Sprintf("metrics: %s wants %d labels, got %d", c.name, len(c.labels), len(values)))
	}
	c.mu.Lock()
	c.values[strings.Join(values, "\xff")] += v
	c.mu.Unlock()
}

// Value returns the current count; for tests.
func (c *CounterVec) Value(values ...string) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.values[strings.Join(values, "\xff")]
}

type GaugeFunc struct {
	name, help string
	fn         func() (float64, error)
}

func (r *Registry) GaugeFunc(name, help string, fn func() (float64, error)) {
	r.mu.Lock()
	r.gauges = append(r.gauges, &GaugeFunc{name: name, help: help, fn: fn})
	r.mu.Unlock()
}

// Write renders every metric in Prometheus text exposition format 0.0.4.
func (r *Registry) Write(w io.Writer) error {
	r.mu.Lock()
	counters := append([]*CounterVec(nil), r.counters...)
	gauges := append([]*GaugeFunc(nil), r.gauges...)
	r.mu.Unlock()

	var b strings.Builder
	for _, c := range counters {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n", c.name, escapeHelp(c.help), c.name)
		c.mu.Lock()
		keys := make([]string, 0, len(c.values))
		for k := range c.values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(c.name)
			if len(c.labels) > 0 {
				vals := strings.Split(k, "\xff")
				b.WriteByte('{')
				for i, l := range c.labels {
					if i > 0 {
						b.WriteByte(',')
					}
					fmt.Fprintf(&b, "%s=\"%s\"", l, escapeLabel(vals[i]))
				}
				b.WriteByte('}')
			}
			fmt.Fprintf(&b, " %g\n", c.values[k])
		}
		c.mu.Unlock()
	}
	for _, g := range gauges {
		v, err := g.fn()
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %g\n", g.name, escapeHelp(g.help), g.name, g.name, v)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

func escapeLabel(s string) string { return labelEscaper.Replace(s) }
func escapeHelp(s string) string  { return helpEscaper.Replace(s) }
