package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The status page is an operator-facing view of what the inbox has received.
// Everything is kept in memory only, bounded, and never persisted.

const (
	statusRecentLimit  = 100
	statusMapLimit     = 1000
	statusPreviewRunes = 160
	statusTopActors    = 10
	statusTopDomains   = 10
	statusHours        = 24
)

// displayZone is used only for rendering. The scratch image has no tzdata, so
// a fixed zone keeps the output stable without depending on the host.
var displayZone = time.FixedZone("JST", 9*60*60)

const (
	eventPassed  = "passed"
	eventBlocked = "blocked"
	eventError   = "error"
)

type recvEvent struct {
	Time       time.Time `json:"time"`
	Status     string    `json:"status"`
	Type       string    `json:"type"`
	Actor      string    `json:"actor"`
	Domain     string    `json:"domain"`
	Path       string    `json:"path"`
	Reason     string    `json:"reason,omitempty"`
	BodyLen    int       `json:"body_len"`
	Mentions   int       `json:"mentions"`
	APMentions int       `json:"ap_mentions"`
	InReplyTo  string    `json:"in_reply_to,omitempty"`
	Preview    string    `json:"preview,omitempty"`
}

type hourBucket struct {
	hour    int64
	passed  int64
	blocked int64
}

type statusStore struct {
	mu      sync.Mutex
	started time.Time
	version string

	// Peer aggregation: when aggregateDNS is set, the page sums the local
	// snapshots of every pod behind the headless metrics service.
	aggregateDNS string
	metricsPort  int

	total   int64
	passed  int64
	blocked int64
	errored int64

	byType   map[string]int64
	byReason map[string]int64
	byActor  map[string]int64
	byDomain map[string]int64

	recent []recvEvent
	next   int

	buckets [statusHours]hourBucket
}

func newStatusStore(version string) *statusStore {
	return &statusStore{
		started:  time.Now(),
		version:  version,
		byType:   make(map[string]int64),
		byReason: make(map[string]int64),
		byActor:  make(map[string]int64),
		byDomain: make(map[string]int64),
	}
}

// incBounded increments a counter, keeping the map size bounded so a flood of
// unique actors or domains cannot grow memory without limit.
func incBounded(m map[string]int64, key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		key = "(unknown)"
	}
	if _, ok := m[key]; !ok && len(m) >= statusMapLimit {
		key = "(other)"
	}
	m[key]++
}

// reasonKey reduces a filter reason ("mentions count=5 max=4") to its name so
// attacker-controlled values do not become map keys.
func reasonKey(reason string) string {
	if i := strings.IndexByte(reason, ' '); i > 0 {
		return reason[:i]
	}
	return reason
}

func (s *statusStore) record(e recvEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.total++
	switch e.Status {
	case eventPassed:
		s.passed++
	case eventBlocked:
		s.blocked++
	default:
		s.errored++
	}

	// Empty type/actor/domain (e.g. unparseable bodies or transport errors) are
	// not useful in the top lists, so leave them out.
	if e.Type != "" {
		incBounded(s.byType, e.Type)
	}
	if e.Domain != "" {
		incBounded(s.byDomain, e.Domain)
	}
	if e.Actor != "" {
		incBounded(s.byActor, e.Actor)
	}
	if e.Status == eventBlocked {
		incBounded(s.byReason, reasonKey(e.Reason))
	}

	if len(s.recent) < statusRecentLimit {
		s.recent = append(s.recent, e)
	} else {
		s.recent[s.next] = e
		s.next = (s.next + 1) % statusRecentLimit
	}

	h := e.Time.Unix() / 3600
	b := &s.buckets[h%int64(statusHours)]
	if b.hour != h {
		*b = hourBucket{hour: h}
	}
	if e.Status == eventBlocked {
		b.blocked++
	} else if e.Status == eventPassed {
		b.passed++
	}
}

type countEntry struct {
	Key   string  `json:"key"`
	Count int64   `json:"count"`
	Pct   float64 `json:"pct"`
}

type hourEntry struct {
	Label   string `json:"label"`
	Passed  int64  `json:"passed"`
	Blocked int64  `json:"blocked"`
	Bar     string `json:"bar"`
}

type statusSnapshot struct {
	Version   string       `json:"version"`
	Pods      int          `json:"pods"`
	Now       string       `json:"now"`
	Started   string       `json:"started"`
	Uptime    string       `json:"uptime"`
	Total     int64        `json:"total"`
	Passed    int64        `json:"passed"`
	Blocked   int64        `json:"blocked"`
	Errored   int64        `json:"errored"`
	BlockRate string       `json:"block_rate"`
	Types     []countEntry `json:"types"`
	Reasons   []countEntry `json:"block_reasons"`
	Actors    []countEntry `json:"top_actors"`
	Domains   []countEntry `json:"top_domains"`
	Hours     []hourEntry  `json:"last_24h"`
	Recent    []recentView `json:"recent"`
}

type recentView struct {
	Unix     int64  `json:"unix"`
	Time     string `json:"time"`
	Status   string `json:"status"`
	Type     string `json:"type"`
	Actor    string `json:"actor"`
	Domain   string `json:"domain"`
	Path     string `json:"path"`
	Reason   string `json:"reason,omitempty"`
	BodyLen  int    `json:"body_len"`
	Mentions int    `json:"mentions"`
	Preview  string `json:"preview,omitempty"`
}

func topCounts(m map[string]int64, total int64, limit int) []countEntry {
	out := make([]countEntry, 0, len(m))
	for k, v := range m {
		e := countEntry{Key: k, Count: v}
		if total > 0 {
			e.Pct = float64(v) * 100 / float64(total)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (s *statusStore) snapshot() statusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	snap := statusSnapshot{
		Version: s.version,
		Pods:    1,
		Now:     now.In(displayZone).Format("2006-01-02 15:04:05 JST"),
		Started: s.started.In(displayZone).Format("2006-01-02 15:04:05 JST"),
		Uptime:  now.Sub(s.started).Truncate(time.Second).String(),
		Total:   s.total, Passed: s.passed, Blocked: s.blocked, Errored: s.errored,
		Types:   topCounts(s.byType, s.total, 15),
		Reasons: topCounts(s.byReason, s.blocked, 15),
		Actors:  topCounts(s.byActor, s.total, statusTopActors),
		Domains: topCounts(s.byDomain, s.total, statusTopDomains),
	}
	if s.total > 0 {
		snap.BlockRate = fmt.Sprintf("%.1f%%", float64(s.blocked)*100/float64(s.total))
	} else {
		snap.BlockRate = "0.0%"
	}

	// Last 24 hourly buckets, oldest first.
	nowHour := now.Unix() / 3600
	maxTotal := int64(0)
	hours := make([]hourEntry, 0, statusHours)
	for i := statusHours - 1; i >= 0; i-- {
		h := nowHour - int64(i)
		b := s.buckets[h%int64(statusHours)]
		v := int64(0)
		if b.hour == h {
			v = b.passed + b.blocked
		}
		if v > maxTotal {
			maxTotal = v
		}
		hours = append(hours, hourEntry{
			Label:   time.Unix(h*3600, 0).In(displayZone).Format("15:04"),
			Passed:  b.passedIf(h),
			Blocked: b.blockedIf(h),
		})
	}
	for i := range hours {
		v := hours[i].Passed + hours[i].Blocked
		hours[i].Bar = strings.Repeat("▇", barWidth(v, maxTotal))
	}
	snap.Hours = hours

	// Recent events, newest first.
	snap.Recent = make([]recentView, 0, len(s.recent))
	appendEvent := func(e recvEvent) {
		snap.Recent = append(snap.Recent, recentView{
			Unix:     e.Time.Unix(),
			Time:     e.Time.In(displayZone).Format("15:04:05"),
			Status:   e.Status,
			Type:     e.Type,
			Actor:    e.Actor,
			Domain:   e.Domain,
			Path:     e.Path,
			Reason:   e.Reason,
			BodyLen:  e.BodyLen,
			Mentions: e.Mentions,
			Preview:  e.Preview,
		})
	}
	if len(s.recent) < statusRecentLimit {
		for i := len(s.recent) - 1; i >= 0; i-- {
			appendEvent(s.recent[i])
		}
	} else {
		for i := 0; i < statusRecentLimit; i++ {
			idx := (s.next - 1 - i + statusRecentLimit*2) % statusRecentLimit
			appendEvent(s.recent[idx])
		}
	}

	return snap
}

func (b hourBucket) passedIf(h int64) int64 {
	if b.hour == h {
		return b.passed
	}
	return 0
}

func (b hourBucket) blockedIf(h int64) int64 {
	if b.hour == h {
		return b.blocked
	}
	return 0
}

func barWidth(v, max int64) int {
	if v <= 0 || max <= 0 {
		return 0
	}
	n := int(float64(v)/float64(max)*20 + 0.5)
	if n < 1 {
		n = 1
	}
	return n
}

// contentPreview builds a short, plain-text summary of an activity body. The
// full body is never stored; this keeps DMs and PII out of the status page
// except for the first few characters.
func contentPreview(content string, maxRunes int) string {
	text := html.UnescapeString(stripTags(content))
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return string(runes)
}

func actorDomain(actor string) string {
	if actor == "" {
		return ""
	}
	if u, err := url.Parse(actor); err == nil {
		if h := u.Hostname(); h != "" {
			return strings.ToLower(strings.TrimSuffix(h, "."))
		}
		// Opaque URI such as acct:user@host.
		actor = u.Opaque
	}
	if i := strings.LastIndex(actor, "@"); i >= 0 {
		return strings.ToLower(strings.TrimSuffix(actor[i+1:], "."))
	}
	return ""
}

// statusAccessMiddleware restricts the status/metrics listener to the configured
// networks. The client address is taken from the trusted proxy chain, never
// from a header supplied by an untrusted peer.
func statusAccessMiddleware(allowed, trusted []netip.Prefix, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip, ok := resolveClientIP(r, trusted)
		if !ok || !ipTrusted(ip, allowed) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("forbidden\n"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *statusStore) pageHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")

	if err := statusTemplate.Execute(w, s.serveSnapshot(r)); err != nil {
		// The status page must never take the metrics server down.
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func (s *statusStore) jsonHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s.serveSnapshot(r)); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
	}
}

// serveSnapshot returns the aggregate view unless the caller asked for the
// local pod only (?scope=local) or aggregation is disabled.
func (s *statusStore) serveSnapshot(r *http.Request) statusSnapshot {
	if s.aggregateDNS == "" || r.URL.Query().Get("scope") == "local" {
		return s.snapshot()
	}
	return s.aggregate(r.Context())
}

// aggregate fetches the local snapshot of every pod behind the headless
// metrics service and merges them. A failing peer is skipped; if no peer
// answers, the local snapshot is returned.
func (s *statusStore) aggregate(ctx context.Context) statusSnapshot {
	ips, err := net.LookupHost(s.aggregateDNS)
	if err != nil || len(ips) == 0 {
		return s.snapshot()
	}

	client := &http.Client{Timeout: 1500 * time.Millisecond}
	type result struct {
		snap statusSnapshot
		ok   bool
	}
	results := make(chan result, len(ips))
	for _, ip := range ips {
		go func(ip string) {
			host := net.JoinHostPort(ip, strconv.Itoa(s.metricsPort))
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+"/status.json?scope=local", nil)
			if err != nil {
				results <- result{}
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				results <- result{}
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				results <- result{}
				return
			}
			var snap statusSnapshot
			if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&snap); err != nil {
				results <- result{}
				return
			}
			results <- result{snap: snap, ok: true}
		}(ip)
	}

	var snaps []statusSnapshot
	for range ips {
		if r := <-results; r.ok {
			snaps = append(snaps, r.snap)
		}
	}
	if len(snaps) == 0 {
		return s.snapshot()
	}
	return mergeSnapshots(snaps)
}

func mergeSnapshots(snaps []statusSnapshot) statusSnapshot {
	out := snaps[0]
	out.Pods = len(snaps)
	out.Total, out.Passed, out.Blocked, out.Errored = 0, 0, 0, 0
	for _, s := range snaps {
		out.Total += s.Total
		out.Passed += s.Passed
		out.Blocked += s.Blocked
		out.Errored += s.Errored
	}
	if out.Total > 0 {
		out.BlockRate = fmt.Sprintf("%.1f%%", float64(out.Blocked)*100/float64(out.Total))
	} else {
		out.BlockRate = "0.0%"
	}

	out.Types = mergeCounts(snaps, func(s statusSnapshot) []countEntry { return s.Types }, 15, out.Total)
	out.Reasons = mergeCounts(snaps, func(s statusSnapshot) []countEntry { return s.Reasons }, 15, out.Blocked)
	out.Actors = mergeCounts(snaps, func(s statusSnapshot) []countEntry { return s.Actors }, statusTopActors, out.Total)
	out.Domains = mergeCounts(snaps, func(s statusSnapshot) []countEntry { return s.Domains }, statusTopDomains, out.Total)
	out.Hours = mergeHours(snaps)
	out.Recent = mergeRecent(snaps)
	return out
}

func mergeCounts(snaps []statusSnapshot, pick func(statusSnapshot) []countEntry, limit int, base int64) []countEntry {
	sum := make(map[string]int64)
	for _, s := range snaps {
		for _, e := range pick(s) {
			if e.Key != "" {
				sum[e.Key] += e.Count
			}
		}
	}
	out := make([]countEntry, 0, len(sum))
	for k, v := range sum {
		e := countEntry{Key: k, Count: v}
		if base > 0 {
			e.Pct = float64(v) * 100 / float64(base)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func mergeHours(snaps []statusSnapshot) []hourEntry {
	var out []hourEntry
	for _, s := range snaps {
		if len(s.Hours) != statusHours {
			continue
		}
		if out == nil {
			out = make([]hourEntry, statusHours)
			for i := range s.Hours {
				out[i].Label = s.Hours[i].Label
			}
		}
		for i := range out {
			out[i].Passed += s.Hours[i].Passed
			out[i].Blocked += s.Hours[i].Blocked
		}
	}
	if out == nil {
		return nil
	}
	var max int64
	for _, h := range out {
		if v := h.Passed + h.Blocked; v > max {
			max = v
		}
	}
	for i := range out {
		out[i].Bar = strings.Repeat("▇", barWidth(out[i].Passed+out[i].Blocked, max))
	}
	return out
}

func mergeRecent(snaps []statusSnapshot) []recentView {
	var all []recentView
	for _, s := range snaps {
		all = append(all, s.Recent...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Unix > all[j].Unix })
	if len(all) > statusRecentLimit {
		all = all[:statusRecentLimit]
	}
	return all
}

var statusTemplate = template.Must(template.New("status").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="15">
<title>inbox-guard status</title>
<style>
:root{color-scheme:dark}
*{box-sizing:border-box}
body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;margin:0;background:#0f1115;color:#e6e6e6}
main{max-width:1100px;margin:0 auto;padding:24px 16px 48px}
h1{font-size:20px;margin:0 0 4px}
.sub{color:#9aa4b2;font-size:13px;margin-bottom:20px}
a{color:#7cc4ff}
.cards{display:grid;grid-template-columns:repeat(auto-fit,minmax(140px,1fr));gap:12px;margin-bottom:24px}
.card{background:#171a21;border:1px solid #262b36;border-radius:10px;padding:12px 14px}
.card .n{font-size:24px;font-weight:600}
.card .l{color:#9aa4b2;font-size:12px;text-transform:uppercase;letter-spacing:.04em}
h2{font-size:14px;text-transform:uppercase;letter-spacing:.06em;color:#9aa4b2;margin:28px 0 10px}
table{width:100%;border-collapse:collapse;font-size:13px}
th,td{text-align:left;padding:6px 8px;border-bottom:1px solid #232833;vertical-align:top}
th{color:#9aa4b2;font-weight:500}
td.num,th.num{text-align:right;font-variant-numeric:tabular-nums}
.grid{display:grid;grid-template-columns:1fr 1fr;gap:24px}
@media(max-width:760px){.grid{grid-template-columns:1fr}}
.passed{color:#5fd38a}.blocked{color:#ff8b8b}.error{color:#f0c674}
.bar{color:#4b7bec;font-size:11px;letter-spacing:-1px;white-space:nowrap}
.mono{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px}
.preview{color:#c9d1d9;max-width:520px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.empty{color:#6b7480;font-style:italic}
</style>
</head>
<body>
<main>
<h1>inbox-guard <span class="mono">{{.Version}}</span></h1>
<div class="sub">Started {{.Started}} · Uptime {{.Uptime}} · now {{.Now}} · {{.Pods}} pod(s) · auto-refresh 15s ·
<a href="/status.json">JSON</a> · <a href="/metrics">Prometheus</a></div>

<div class="cards">
  <div class="card"><div class="n">{{.Total}}</div><div class="l">POSTs</div></div>
  <div class="card"><div class="n passed">{{.Passed}}</div><div class="l">Passed</div></div>
  <div class="card"><div class="n blocked">{{.Blocked}}</div><div class="l">Blocked</div></div>
  <div class="card"><div class="n error">{{.Errored}}</div><div class="l">Errors</div></div>
  <div class="card"><div class="n">{{.BlockRate}}</div><div class="l">Block rate</div></div>
</div>

<div class="grid">
<div>
<h2>Activity types</h2>
<table>
<tr><th>Type</th><th class="num">Count</th><th class="num">%</th></tr>
{{range .Types}}<tr><td>{{.Key}}</td><td class="num">{{.Count}}</td><td class="num">{{printf "%.1f" .Pct}}</td></tr>
{{else}}<tr><td colspan="3" class="empty">no data yet</td></tr>{{end}}
</table>

<h2>Block reasons</h2>
<table>
<tr><th>Reason</th><th class="num">Count</th><th class="num">%</th></tr>
{{range .Reasons}}<tr><td>{{.Key}}</td><td class="num">{{.Count}}</td><td class="num">{{printf "%.1f" .Pct}}</td></tr>
{{else}}<tr><td colspan="3" class="empty">nothing blocked</td></tr>{{end}}
</table>
</div>

<div>
<h2>Top source domains</h2>
<table>
<tr><th>Domain</th><th class="num">Count</th></tr>
{{range .Domains}}<tr><td>{{.Key}}</td><td class="num">{{.Count}}</td></tr>
{{else}}<tr><td colspan="2" class="empty">no data yet</td></tr>{{end}}
</table>

<h2>Top actors</h2>
<table>
<tr><th>Actor</th><th class="num">Count</th></tr>
{{range .Actors}}<tr><td class="mono">{{.Key}}</td><td class="num">{{.Count}}</td></tr>
{{else}}<tr><td colspan="2" class="empty">no data yet</td></tr>{{end}}
</table>
</div>
</div>

<h2>Last 24 hours</h2>
<table>
<tr><th>Hour</th><th class="num">Passed</th><th class="num">Blocked</th><th>Volume</th></tr>
{{range .Hours}}<tr><td class="mono">{{.Label}}</td><td class="num passed">{{.Passed}}</td><td class="num blocked">{{.Blocked}}</td><td class="bar">{{.Bar}}</td></tr>{{end}}
</table>

<h2>Recent activity (in-memory, newest first)</h2>
<table>
<tr><th>Time</th><th>Status</th><th>Type</th><th>Source</th><th class="num">Mentions</th><th class="num">Bytes</th><th>Summary</th></tr>
{{range .Recent}}<tr>
<td class="mono">{{.Time}}</td>
<td class="{{.Status}}">{{.Status}}</td>
<td>{{.Type}}</td>
<td class="mono">{{if .Domain}}{{.Domain}}{{else}}{{.Actor}}{{end}}</td>
<td class="num">{{.Mentions}}</td>
<td class="num">{{.BodyLen}}</td>
<td><span class="preview" title="{{.Preview}}">{{if .Preview}}{{.Preview}}{{else}}<span class="empty">(no text)</span>{{end}}</span>
{{if .Reason}}<span class="mono blocked"> — {{.Reason}}</span>{{end}}</td>
</tr>
{{else}}<tr><td colspan="7" class="empty">no requests yet</td></tr>{{end}}
</table>
</main>
</body>
</html>
`))
