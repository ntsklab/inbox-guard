package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStatusStoreRecord(t *testing.T) {
	s := newStatusStore("test")
	now := time.Now()

	s.record(recvEvent{Time: now, Status: eventPassed, Type: "Create", Actor: "https://a.example/users/u", Domain: "a.example"})
	s.record(recvEvent{Time: now, Status: eventBlocked, Type: "Create", Actor: "https://b.example/users/u", Domain: "b.example", Reason: "mentions count=5 max=4"})
	s.record(recvEvent{Time: now, Status: eventBlocked, Type: "Like", Actor: "https://b.example/users/u", Domain: "b.example", Reason: "keyword match=spam"})
	s.record(recvEvent{Time: now, Status: eventError, Path: "/inbox", Reason: "body_too_large"})
	s.record(recvEvent{Time: now, Status: eventCanceled, Path: "/inbox", Reason: "client_canceled"})

	snap := s.snapshot()
	if snap.Total != 5 || snap.Passed != 1 || snap.Blocked != 2 || snap.Errored != 1 || snap.Canceled != 1 {
		t.Fatalf("unexpected totals: %+v", snap)
	}
	if snap.BlockRate != "40.0%" {
		t.Errorf("block rate = %q, want 40.0%%", snap.BlockRate)
	}
	if len(snap.Reasons) != 2 {
		t.Errorf("unexpected reasons: %+v", snap.Reasons)
	}
	seen := map[string]int64{}
	for _, r := range snap.Reasons {
		seen[r.Key] = r.Count
	}
	if seen["mentions"] != 1 || seen["keyword"] != 1 {
		t.Errorf("unexpected reasons: %+v", snap.Reasons)
	}
	if len(snap.Types) != 2 {
		t.Errorf("unexpected types: %+v", snap.Types)
	}
	if len(snap.Domains) != 2 || snap.Domains[0].Key != "b.example" || snap.Domains[0].Count != 2 {
		t.Errorf("unexpected domains: %+v", snap.Domains)
	}
	if len(snap.Recent) != 5 || snap.Recent[0].Status != eventCanceled {
		t.Errorf("recent should be newest first: %+v", snap.Recent)
	}
}

func TestStatusStoreRingAndBounds(t *testing.T) {
	s := newStatusStore("test")
	now := time.Now()

	for i := 0; i < statusRecentLimit+25; i++ {
		s.record(recvEvent{
			Time:   now,
			Status: eventPassed,
			Actor:  fmt.Sprintf("https://host%d.example/users/u", i),
		})
	}
	if len(s.recent) != statusRecentLimit {
		t.Errorf("ring length = %d, want %d", len(s.recent), statusRecentLimit)
	}
	snap := s.snapshot()
	if len(snap.Recent) != statusRecentLimit {
		t.Errorf("snapshot recent = %d, want %d", len(snap.Recent), statusRecentLimit)
	}
	if snap.Recent[0].Actor != fmt.Sprintf("https://host%d.example/users/u", statusRecentLimit+24) {
		t.Errorf("newest event = %q", snap.Recent[0].Actor)
	}

	// A flood of unique actors must not grow the map without bound.
	for i := 0; i < statusMapLimit+500; i++ {
		s.record(recvEvent{Time: now, Status: eventPassed, Actor: fmt.Sprintf("https://unique%d.example/u", i)})
	}
	if len(s.byActor) > statusMapLimit+1 {
		t.Errorf("byActor grew to %d entries", len(s.byActor))
	}
	snap = s.snapshot()
	if len(snap.Actors) != statusTopActors {
		t.Errorf("top actors = %d, want %d", len(snap.Actors), statusTopActors)
	}
}

func TestContentPreview(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"<p>Hello <b>world</b> &amp; friends</p>", "Hello world & friends"},
		{"a < b", "a < b"},
		{"", ""},
	}
	for _, c := range cases {
		if got := contentPreview(c.in, statusPreviewRunes); got != c.want {
			t.Errorf("contentPreview(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	long := strings.Repeat("あ", statusPreviewRunes+10)
	got := contentPreview(long, statusPreviewRunes)
	if len([]rune(got)) != statusPreviewRunes+1 || !strings.HasSuffix(got, "…") {
		t.Errorf("unexpected truncation: %q", got)
	}
}

func TestActorDomain(t *testing.T) {
	cases := map[string]string{
		"https://Mastodon.Example/users/a": "mastodon.example",
		"https://local.example:8443/@a":    "local.example",
		"acct:user@local.example":          "local.example",
		"":                                 "",
		"not-a-url":                        "",
	}
	for in, want := range cases {
		if got := actorDomain(in); got != want {
			t.Errorf("actorDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStatusAccessMiddleware(t *testing.T) {
	allowed := defaultStatusAllowed()
	trusted := defaultTrustedProxies()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := statusAccessMiddleware(allowed, trusted, ok)

	cases := []struct {
		name       string
		remoteAddr string
		xff        string
		want       int
	}{
		{"public client denied", "203.0.113.9:1000", "", http.StatusForbidden},
		{"lan client allowed", "192.168.80.5:1000", "", http.StatusOK},
		{"private client allowed", "10.0.0.5:1000", "", http.StatusOK},
		{"forwarded public client denied", "10.0.0.5:1000", "203.0.113.9", http.StatusForbidden},
		{"forwarded lan client allowed", "10.0.0.5:1000", "192.168.80.5", http.StatusOK},
		{"untrusted peer cannot spoof", "203.0.113.9:1000", "192.168.80.5", http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = c.remoteAddr
			if c.xff != "" {
				req.Header.Set("X-Forwarded-For", c.xff)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d", rec.Code, c.want)
			}
		})
	}

	t.Run("empty allowlist denies everything", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:1000"
		rec := httptest.NewRecorder()
		statusAccessMiddleware(nil, trusted, ok).ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403", rec.Code)
		}
	})
}

func TestStatusPageEscapingAndHeaders(t *testing.T) {
	s := newStatusStore("test")
	s.record(recvEvent{
		Time:    time.Now(),
		Status:  eventBlocked,
		Type:    `Create<script>alert(1)</script>`,
		Actor:   `https://evil.example/<script>alert(2)</script>`,
		Domain:  `evil.example<script>`,
		Reason:  `keyword match=<script>`,
		Preview: `<script>alert(3)</script>`,
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.168.80.5:1234"
	rec := httptest.NewRecorder()

	h := statusAccessMiddleware(defaultStatusAllowed(), defaultTrustedProxies(),
		http.HandlerFunc(s.pageHandler))
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<script>") {
		t.Error("page must not contain an unescaped script tag")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Error("expected escaped content in the page")
	}
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'none'") {
		t.Errorf("missing CSP: %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
}

func TestStatusJSONHandler(t *testing.T) {
	s := newStatusStore("test")
	s.record(recvEvent{Time: time.Now(), Status: eventPassed, Type: "Create", Actor: "https://a.example/u", Domain: "a.example"})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/status.json", nil)
	s.jsonHandler(rec, req)

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	var got statusSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got.Total != 1 || got.Version != "test" {
		t.Errorf("unexpected snapshot: %+v", got)
	}
}

func mkHours(label string, passed, blocked int64) []hourEntry {
	out := make([]hourEntry, statusHours)
	for i := range out {
		out[i] = hourEntry{Label: fmt.Sprintf("%s-%02d", label, i), Passed: passed, Blocked: blocked}
	}
	return out
}

func TestMergeSnapshots(t *testing.T) {
	a := statusSnapshot{
		Version: "t", Pods: 1, Total: 3, Passed: 2, Blocked: 1, Canceled: 1,
		Types:   []countEntry{{Key: "Create", Count: 2}, {Key: "Like", Count: 1}},
		Reasons: []countEntry{{Key: "mentions", Count: 1}},
		Actors:  []countEntry{{Key: "a", Count: 2}, {Key: "b", Count: 1}},
		Domains: []countEntry{{Key: "a.example", Count: 2}},
		Hours:   mkHours("a", 1, 0),
		Recent:  []recentView{{Unix: 100, Time: "newer"}, {Unix: 50, Time: "older"}},
	}
	b := statusSnapshot{
		Version: "t", Pods: 1, Total: 2, Passed: 1, Blocked: 1, Canceled: 2,
		Types:   []countEntry{{Key: "Create", Count: 1}, {Key: "Announce", Count: 1}},
		Reasons: []countEntry{{Key: "keyword", Count: 1}},
		Actors:  []countEntry{{Key: "a", Count: 1}, {Key: "c", Count: 1}},
		Domains: []countEntry{{Key: "b.example", Count: 2}},
		Hours:   mkHours("b", 0, 1),
		Recent:  []recentView{{Unix: 75, Time: "middle"}},
	}

	out := mergeSnapshots([]statusSnapshot{a, b})
	if out.Pods != 2 || out.Total != 5 || out.Passed != 3 || out.Blocked != 2 || out.Canceled != 3 {
		t.Fatalf("unexpected merge: %+v", out)
	}
	if out.BlockRate != "40.0%" {
		t.Errorf("block rate = %q", out.BlockRate)
	}

	types := map[string]int64{}
	for _, e := range out.Types {
		types[e.Key] = e.Count
	}
	if types["Create"] != 3 || types["Like"] != 1 || types["Announce"] != 1 {
		t.Errorf("types not merged: %+v", out.Types)
	}
	if len(out.Reasons) != 2 {
		t.Errorf("reasons not merged: %+v", out.Reasons)
	}
	if out.Actors[0].Key != "a" || out.Actors[0].Count != 3 {
		t.Errorf("actors not merged: %+v", out.Actors)
	}
	if len(out.Hours) != statusHours || out.Hours[0].Passed != 1 || out.Hours[0].Blocked != 1 {
		t.Errorf("hours not merged: %+v", out.Hours[0])
	}
	if len(out.Recent) != 3 || out.Recent[0].Unix != 100 || out.Recent[2].Unix != 50 {
		t.Errorf("recent not merged/sorted: %+v", out.Recent)
	}
	if out.Recent[0].Time != "newer" {
		t.Errorf("unexpected recent order: %+v", out.Recent)
	}
}

func TestMergeRecentLimit(t *testing.T) {
	mk := func(base int64) statusSnapshot {
		var rec []recentView
		for i := int64(0); i < 80; i++ {
			rec = append(rec, recentView{Unix: base + i})
		}
		return statusSnapshot{Recent: rec}
	}
	out := mergeRecent([]statusSnapshot{mk(0), mk(80)})
	if len(out) != statusRecentLimit {
		t.Fatalf("recent = %d, want %d", len(out), statusRecentLimit)
	}
	if out[0].Unix != 159 {
		t.Errorf("newest = %d, want 159", out[0].Unix)
	}
}

func TestServeSnapshotLocalScope(t *testing.T) {
	s := newStatusStore("t")
	s.metricsPort = 9090
	s.record(recvEvent{Time: time.Now(), Status: eventPassed, Type: "Create"})

	req := httptest.NewRequest(http.MethodGet, "/status.json?scope=local", nil)
	snap := s.serveSnapshot(req)
	if snap.Pods != 1 || snap.Total != 1 {
		t.Errorf("local scope should not aggregate: %+v", snap)
	}
}

func TestStatusFragmentHandler(t *testing.T) {
	s := newStatusStore("test")
	s.record(recvEvent{Time: time.Now(), Status: eventPassed, Type: "Create"})

	req := httptest.NewRequest(http.MethodGet, "/?fragment=1", nil)
	rec := httptest.NewRecorder()
	s.pageHandler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<html") || strings.Contains(body, "<body") {
		t.Error("fragment must not contain the page shell")
	}
	if !strings.Contains(body, `id="n-total"`) || !strings.Contains(body, "アクティビティ種別") {
		t.Error("fragment is missing the dashboard content")
	}
}

func TestStatusAssets(t *testing.T) {
	css := httptest.NewRecorder()
	staticCSSHandler(dadsCSS)(css, httptest.NewRequest(http.MethodGet, "/static/dads.css", nil))
	if css.Code != http.StatusOK || !strings.HasPrefix(css.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("dads.css: %d %q", css.Code, css.Header().Get("Content-Type"))
	}
	if !strings.Contains(css.Body.String(), "--color-primitive-blue-50") {
		t.Error("dads.css does not contain the DADS tokens")
	}

	js := httptest.NewRecorder()
	statusJSHandler(js, httptest.NewRequest(http.MethodGet, "/static/status.js", nil))
	if js.Code != http.StatusOK || !strings.HasPrefix(js.Header().Get("Content-Type"), "application/javascript") {
		t.Fatalf("status.js: %d %q", js.Code, js.Header().Get("Content-Type"))
	}
	if !strings.Contains(js.Body.String(), "EventSource") {
		t.Error("status.js does not open an EventSource")
	}
}

func TestStatusEventsHandler(t *testing.T) {
	s := newStatusStore("test")
	srv := httptest.NewServer(http.HandlerFunc(s.eventsHandler))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}

	br := bufio.NewReader(resp.Body)
	readUntil := func(prefix string) string {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read while waiting for %q: %v", prefix, err)
			}
			if strings.HasPrefix(line, prefix) {
				return strings.TrimSpace(line)
			}
		}
	}

	readUntil("event: hello")
	readUntil("data: ")

	s.record(recvEvent{
		Time:    time.Now(),
		Status:  eventBlocked,
		Type:    "Create",
		Actor:   "https://x.example/users/u",
		Domain:  "x.example",
		Reason:  "mentions count=5 max=4",
		Preview: "spam",
	})

	readUntil("event: activity")
	data := readUntil("data: ")
	if !strings.Contains(data, `"status":"blocked"`) || !strings.Contains(data, `"preview":"spam"`) {
		t.Errorf("unexpected activity event: %s", data)
	}
}

func TestAggregateEventsHandler(t *testing.T) {
	agg := newStatusStore("test")
	agg.podName = "pod-a"
	peer := newStatusStore("test")
	peer.podName = "pod-b"

	peerSrv := httptest.NewServer(http.HandlerFunc(peer.localEventsHandler))
	defer peerSrv.Close()
	agg.peerURLs = func() ([]string, error) { return []string{peerSrv.URL}, nil }

	srv := httptest.NewServer(http.HandlerFunc(agg.eventsHandler))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}

	br := bufio.NewReader(resp.Body)
	readUntil := func(prefix string) string {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read while waiting for %q: %v", prefix, err)
			}
			if strings.HasPrefix(line, prefix) {
				return strings.TrimSpace(line)
			}
		}
	}

	readUntil("event: hello")
	hello := readUntil("data: ")
	if !strings.Contains(hello, `"peers":1`) {
		t.Fatalf("hello = %s", hello)
	}

	// Give the peer relay time to connect before publishing.
	time.Sleep(300 * time.Millisecond)

	peer.record(recvEvent{Time: time.Now(), Status: eventBlocked, Type: "Create", Preview: "from peer"})
	readUntil("event: activity")
	data := readUntil("data: ")
	if !strings.Contains(data, "from peer") {
		t.Errorf("peer event was not merged: %s", data)
	}

	agg.record(recvEvent{Time: time.Now(), Status: eventPassed, Type: "Like", Preview: "local"})
	readUntil("event: activity")
	data = readUntil("data: ")
	if !strings.Contains(data, "local") {
		t.Errorf("local event was not merged: %s", data)
	}
}
