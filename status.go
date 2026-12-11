package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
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
	eventPassed   = "passed"
	eventBlocked  = "blocked"
	eventError    = "error"
	eventCanceled = "canceled"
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

	// Peer aggregation: when aggregateDNS is set, the page and the SSE stream
	// merge the local views of every pod behind the headless metrics service.
	aggregateDNS string
	metricsPort  int
	podName      string
	// peerURLs overrides DNS resolution; used by tests and as a seam.
	peerURLs func() ([]string, error)

	total    int64
	passed   int64
	blocked  int64
	errored  int64
	canceled int64

	byType   map[string]int64
	byReason map[string]int64
	byActor  map[string]int64
	byDomain map[string]int64

	recent []recvEvent
	next   int

	// subscribers receive every recorded event for the SSE live tail.
	subscribers map[chan recentView]struct{}

	buckets [statusHours]hourBucket
}

func newStatusStore(version string) *statusStore {
	return &statusStore{
		started:     time.Now(),
		version:     version,
		podName:     localHostname(),
		byType:      make(map[string]int64),
		byReason:    make(map[string]int64),
		byActor:     make(map[string]int64),
		byDomain:    make(map[string]int64),
		subscribers: make(map[chan recentView]struct{}),
	}
}

func localHostname() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "unknown"
	}
	return host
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
	case eventCanceled:
		s.canceled++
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

	// Fan out to SSE clients without ever blocking the request path.
	view := viewOf(e)
	for ch := range s.subscribers {
		select {
		case ch <- view:
		default:
		}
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
	Canceled  int64        `json:"canceled"`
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
		Total:   s.total, Passed: s.passed, Blocked: s.blocked, Errored: s.errored, Canceled: s.canceled,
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
	for i := 0; i < statusHours; i++ {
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
	if len(s.recent) < statusRecentLimit {
		for i := len(s.recent) - 1; i >= 0; i-- {
			snap.Recent = append(snap.Recent, viewOf(s.recent[i]))
		}
	} else {
		for i := 0; i < statusRecentLimit; i++ {
			idx := (s.next - 1 - i + statusRecentLimit*2) % statusRecentLimit
			snap.Recent = append(snap.Recent, viewOf(s.recent[idx]))
		}
	}

	return snap
}

// viewOf converts a stored event into the shape rendered by the page, the JSON
// endpoint and the SSE stream.
func viewOf(e recvEvent) recentView {
	return recentView{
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
	}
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
		"default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")

	snap := s.serveSnapshot(r)
	var err error
	if r.URL.Query().Get("fragment") != "" {
		err = statusTemplate.ExecuteTemplate(w, "content", snap)
	} else {
		err = statusTemplate.Execute(w, snap)
	}
	if err != nil {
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
	if !s.aggregateEnabled() || r.URL.Query().Get("scope") == "local" {
		return s.snapshot()
	}
	return s.aggregate(r.Context())
}

func (s *statusStore) aggregateEnabled() bool {
	return s.aggregateDNS != "" || s.peerURLs != nil
}

// peerBaseURLs returns the base URL of every pod whose local view is merged.
func (s *statusStore) peerBaseURLs() ([]string, error) {
	if s.peerURLs != nil {
		return s.peerURLs()
	}
	ips, err := net.LookupHost(s.aggregateDNS)
	if err != nil {
		return nil, err
	}
	urls := make([]string, 0, len(ips))
	for _, ip := range ips {
		urls = append(urls, "http://"+net.JoinHostPort(ip, strconv.Itoa(s.metricsPort)))
	}
	return urls, nil
}

// aggregate fetches the local snapshot of every pod behind the headless
// metrics service and merges them. A failing peer is skipped; if no peer
// answers, the local snapshot is returned.
func (s *statusStore) aggregate(ctx context.Context) statusSnapshot {
	urls, err := s.peerBaseURLs()
	if err != nil || len(urls) == 0 {
		return s.snapshot()
	}

	client := &http.Client{Timeout: 1500 * time.Millisecond}
	type result struct {
		snap statusSnapshot
		ok   bool
	}
	results := make(chan result, len(urls))
	for _, base := range urls {
		go func(base string) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/status.json?scope=local", nil)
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
		}(base)
	}

	var snaps []statusSnapshot
	for range urls {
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
	out.Total, out.Passed, out.Blocked, out.Errored, out.Canceled = 0, 0, 0, 0, 0
	for _, s := range snaps {
		out.Total += s.Total
		out.Passed += s.Passed
		out.Blocked += s.Blocked
		out.Errored += s.Errored
		out.Canceled += s.Canceled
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

const statusStreamBuffer = 64

//go:embed dads.css
var dadsCSS []byte

//go:embed status.css
var statusCSS []byte

// subscribe registers an SSE listener. The channel is buffered and the
// broadcaster drops events for clients that cannot keep up, so a slow browser
// never blocks the request path.
func (s *statusStore) subscribe() (<-chan recentView, func()) {
	ch := make(chan recentView, statusStreamBuffer)
	s.mu.Lock()
	s.subscribers[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subscribers, ch)
		s.mu.Unlock()
	}
}

// eventsHandler streams the merged feed of every pod. With aggregation
// disabled (or ?scope=local) it streams only this pod.
func (s *statusStore) eventsHandler(w http.ResponseWriter, r *http.Request) {
	if !s.aggregateEnabled() || r.URL.Query().Get("scope") == "local" {
		s.localEventsHandler(w, r)
		return
	}
	s.aggregateEventsHandler(w, r)
}

// localEventsHandler streams this pod's newly recorded activities as
// Server-Sent Events. It is also the peer endpoint used for fan-in.
func (s *statusStore) localEventsHandler(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	ch, unsubscribe := s.subscribe()
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	write := func(format string, args ...any) bool {
		// A stuck client must not hold the goroutine forever.
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	hello, _ := json.Marshal(map[string]any{"pod": s.podName})
	if !write("retry: 5000\n\n") || !write("event: hello\ndata: %s\n\n", hello) {
		return
	}

	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case view := <-ch:
			data, err := json.Marshal(view)
			if err != nil {
				continue
			}
			if !write("event: activity\ndata: %s\n\n", data) {
				return
			}
		case <-ping.C:
			if !write(": ping\n\n") {
				return
			}
		}
	}
}

// aggregateEventsHandler merges this pod's local feed with a stream from every
// peer, so a client sees every inbox arrival exactly once regardless of which
// replica served the request.
func (s *statusStore) aggregateEventsHandler(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	urls, err := s.peerBaseURLs()
	if err != nil || len(urls) == 0 {
		s.localEventsHandler(w, r)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Subscribe before the handshake so no local event is lost.
	events := make(chan []byte, 256)
	local, unsubscribe := s.subscribe()
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	write := func(format string, args ...any) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	hello, _ := json.Marshal(map[string]any{"pod": s.podName, "peers": len(urls)})
	if !write("retry: 5000\n\n") || !write("event: hello\ndata: %s\n\n", hello) {
		return
	}

	// One buffered fan-in channel; a slow browser drops events instead of
	// blocking producers.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case view := <-local:
				data, err := json.Marshal(view)
				if err != nil {
					continue
				}
				select {
				case events <- data:
				default:
				}
			}
		}
	}()

	for _, base := range urls {
		go s.relayPeerEvents(ctx, base, events)
	}

	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case data := <-events:
			if !write("event: activity\ndata: %s\n\n", data) {
				return
			}
		case <-ping.C:
			if !write(": ping\n\n") {
				return
			}
		}
	}
}

var errSelfPeer = errors.New("peer is self")

// relayPeerEvents keeps a peer stream open for the lifetime of the client,
// reconnecting with a bounded backoff.
func (s *statusStore) relayPeerEvents(ctx context.Context, base string, out chan<- []byte) {
	delay := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := s.streamPeerEvents(ctx, base, out)
		if errors.Is(err, errSelfPeer) || ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if delay < 10*time.Second {
			delay *= 2
		}
	}
}

// streamPeerEvents reads one peer's local SSE stream and forwards activity
// payloads. It returns errSelfPeer when the peer turns out to be this pod, so
// the local subscription is not duplicated.
func (s *statusStore) streamPeerEvents(ctx context.Context, base string, out chan<- []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/events?scope=local", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("peer %s: status %d", base, resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	var event string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		case strings.HasPrefix(line, "data: "):
			data := []byte(strings.TrimPrefix(line, "data: "))
			switch event {
			case "hello":
				var hello struct {
					Pod string `json:"pod"`
				}
				if json.Unmarshal(data, &hello) == nil && hello.Pod == s.podName {
					return errSelfPeer
				}
			case "activity":
				select {
				case out <- data:
				default:
				}
			}
		case line == "":
			event = ""
		}
	}
	return scanner.Err()
}

func statusJSHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, statusClientJS)
}

func staticCSSHandler(content []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(content)
	}
}

func statusLabel(status string) string {
	switch status {
	case eventPassed:
		return "通過"
	case eventBlocked:
		return "ブロック"
	case eventError:
		return "エラー"
	case eventCanceled:
		return "キャンセル"
	}
	return status
}

// statusClientJS keeps the live tail and periodically swaps in the aggregated
// fragment. All event fields are inserted with textContent, never as HTML.
const statusClientJS = `(function () {
  "use strict";

  var meta = document.querySelector('meta[http-equiv="refresh"]');
  if (meta) meta.remove();

  var content = document.getElementById("content");
  var labels = { passed: "通過", blocked: "ブロック", error: "エラー", canceled: "キャンセル" };

  function toInt(id) {
    var el = document.getElementById(id);
    if (!el) return 0;
    var n = parseInt(el.textContent.replace(/[^0-9]/g, ""), 10);
    return isNaN(n) ? 0 : n;
  }

  function setInt(id, n) {
    var el = document.getElementById(id);
    if (el) el.textContent = String(n);
  }

  function bump(ev) {
    var total = toInt("n-total") + 1;
    setInt("n-total", total);
    if (ev.status === "passed") setInt("n-passed", toInt("n-passed") + 1);
    else if (ev.status === "blocked") setInt("n-blocked", toInt("n-blocked") + 1);
    else if (ev.status === "canceled") setInt("n-canceled", toInt("n-canceled") + 1);
    else setInt("n-errors", toInt("n-errors") + 1);
    var rate = document.getElementById("n-rate");
    if (rate) {
      var blocked = toInt("n-blocked");
      rate.textContent = total > 0 ? (blocked * 100 / total).toFixed(1) + "%" : "0.0%";
    }
  }

  function cell(cls, text) {
    var td = document.createElement("td");
    if (cls) td.className = cls;
    td.textContent = text;
    return td;
  }

  function prepend(ev) {
    var body = document.querySelector("#recent tbody");
    if (!body) return;
    var empty = body.querySelector(".empty-row");
    if (empty) empty.remove();

    var tr = document.createElement("tr");
    tr.appendChild(cell("mono time", ev.time || ""));
    tr.appendChild(cell(ev.status || "", labels[ev.status] || ev.status || ""));
    tr.appendChild(cell("", ev.type || ""));
    tr.appendChild(cell("mono source", ev.domain || ev.actor || ""));
    tr.appendChild(cell("num hide-sm", String(ev.mentions || 0)));
    tr.appendChild(cell("num hide-sm", String(ev.body_len || 0)));

    var summary = document.createElement("td");
    var preview = document.createElement("span");
    preview.className = "preview";
    preview.textContent = ev.preview || "(本文なし)";
    summary.appendChild(preview);
    if (ev.reason) {
      var reason = document.createElement("span");
      reason.className = "mono blocked";
      reason.textContent = " \u2014 " + ev.reason;
      summary.appendChild(reason);
    }
    tr.appendChild(summary);

    body.insertBefore(tr, body.firstChild);
    while (body.children.length > 100) body.removeChild(body.lastChild);
  }

  function refresh() {
    if (!content) return;
    fetch("/?fragment=1", { cache: "no-store", headers: { "Accept": "text/html" } })
      .then(function (r) {
        if (!r.ok) throw new Error("refresh failed");
        return r.text();
      })
      .then(function (html) { content.innerHTML = html; })
      .catch(function () {});
  }

  if (window.EventSource) {
    var es = new EventSource("/events");
    es.addEventListener("hello", function (e) {
      try {
        var d = JSON.parse(e.data);
        var el = document.getElementById("live-pod");
        if (el) {
          if (d.peers) el.textContent = d.peers + " Pod";
          else if (d.pod) el.textContent = d.pod;
        }
      } catch (err) {}
    });
    es.addEventListener("activity", function (e) {
      try {
        var ev = JSON.parse(e.data);
        prepend(ev);
        bump(ev);
      } catch (err) {}
    });
  }

  setInterval(refresh, 15000);
  document.addEventListener("visibilitychange", function () {
    if (!document.hidden) refresh();
  });
})();
`

const statusContentHTML = `{{define "content"}}
<p class="meta">開始 {{.Started}} ・ 稼働 {{.Uptime}} ・ 現在 {{.Now}} ・ {{.Pods}} Pod</p>

<div class="cards">
  <div class="card"><div class="card-label">受信</div><div class="card-value" id="n-total">{{.Total}}</div></div>
  <div class="card"><div class="card-label">通過</div><div class="card-value passed" id="n-passed">{{.Passed}}</div></div>
  <div class="card"><div class="card-label">ブロック</div><div class="card-value blocked" id="n-blocked">{{.Blocked}}</div></div>
  <div class="card"><div class="card-label">エラー</div><div class="card-value error" id="n-errors">{{.Errored}}</div></div>
  <div class="card"><div class="card-label">キャンセル</div><div class="card-value canceled" id="n-canceled">{{.Canceled}}</div></div>
  <div class="card"><div class="card-label">ブロック率</div><div class="card-value" id="n-rate">{{.BlockRate}}</div></div>
</div>

<h2 class="section-title">最近の受信 <span class="hint">メモリ内 ・ 新しい順</span></h2>
<div class="table-wrap">
<table id="recent">
<thead><tr><th>時刻</th><th>状態</th><th>種別</th><th>送信元</th><th class="num hide-sm">メンション</th><th class="num hide-sm">バイト</th><th>概要</th></tr></thead>
<tbody>
{{range .Recent}}<tr>
<td class="mono time">{{.Time}}</td>
<td class="{{.Status}}">{{label .Status}}</td>
<td>{{.Type}}</td>
<td class="mono source" title="{{.Actor}}">{{if .Domain}}{{.Domain}}{{else}}{{.Actor}}{{end}}</td>
<td class="num hide-sm">{{.Mentions}}</td>
<td class="num hide-sm">{{.BodyLen}}</td>
<td><span class="preview" title="{{.Preview}}">{{if .Preview}}{{.Preview}}{{else}}<span class="empty">(本文なし)</span>{{end}}</span>{{if .Reason}}<span class="mono blocked"> — {{.Reason}}</span>{{end}}</td>
</tr>
{{else}}<tr class="empty-row"><td colspan="7" class="empty">まだ受信していません</td></tr>{{end}}
</tbody>
</table>
</div>

<h2 class="section-title">直近24時間</h2>
<div class="table-wrap">
<table>
<thead><tr><th>時刻</th><th class="num">通過</th><th class="num">ブロック</th><th class="hide-sm">量</th></tr></thead>
<tbody>
{{range .Hours}}<tr><td class="mono time">{{.Label}}</td><td class="num passed">{{.Passed}}</td><td class="num blocked">{{.Blocked}}</td><td class="bar hide-sm">{{.Bar}}</td></tr>{{end}}
</tbody>
</table>
</div>

<div class="grid">
<div>
<h2 class="section-title">アクティビティ種別</h2>
<div class="table-wrap">
<table>
<thead><tr><th>種別</th><th class="num">件数</th><th class="num">割合</th></tr></thead>
<tbody>
{{range .Types}}<tr><td>{{.Key}}</td><td class="num">{{.Count}}</td><td class="num">{{printf "%.1f" .Pct}}%</td></tr>
{{else}}<tr><td colspan="3" class="empty">まだデータがありません</td></tr>{{end}}
</tbody>
</table>
</div>

<h2 class="section-title">ブロック理由</h2>
<div class="table-wrap">
<table>
<thead><tr><th>理由</th><th class="num">件数</th><th class="num">割合</th></tr></thead>
<tbody>
{{range .Reasons}}<tr><td>{{.Key}}</td><td class="num">{{.Count}}</td><td class="num">{{printf "%.1f" .Pct}}%</td></tr>
{{else}}<tr><td colspan="3" class="empty">ブロックはありません</td></tr>{{end}}
</tbody>
</table>
</div>
</div>

<div>
<h2 class="section-title">送信元ドメイン</h2>
<div class="table-wrap">
<table>
<thead><tr><th>ドメイン</th><th class="num">件数</th></tr></thead>
<tbody>
{{range .Domains}}<tr><td class="wrap">{{.Key}}</td><td class="num">{{.Count}}</td></tr>
{{else}}<tr><td colspan="2" class="empty">まだデータがありません</td></tr>{{end}}
</tbody>
</table>
</div>

<h2 class="section-title">アクター</h2>
<div class="table-wrap">
<table>
<thead><tr><th>アクター</th><th class="num">件数</th></tr></thead>
<tbody>
{{range .Actors}}<tr><td class="mono wrap">{{.Key}}</td><td class="num">{{.Count}}</td></tr>
{{else}}<tr><td colspan="2" class="empty">まだデータがありません</td></tr>{{end}}
</tbody>
</table>
</div>
</div>
</div>

{{end}}`

const statusPageHTML = `<!doctype html>
<html lang="ja">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="15">
<title>inbox-guard ステータス</title>
<link rel="stylesheet" href="/static/dads.css">
<link rel="stylesheet" href="/static/status.css">
<script src="/static/status.js" defer></script>
</head>
<body>
<header class="site-header">
  <div class="container header-inner">
    <div class="brand">inbox-guard <span class="version">{{.Version}}</span></div>
    <div class="tools">live: <span id="live-pod" class="mono">-</span> ・ <a href="/status.json">JSON</a> ・ <a href="/metrics">Prometheus</a></div>
  </div>
</header>
<main class="container">
  <h1 class="page-title">受信ステータス</h1>
  <noscript><p class="meta">リアルタイム更新には JavaScript が必要です。このページは 15 秒ごとに自動更新されます。</p></noscript>
  <div id="content">
  {{template "content" .}}
  </div>
</main>
<footer class="site-footer">
  <div class="container">デジタル庁デザインシステム（DADS）v2.18.3 のデザイントークンを使用 ・ inbox-guard</div>
</footer>
</body>
</html>`

var statusTemplate = template.Must(template.New("status").Funcs(template.FuncMap{
	"label": statusLabel,
}).Parse(statusPageHTML + statusContentHTML))
