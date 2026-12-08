package source

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Metrics queries VictoriaMetrics' Prometheus-compatible API
// (docs/panel-observability.md, "Stores").
type Metrics struct {
	BaseURL string
	Client  *http.Client
}

// Sample is one series of an instant vector. Labels come from scraped
// targets and are untrusted.
type Sample struct {
	Labels map[string]string
	Value  float64
}

const maxMetricsJSON = 4 << 20

// Query runs an instant query and returns the vector. A scalar result is
// returned as one sample without labels.
func (m *Metrics) Query(ctx context.Context, query string) ([]Sample, error) {
	u := strings.TrimRight(m.BaseURL, "/") + "/api/v1/query?" + url.Values{"query": {query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("metrics store: %w", err)
	}
	resp, err := m.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("metrics store unreachable: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()
	b, err := readLimited(resp.Body, maxMetricsJSON)
	if err != nil {
		return nil, fmt.Errorf("metrics store: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		return nil, fmt.Errorf("metrics store: %w", statusError(resp, e.Error))
	}
	var body struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &body); err != nil || body.Status != "success" {
		return nil, errors.New("metrics store: invalid response")
	}
	switch body.Data.ResultType {
	case "vector":
		var vec []struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		if err := json.Unmarshal(body.Data.Result, &vec); err != nil {
			return nil, errors.New("metrics store: invalid vector")
		}
		out := make([]Sample, 0, len(vec))
		for _, s := range vec {
			v, ok := sampleValue(s.Value[1])
			if !ok {
				continue
			}
			out = append(out, Sample{Labels: s.Metric, Value: v})
		}
		return out, nil
	case "scalar":
		var sc [2]any
		if err := json.Unmarshal(body.Data.Result, &sc); err != nil {
			return nil, errors.New("metrics store: invalid scalar")
		}
		if v, ok := sampleValue(sc[1]); ok {
			return []Sample{{Labels: map[string]string{}, Value: v}}, nil
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("metrics store: unexpected result type")
	}
}

func sampleValue(x any) (float64, bool) {
	s, ok := x.(string)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// Logs queries VictoriaLogs' LogsQL API.
type Logs struct {
	BaseURL string
	Client  *http.Client
}

// LogLine is one log entry. All fields are untrusted text.
type LogLine struct {
	Time      time.Time
	Msg       string
	Pod       string
	Container string
}

const maxLogsBody = 4 << 20

// Query runs a LogsQL query and returns at most limit entries, oldest
// first. The caller builds query from validated values only.
func (l *Logs) Query(ctx context.Context, query string, limit int) ([]LogLine, error) {
	form := url.Values{"query": {query}, "limit": {strconv.Itoa(limit)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(l.BaseURL, "/")+"/select/logsql/query", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("logs store: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := l.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("logs store unreachable: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()
	b, err := readLimited(resp.Body, maxLogsBody)
	if err != nil {
		return nil, fmt.Errorf("logs store: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("logs store: %w", statusError(resp, string(b)))
	}
	var out []LogLine
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), maxLogsBody)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			return nil, errors.New("logs store: invalid response")
		}
		str := func(k string) string {
			if s, ok := m[k].(string); ok {
				return s
			}
			return ""
		}
		t, _ := time.Parse(time.RFC3339Nano, str("_time"))
		out = append(out, LogLine{Time: t, Msg: str("_msg"), Pod: str("pod"), Container: str("container")})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("logs store: %w", err)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}
