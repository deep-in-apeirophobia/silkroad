package web

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-platform/panel/internal/source"
)

// The PromQL the panel runs. docs/panel-observability.md ("What the panel
// queries") lists the series these need.
const (
	podNamespaces = `services|agents-main|agents-untrusted|agent-platform|observability`

	qPodMem      = `sum by (namespace, pod) (container_memory_working_set_bytes{namespace=~"` + podNamespaces + `",container!="",container!="POD"})`
	qPodLimit    = `sum by (namespace, pod) (container_spec_memory_limit_bytes{namespace=~"` + podNamespaces + `",container!="",container!="POD"})`
	qPodRestarts = `sum by (namespace, pod) (kube_pod_container_status_restarts_total{namespace=~"` + podNamespaces + `"})`
	qPodReqRate  = `sum by (namespace, pod) (rate(http_requests_total{namespace="services"}[5m]))`
	qPodErrRate  = `sum by (namespace, pod) (rate(http_requests_total{namespace="services",code=~"5.."}[5m]))`

	qNodeMemUsed   = `(sum(node_memory_MemTotal_bytes) - sum(node_memory_MemAvailable_bytes)) or on() sum(container_memory_working_set_bytes{id="/"})`
	qNodeMemTotal  = `sum(node_memory_MemTotal_bytes) or on() sum(machine_memory_bytes)`
	qNodeDiskUsed  = `(sum(node_filesystem_size_bytes{mountpoint="/"}) - sum(node_filesystem_avail_bytes{mountpoint="/"})) or on() max(container_fs_usage_bytes{id="/"})`
	qNodeDiskTotal = `sum(node_filesystem_size_bytes{mountpoint="/"}) or on() max(container_fs_limit_bytes{id="/"})`

	messagesShown = 30
	logTail       = 100
)

// Usage is "used of limit".
type Usage struct {
	Known bool
	Text  string
	Pct   int
	Hot   bool // at or above 85% of the limit
}

func usage(used, limit float64, haveUsed, haveLimit bool) Usage {
	if !haveUsed {
		return Usage{Text: "—"}
	}
	if !haveLimit || limit <= 0 {
		return Usage{Known: true, Text: formatBytes(used) + " / no limit"}
	}
	p := percent(used, limit)
	return Usage{Known: true, Text: fmt.Sprintf("%s / %s", formatBytes(used), formatBytes(limit)), Pct: p, Hot: p >= 85}
}

type NodeView struct {
	Err        string
	Mem, Disk  Usage
	HaveMemory bool
	HaveDisk   bool
}

type ServiceRow struct {
	Name        string
	Href        string // detail page, empty if the name is not a valid service name
	Owner       string
	Status      string
	StatusClass string
	Message     string
	Protected   bool
	Public      bool
	Sleep       bool
	Metrics     bool
	Mem         Usage
	Restarts    string
	Req, Errs   string
	Link        Link
	Image       string
	Size        string
	Updated     Stamp
}

type ServicesView struct {
	Err        string
	MetricsErr string
	Rows       []ServiceRow
	Summary    string
}

type PodRow struct {
	Namespace string
	Pod       string
	Mem       Usage
	Restarts  string
}

type PodsView struct {
	Err  string
	Rows []PodRow
}

type PageRow struct {
	Name, Owner, Size, Files string
	Pinned                   bool
	Expires                  Stamp
	Soon                     bool // expires within 3 days
	Link                     Link
	Published                Stamp
	Shares                   int // active public links
}

type ShareRow struct {
	Page, ID string
	Kind     string // slug or token
	Link     Link   // slug shares only; token URLs are owner-only
	// Status says which version the link serves; StatusClass is ok or warn.
	Status, StatusClass string
	Permanent           bool
	Expires             Stamp
	Soon                bool // expires within 3 days
}

type PagesView struct {
	Err       string
	Rows      []PageRow
	SharesErr string
	Shares    []ShareRow
}

type GrantRow struct{ Channel, To string }

type IdentityRow struct {
	Name, Kind string
	Created    Stamp
	Grants     []GrantRow
}

type IdentitiesView struct {
	Err  string
	Rows []IdentityRow
}

type MessageRow struct {
	Time        Stamp
	Sender      string
	Channel     string
	To          string
	Status      string
	StatusClass string
	Subject     string
	Body        string
	Error       string
}

type MessagesView struct {
	Err  string
	Rows []MessageRow
}

type Overview struct {
	Node       NodeView
	Services   ServicesView
	Agents     PodsView
	Platform   PodsView
	Pages      PagesView
	Identities IdentitiesView
	Messages   MessagesView
}

type LogRow struct {
	Time Stamp
	Pod  string
	Msg  string
}

type ServiceDetail struct {
	Name       string
	Err        string
	Row        *ServiceRow
	Fields     []Field
	Pods       []PodRow
	MetricsErr string
	Logs       []LogRow
	LogsErr    string
	LogsFrom   string
}

type Field struct{ Key, Value string }

// pod is the metrics of one pod.
type pod struct {
	ns, name         string
	mem, limit       float64
	hasMem, hasLimit bool
	restarts         float64
	hasRestarts      bool
	req, errs        float64
	hasReq           bool
}

type podSet struct {
	pods map[string]*pod // namespace/name
	err  error           // memory query failed: pod metrics unavailable
	// restartsKnown is false when kube-state-metrics is absent.
	restartsKnown bool
}

func (s *Server) ctx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, s.timeout)
}

func (s *Server) sourceErr(src string, err error) string {
	s.mSource.Inc(src)
	s.log.Warn("source failed", "source", src, "err", err)
	return text(err.Error(), maxMessage)
}

// podMetrics runs the per-pod queries concurrently. Only the memory query
// is required; the others fill what they can.
func (s *Server) podMetrics(ctx context.Context) podSet {
	queries := []string{qPodMem, qPodLimit, qPodRestarts, qPodReqRate, qPodErrRate}
	res := make([][]source.Sample, len(queries))
	errs := make([]error, len(queries))
	var wg sync.WaitGroup
	for i, q := range queries {
		wg.Go(func() {
			c, cancel := s.ctx(ctx)
			defer cancel()
			res[i], errs[i] = s.metrics.Query(c, q)
		})
	}
	wg.Wait()
	set := podSet{pods: map[string]*pod{}}
	if errs[0] != nil {
		set.err = errs[0]
		return set
	}
	get := func(l map[string]string) *pod {
		ns, name := l["namespace"], l["pod"]
		if ns == "" || name == "" {
			return nil
		}
		k := ns + "/" + name
		p := set.pods[k]
		if p == nil {
			p = &pod{ns: ns, name: name}
			set.pods[k] = p
		}
		return p
	}
	for _, smp := range res[0] {
		if p := get(smp.Labels); p != nil {
			p.mem, p.hasMem = smp.Value, true
		}
	}
	for _, smp := range res[1] {
		if p := set.pods[smp.Labels["namespace"]+"/"+smp.Labels["pod"]]; p != nil {
			p.limit, p.hasLimit = smp.Value, true
		}
	}
	if errs[2] == nil && len(res[2]) > 0 {
		set.restartsKnown = true
		for _, smp := range res[2] {
			if p := set.pods[smp.Labels["namespace"]+"/"+smp.Labels["pod"]]; p != nil {
				p.restarts, p.hasRestarts = smp.Value, true
			}
		}
	}
	// Request and error rates are shown together or not at all: a failed
	// error query must not read as 0% errors.
	if errs[3] == nil && errs[4] == nil {
		for _, smp := range res[3] {
			if p := set.pods[smp.Labels["namespace"]+"/"+smp.Labels["pod"]]; p != nil {
				p.req, p.hasReq = smp.Value, true
			}
		}
		if errs[4] == nil {
			for _, smp := range res[4] {
				if p := set.pods[smp.Labels["namespace"]+"/"+smp.Labels["pod"]]; p != nil {
					p.errs = smp.Value
				}
			}
		}
	}
	return set
}

// deploymentOf maps a Deployment's pod name (<deployment>-<hash>-<id>) to
// the Deployment, which the chart names after the service.
func deploymentOf(podName string) string {
	parts := strings.Split(podName, "-")
	if len(parts) < 3 {
		return ""
	}
	return strings.Join(parts[:len(parts)-2], "-")
}

func (set podSet) forService(name string) []*pod {
	var out []*pod
	for _, p := range set.pods {
		if p.ns == "services" && deploymentOf(p.name) == name {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (set podSet) inNamespaces(ns ...string) []PodRow {
	var rows []PodRow
	for _, p := range set.pods {
		for _, n := range ns {
			if p.ns == n {
				rows = append(rows, set.podRow(p))
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Namespace != rows[j].Namespace {
			return rows[i].Namespace < rows[j].Namespace
		}
		return rows[i].Pod < rows[j].Pod
	})
	return rows
}

func (set podSet) podRow(p *pod) PodRow {
	return PodRow{
		Namespace: text(p.ns, 64),
		Pod:       text(p.name, maxField),
		Mem:       usage(p.mem, p.limit, p.hasMem, p.hasLimit),
		Restarts:  set.restartText(p.restarts, p.hasRestarts),
	}
}

func (set podSet) restartText(n float64, have bool) string {
	if !set.restartsKnown || !have {
		return "—"
	}
	return fmt.Sprintf("%.0f", n)
}

// applyPods fills a service row's metric columns from its pods.
func (set podSet) applyPods(row *ServiceRow, pods []*pod) {
	row.Mem, row.Restarts, row.Req, row.Errs = Usage{Text: "—"}, "—", "", ""
	if set.err != nil || len(pods) == 0 {
		return
	}
	var mem, limit, restarts, req, errs float64
	hasMem, hasLimit, hasRestarts, hasReq := false, true, false, false
	for _, p := range pods {
		mem += p.mem
		hasMem = hasMem || p.hasMem
		limit += p.limit
		hasLimit = hasLimit && p.hasLimit
		restarts += p.restarts
		hasRestarts = hasRestarts || p.hasRestarts
		req += p.req
		errs += p.errs
		hasReq = hasReq || p.hasReq
	}
	row.Mem = usage(mem, limit, hasMem, hasLimit)
	row.Restarts = set.restartText(restarts, hasRestarts)
	if row.Metrics && hasReq {
		row.Req = formatRate(req)
		if req > 0 {
			row.Errs = fmt.Sprintf("%d%%", percent(errs, req))
		} else {
			row.Errs = "0%"
		}
	}
}

var statusClasses = map[string]string{
	"ready": "ok", "sent": "ok",
	"failed":  "bad",
	"pending": "warn", "progressing": "warn", "queued": "warn",
	"sleeping": "muted",
}

func statusClass(s string) string {
	if c, ok := statusClasses[s]; ok {
		return c
	}
	return "warn"
}

func (s *Server) serviceRow(sv source.Service, now time.Time) ServiceRow {
	row := ServiceRow{
		Name:        text(sv.Name, 64),
		Owner:       text(sv.Owner, maxField),
		Status:      text(sv.Status, 32),
		StatusClass: statusClass(sv.Status),
		Message:     text(sv.Message, maxMessage),
		Protected:   sv.Protected,
		Public:      sv.Public,
		Sleep:       sv.Spec.Sleep,
		Metrics:     sv.Spec.Metrics,
		Link:        tailnetLink(sv.URL, s.svcHost),
		Image:       text(sv.Spec.Image, maxField),
		Size:        text(sv.Spec.Size, 16),
		Updated:     stamp(sv.UpdatedAt, now),
	}
	if row.Status == "" {
		row.Status = "unknown"
	}
	if validServiceName(sv.Name) {
		row.Href = "/services/" + sv.Name
	}
	return row
}

func (s *Server) overview(ctx context.Context) *Overview {
	now := s.now()
	ov := &Overview{}
	var (
		wg       sync.WaitGroup
		services []source.Service
		servErr  error
		pages    []source.Page
		pagesErr error
		shares   []source.Share
		shareErr error
		idents   []source.Identity
		identErr error
		grants   []source.Grant
		grantErr error
		msgs     []source.Message
		msgErr   error
		pods     podSet
		node     [4][]source.Sample
		nodeErr  [4]error
	)
	call := func(f func(context.Context)) {
		wg.Go(func() {
			c, cancel := s.ctx(ctx)
			defer cancel()
			f(c)
		})
	}
	call(func(c context.Context) { services, servErr = s.gateway.Services(c) })
	call(func(c context.Context) { pages, pagesErr = s.gateway.Pages(c) })
	call(func(c context.Context) { shares, shareErr = s.gateway.Shares(c) })
	call(func(c context.Context) { idents, identErr = s.gateway.Identities(c) })
	call(func(c context.Context) { grants, grantErr = s.gateway.Grants(c) })
	call(func(c context.Context) { msgs, msgErr = s.gateway.Messages(c, messagesShown) })
	wg.Go(func() { pods = s.podMetrics(ctx) })
	for i, q := range []string{qNodeMemUsed, qNodeMemTotal, qNodeDiskUsed, qNodeDiskTotal} {
		call(func(c context.Context) { node[i], nodeErr[i] = s.metrics.Query(c, q) })
	}
	wg.Wait()

	// Node.
	scalar := func(i int) (float64, bool) {
		if nodeErr[i] != nil || len(node[i]) == 0 {
			return 0, false
		}
		return node[i][0].Value, true
	}
	if err := errors.Join(nodeErr[0], nodeErr[2]); err != nil {
		ov.Node.Err = s.sourceErr("metrics", err)
	} else {
		mu, okU := scalar(0)
		mt, okT := scalar(1)
		du, okDU := scalar(2)
		dt, okDT := scalar(3)
		ov.Node.HaveMemory, ov.Node.HaveDisk = okU, okDU
		ov.Node.Mem = usage(mu, mt, okU, okT)
		ov.Node.Disk = usage(du, dt, okDU, okDT)
		if !okU && !okDU {
			ov.Node.Err = "no node series in the metrics store"
		}
	}

	// Services.
	if servErr != nil {
		ov.Services.Err = s.sourceErr("gateway", servErr)
	} else {
		if pods.err != nil {
			ov.Services.MetricsErr = s.sourceErr("metrics", pods.err)
		}
		counts := map[string]int{}
		for _, sv := range services {
			row := s.serviceRow(sv, now)
			pods.applyPods(&row, pods.forService(sv.Name))
			ov.Services.Rows = append(ov.Services.Rows, row)
			counts[row.StatusClass]++
		}
		sort.SliceStable(ov.Services.Rows, func(i, j int) bool {
			a, b := ov.Services.Rows[i], ov.Services.Rows[j]
			if (a.StatusClass == "bad") != (b.StatusClass == "bad") {
				return a.StatusClass == "bad"
			}
			return a.Name < b.Name
		})
		ov.Services.Summary = fmt.Sprintf("%d services, %d ready, %d failed", len(services), counts["ok"], counts["bad"])
	}

	// Agent environments and platform pods: metrics only.
	if pods.err != nil {
		msg := text(pods.err.Error(), maxMessage)
		ov.Agents.Err, ov.Platform.Err = msg, msg
	} else {
		ov.Agents.Rows = pods.inNamespaces("agents-main", "agents-untrusted")
		ov.Platform.Rows = pods.inNamespaces("agent-platform", "observability")
	}

	// Pages.
	perPage := map[string]int{}
	pageGen := map[string]string{} // only filled when the page list loaded
	for _, p := range pages {
		pageGen[p.Name] = p.Generation
	}
	switch {
	case errors.Is(shareErr, source.ErrNotFound):
		// A gateway without public sharing: nothing to show.
	case shareErr != nil:
		ov.Pages.SharesErr = s.sourceErr("gateway", shareErr)
	default:
		for _, sh := range shares {
			row := ShareRow{Page: text(sh.Page, 64), ID: text(sh.ID, 64), Kind: "token",
				Link: Link{Text: "signed token, owner only"}, Permanent: sh.ExpiresAt == nil}
			if sh.Slug != "" {
				row.Kind = "slug"
				hosts := slices.Clone(s.shareHosts)
				for _, d := range s.shareWildcard {
					hosts = append(hosts, sh.Slug+"."+d)
				}
				row.Link = tailnetLink(sh.URL, hosts...)
			}
			row.Status, row.StatusClass = shareStatus(sh, pageGen, pagesErr == nil)
			if !row.Permanent {
				row.Expires = stamp(*sh.ExpiresAt, now)
				if t, err := time.Parse(time.RFC3339Nano, *sh.ExpiresAt); err == nil && t.Sub(now) < 72*time.Hour {
					row.Soon = true
				}
			}
			perPage[sh.Page]++
			ov.Pages.Shares = append(ov.Pages.Shares, row)
		}
		sort.SliceStable(ov.Pages.Shares, func(i, j int) bool {
			a, b := ov.Pages.Shares[i], ov.Pages.Shares[j]
			if a.Page != b.Page {
				return a.Page < b.Page
			}
			return a.ID < b.ID
		})
	}
	if pagesErr != nil {
		ov.Pages.Err = s.sourceErr("gateway", pagesErr)
	} else {
		for _, p := range pages {
			row := PageRow{
				Name:      text(p.Name, 64),
				Owner:     text(p.Owner, maxField),
				Size:      formatBytes(float64(max(p.Bytes, 0))),
				Files:     fmt.Sprintf("%d", max(p.Files, 0)),
				Pinned:    p.Pinned || p.ExpiresAt == nil,
				Link:      tailnetLink(p.URL, s.pagesHost),
				Published: stamp(p.PublishedAt, now),
				Shares:    perPage[p.Name],
			}
			if !row.Pinned {
				row.Expires = stamp(*p.ExpiresAt, now)
				if t, err := time.Parse(time.RFC3339Nano, *p.ExpiresAt); err == nil && t.Sub(now) < 72*time.Hour {
					row.Soon = true
				}
			}
			ov.Pages.Rows = append(ov.Pages.Rows, row)
		}
		sort.SliceStable(ov.Pages.Rows, func(i, j int) bool { return ov.Pages.Rows[i].Name < ov.Pages.Rows[j].Name })
	}

	// Identities and grants. Grants may name identities that are not listed
	// (sa: identities exist without being created).
	if err := errors.Join(identErr, grantErr); err != nil {
		ov.Identities.Err = s.sourceErr("gateway", err)
	} else {
		byName := map[string]*IdentityRow{}
		var order []string
		add := func(name string) *IdentityRow {
			if r, ok := byName[name]; ok {
				return r
			}
			r := &IdentityRow{Name: text(name, maxField), Kind: "—", Created: Stamp{Rel: "—"}}
			byName[name] = r
			order = append(order, name)
			return r
		}
		for _, id := range idents {
			r := add(id.Name)
			r.Kind = text(id.Kind, 16)
			r.Created = stamp(id.CreatedAt, now)
		}
		for _, g := range grants {
			r := add(g.Identity)
			r.Grants = append(r.Grants, GrantRow{Channel: text(g.Channel, 32), To: text(g.To, maxField)})
		}
		sort.Strings(order)
		for _, n := range order {
			ov.Identities.Rows = append(ov.Identities.Rows, *byName[n])
		}
	}

	// Messages.
	if msgErr != nil {
		if errors.Is(msgErr, source.ErrNotFound) {
			ov.Messages.Err = "this gateway has no GET /v1/messages yet"
			s.mSource.Inc("gateway")
		} else {
			ov.Messages.Err = s.sourceErr("gateway", msgErr)
		}
	} else {
		for i, m := range msgs {
			if i == messagesShown {
				break
			}
			body := text(m.Body, 160)
			if m.BodyTruncated && !strings.HasSuffix(body, "…") {
				body += "…"
			}
			ov.Messages.Rows = append(ov.Messages.Rows, MessageRow{
				Time:        stamp(m.CreatedAt, now),
				Sender:      text(m.Identity, maxField),
				Channel:     text(m.Channel, 32),
				To:          text(m.To, maxField),
				Status:      text(m.Status, 16),
				StatusClass: statusClass(m.Status),
				Subject:     text(m.Subject, 120),
				Body:        body,
				Error:       text(m.Error, maxMessage),
			})
		}
	}
	return ov
}

// serviceDetail loads one service; name is already validated.
func (s *Server) serviceDetail(ctx context.Context, name string) (*ServiceDetail, bool) {
	now := s.now()
	d := &ServiceDetail{Name: name}
	var (
		wg      sync.WaitGroup
		sv      *source.Service
		svErr   error
		pods    podSet
		lines   []source.LogLine
		logsErr error
	)
	wg.Go(func() {
		c, cancel := s.ctx(ctx)
		defer cancel()
		sv, svErr = s.gateway.Service(c, name)
	})
	wg.Go(func() { pods = s.podMetrics(ctx) })
	wg.Go(func() {
		c, cancel := s.ctx(ctx)
		defer cancel()
		// name matches ^[a-z][a-z0-9-]{0,39}$, so it needs no escaping
		// inside the quoted LogsQL literal.
		q := `_time:1d namespace:="services" service:="` + name + `" | sort by (_time desc) | limit ` + fmt.Sprint(logTail)
		lines, logsErr = s.logs.Query(c, q, logTail)
	})
	wg.Wait()

	if svErr != nil {
		if errors.Is(svErr, source.ErrNotFound) {
			return nil, false
		}
		d.Err = s.sourceErr("gateway", svErr)
	} else {
		row := s.serviceRow(*sv, now)
		ps := pods.forService(name)
		pods.applyPods(&row, ps)
		d.Row = &row
		spec := sv.Spec
		d.Fields = []Field{
			{"owner", row.Owner},
			{"image", row.Image},
			{"port", fmt.Sprint(spec.Port)},
			{"size", row.Size},
			{"protected", yesNo(sv.Protected)},
			{"public", yesNo(sv.Public)},
			{"sleep", yesNo(spec.Sleep)},
			{"metrics", yesNo(spec.Metrics)},
			{"database", yesNo(spec.Database)},
			{"volume", orDash(text(spec.Volume, 16))},
			{"health path", orDash(text(spec.HealthPath, maxField))},
			{"secrets", orDash(text(strings.Join(spec.Secrets, ", "), maxField))},
			{"internal url", orDash(text(sv.InternalURL, maxField))},
			{"updated", row.Updated.Rel + " ago"},
		}
		for _, p := range ps {
			d.Pods = append(d.Pods, pods.podRow(p))
		}
	}
	if pods.err != nil {
		d.MetricsErr = s.sourceErr("metrics", pods.err)
	}

	if logsErr == nil {
		d.LogsFrom = "logs store, last 24 hours"
		for _, l := range lines {
			d.Logs = append(d.Logs, LogRow{Time: stampTime(l.Time, now), Pod: text(l.Pod, 80), Msg: logText(l.Msg)})
		}
	} else {
		storeErr := s.sourceErr("logs", logsErr)
		// Fall back to the gateway's view of the current pod.
		c, cancel := s.ctx(ctx)
		raw, err := s.gateway.ServiceLogs(c, name, logTail)
		cancel()
		if err != nil {
			d.LogsErr = "logs store: " + storeErr + "; gateway: " + s.sourceErr("gateway", err)
		} else {
			d.LogsFrom = "gateway, current pod (logs store unavailable: " + storeErr + ")"
			if len(raw) > maxLogText {
				raw = raw[len(raw)-maxLogText:]
			}
			for _, l := range strings.Split(strings.TrimRight(raw, "\n"), "\n") {
				if l != "" {
					d.Logs = append(d.Logs, LogRow{Time: Stamp{Rel: ""}, Msg: logText(l)})
				}
			}
			if len(d.Logs) > logTail {
				d.Logs = d.Logs[len(d.Logs)-logTail:]
			}
		}
	}
	return d, true
}

func stampTime(t time.Time, now time.Time) Stamp {
	if t.IsZero() {
		return Stamp{Rel: "—"}
	}
	return Stamp{Rel: ago(t, now), Abs: t.UTC().Format("2006-01-02 15:04:05Z")}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// shareStatus says which version a listed (so live) share serves. Only a
// share that holds its generation can outlive the page's current version.
func shareStatus(sh source.Share, pageGen map[string]string, pagesKnown bool) (string, string) {
	if !sh.HoldsGeneration {
		return "current version", "ok"
	}
	gen, ok := pageGen[sh.Page]
	switch {
	case !pagesKnown:
		return "held version", ""
	case !ok:
		return "page expired, still serving", "warn"
	case gen != sh.Generation && strings.Contains(sh.Slug, "."):
		return "approved version", "ok" // a user's app stays on it
	case gen != sh.Generation:
		return "old version (republished)", "warn"
	default:
		return "current version", "ok"
	}
}
