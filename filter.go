package main

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ntsklab/inbox-guard/filters"
)

type activityTag struct {
	Type string `json:"type"`
	HRef string `json:"href"`
	Name string `json:"name"`
}

// activityType handles the "type" field which can be a string or []string.
type activityType string

func (t *activityType) UnmarshalJSON(data []byte) error {
	var s string
	if json.Unmarshal(data, &s) == nil {
		*t = activityType(s)
		return nil
	}
	var arr []string
	if json.Unmarshal(data, &arr) == nil && len(arr) > 0 {
		*t = activityType(arr[0])
		return nil
	}
	return nil
}

// tagList handles the "tag" field which can be a single object or an array.
type tagList []activityTag

func (tl *tagList) UnmarshalJSON(data []byte) error {
	var arr []activityTag
	if json.Unmarshal(data, &arr) == nil {
		*tl = arr
		return nil
	}
	var single activityTag
	if json.Unmarshal(data, &single) == nil {
		*tl = []activityTag{single}
		return nil
	}
	return nil
}

type activityObject struct {
	Type   activityType    `json:"type"`
	Actor  json.RawMessage `json:"actor"`
	Object json.RawMessage `json:"object"`
	To     json.RawMessage `json:"to"`
	CC     json.RawMessage `json:"cc"`
	BTo    json.RawMessage `json:"bto"`
	BCC    json.RawMessage `json:"bcc"`
}

// payloadDetail holds the fields extracted from an activity's object.
type payloadDetail struct {
	Content    string            `json:"content"`
	ContentMap map[string]string `json:"contentMap"`
	Name       string            `json:"name"`
	Summary    string            `json:"summary"`
	Tag        tagList           `json:"tag"`
	InReplyTo  json.RawMessage   `json:"inReplyTo"`
	To         json.RawMessage   `json:"to"`
	CC         json.RawMessage   `json:"cc"`
	BTo        json.RawMessage   `json:"bto"`
	BCC        json.RawMessage   `json:"bcc"`
}

// text returns the human-readable body of the object, trying content,
// contentMap (all languages, in key order), name, and summary in turn.
// Checking every field avoids blind spots where spam hides in a field the
// filter would otherwise ignore.
func (d payloadDetail) text() string {
	if d.Content != "" {
		return d.Content
	}
	if len(d.ContentMap) > 0 {
		langs := make([]string, 0, len(d.ContentMap))
		for lang := range d.ContentMap {
			langs = append(langs, lang)
		}
		sort.Strings(langs)
		var b strings.Builder
		for _, lang := range langs {
			if d.ContentMap[lang] == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(d.ContentMap[lang])
		}
		if b.Len() > 0 {
			return b.String()
		}
	}
	if d.Name != "" {
		return d.Name
	}
	return d.Summary
}

// payloadInfo is the fully parsed activity payload shared with filters via
// the request context.
type payloadInfo struct {
	Content      string
	Actor        string
	ActType      string
	APMentions   int
	MentionURLs  []string // href of Mention tags
	MentionNames []string // name (acct) of Mention tags
	InReplyTo    string
	ToCC         []string // normalized recipient URLs from to/cc
}

func extractActor(raw json.RawMessage) string {
	return normalizeID(raw)
}

// normalizeID resolves an ActivityStreams link value. Per the ActivityStreams
// vocabulary, actor/inReplyTo/to/cc/tag are all IRI-or-Link properties, so a
// value may be a bare IRI string, an embedded object with "id", or a Link
// object with "href". Arrays are allowed for non-functional properties; the
// first resolvable entry is used.
func normalizeID(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}

	switch raw[0] {
	case '[':
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) != nil {
			return ""
		}
		for _, e := range arr {
			if id := normalizeID(e); id != "" {
				return id
			}
		}
		return ""
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	case '{':
		var obj struct {
			ID   string `json:"id"`
			HRef string `json:"href"`
		}
		if json.Unmarshal(raw, &obj) != nil {
			return ""
		}
		if obj.ID != "" {
			return obj.ID
		}
		return obj.HRef
	}
	return ""
}

// parseRecipients normalizes a to/cc field, which may be an array of strings
// or objects, or a single value. Leading whitespace is tolerated because
// json.RawMessage preserves the raw bytes verbatim.
func parseRecipients(raw json.RawMessage) []string {
	var out []string
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return out
	}
	if raw[0] == '[' {
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) == nil {
			for _, e := range arr {
				if id := normalizeID(e); id != "" {
					out = append(out, id)
				}
			}
		}
		return out
	}
	if id := normalizeID(raw); id != "" {
		out = append(out, id)
	}
	return out
}

// collectMentions records AP Mention tags and their targets.
func collectMentions(tags tagList, info *payloadInfo) {
	for _, t := range tags {
		if t.Type != "Mention" {
			continue
		}
		info.APMentions++
		if t.HRef != "" {
			info.MentionURLs = append(info.MentionURLs, t.HRef)
		}
		if t.Name != "" {
			info.MentionNames = append(info.MentionNames, t.Name)
		}
	}
}

func parsePayload(body []byte) payloadInfo {
	var act activityObject
	if err := json.Unmarshal(body, &act); err != nil {
		return payloadInfo{}
	}

	info := payloadInfo{
		ActType: string(act.Type),
		Actor:   extractActor(act.Actor),
	}

	info.ToCC = append(info.ToCC, parseRecipients(act.To)...)
	info.ToCC = append(info.ToCC, parseRecipients(act.CC)...)
	info.ToCC = append(info.ToCC, parseRecipients(act.BTo)...)
	info.ToCC = append(info.ToCC, parseRecipients(act.BCC)...)

	// Object can be a string (URL), an object, or an array of either.
	var detail payloadDetail
	if obj := bytes.TrimSpace(act.Object); len(obj) > 0 {
		switch obj[0] {
		case '{':
			if err := json.Unmarshal(obj, &detail); err != nil {
				// Malformed object: fall back to zero detail. Filters see no
				// content and the payload still passes size checks before
				// being proxied.
				detail = payloadDetail{}
			}
		case '[':
			// Array: use the first element that is an object with text.
			var arr []json.RawMessage
			if json.Unmarshal(obj, &arr) == nil {
				for _, elem := range arr {
					elem = bytes.TrimSpace(elem)
					if len(elem) > 0 && elem[0] == '{' {
						var d payloadDetail
						if json.Unmarshal(elem, &d) == nil && d.text() != "" {
							detail = d
							break
						}
					}
				}
			}
		}
		// String (URL): no content to extract.
	}

	info.Content = detail.text()
	info.InReplyTo = normalizeID(detail.InReplyTo)
	info.ToCC = append(info.ToCC, parseRecipients(detail.To)...)
	info.ToCC = append(info.ToCC, parseRecipients(detail.CC)...)
	info.ToCC = append(info.ToCC, parseRecipients(detail.BTo)...)
	info.ToCC = append(info.ToCC, parseRecipients(detail.BCC)...)
	collectMentions(detail.Tag, &info)

	// Fallback: the body itself may be a direct object (Note without Create wrapper).
	if info.Content == "" {
		var d payloadDetail
		if err := json.Unmarshal(body, &d); err != nil {
			d = payloadDetail{}
		}
		info.Content = d.text()
		if info.InReplyTo == "" {
			info.InReplyTo = normalizeID(d.InReplyTo)
		}
		if info.APMentions == 0 {
			collectMentions(d.Tag, &info)
		}
		info.ToCC = append(info.ToCC, parseRecipients(d.To)...)
		info.ToCC = append(info.ToCC, parseRecipients(d.CC)...)
		info.ToCC = append(info.ToCC, parseRecipients(d.BTo)...)
		info.ToCC = append(info.ToCC, parseRecipients(d.BCC)...)
	}

	return info
}

// getContent is a convenience wrapper for callers that only need content and actor.
func getContent(body []byte) (string, string) {
	info := parsePayload(body)
	return info.Content, info.Actor
}

// countMentions counts mentions in content.
// Supports Mastodon (h-card) and Misskey (mention) HTML formats,
// as well as plain text @user@domain patterns.
// Class matching is case-insensitive and tolerates single quotes and
// whitespace around "=", so trivial attribute variations cannot evade it.
func countMentions(content string) int {
	// Detect HTML mention patterns: Mastodon uses h-card, Misskey uses mention.
	if n := countMatches(hCardClassRe, content); n > 0 {
		return n
	}
	if n := countMatches(mentionClassRe, content); n > 0 {
		return n
	}
	// Fall back to plain text mention counting.
	return countPlainMentions(content)
}

// countMatches counts non-overlapping matches without retaining them. Using
// FindAllString would allocate a slice proportional to the input size, which
// matters for the largest bodies accepted.
func countMatches(re *regexp.Regexp, s string) int {
	n := 0
	for len(s) > 0 {
		loc := re.FindStringIndex(s)
		if loc == nil {
			break
		}
		n++
		if loc[1] <= loc[0] {
			// Defensive: all patterns are non-empty, but never loop forever.
			if loc[1] >= len(s) {
				break
			}
			s = s[loc[1]+1:]
			continue
		}
		s = s[loc[1]:]
	}
	return n
}

// trimMentionToken strips surrounding punctuation so that mentions wrapped
// in parentheses, quotes, or trailing commas/periods are still counted.
func trimMentionToken(word string) string {
	return strings.Trim(word, ".,;:!?()[]{}<>\"'`")
}

// countPlainMentions counts @user@domain patterns in plain text content.
func countPlainMentions(content string) int {
	count := 0
	for _, word := range strings.Fields(content) {
		w := trimMentionToken(word)
		if strings.Count(w, "@") >= 2 && strings.HasPrefix(w, "@") {
			count++
		}
	}
	return count
}

// nonMentionContent estimates non-mention text length by removing mention
// elements first, then stripping remaining HTML tags and counting runes.
// Mention display text is excluded so that it is not double-counted in the
// ratio denominator of MentionFilter.Check.
func nonMentionContent(content string) int {
	text := mentionAnchorRe.ReplaceAllString(content, " ")
	text = hCardSpanRe.ReplaceAllString(text, " ")
	text = stripTags(text)
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	return utf8.RuneCountInString(text)
}

func stripTags(html string) string {
	var b strings.Builder
	i := 0
	for i < len(html) {
		switch html[i] {
		case '<':
			// Skip to the closing '>'. Without one, the '<' is
			// literal text (e.g. "a < b"), not a tag.
			if j := strings.IndexByte(html[i:], '>'); j >= 0 {
				i += j + 1
				continue
			}
			b.WriteByte(html[i])
			i++
		case '>':
			// A stray '>' outside a tag is literal text.
			b.WriteByte(html[i])
			i++
		default:
			b.WriteByte(html[i])
			i++
		}
	}
	return b.String()
}

// filterChain holds all registered filters.
type filterChain []filters.Filter

// buildFilterChain creates the chain from config.
func buildFilterChain(cfg config) filterChain {
	var chain filterChain

	if cfg.maxMentions > 0 {
		chain = append(chain, &MentionFilter{
			maxMentions: cfg.maxMentions,
			maxRatio:    cfg.maxContentRatio,
			targetMode:  cfg.mentionTarget,
			localDomain: cfg.localDomain,
		})
	}
	if len(cfg.blockKeywords) > 0 {
		chain = append(chain, &KeywordFilter{keywords: cfg.blockKeywords})
	}
	if len(cfg.blockDomains) > 0 {
		chain = append(chain, &DomainFilter{domains: cfg.blockDomains})
	}

	return chain
}

type contextKey string

const payloadKey contextKey = "payload"

// withPayloadInfo attaches the parsed payload to the request context.
func withPayloadInfo(r *http.Request, info payloadInfo) *http.Request {
	ctx := context.WithValue(r.Context(), payloadKey, info)
	return r.WithContext(ctx)
}

// Check runs all filters in sequence. Returns the first blocking reason.
func (fc filterChain) Check(body []byte, r *http.Request) (reason string, blocked bool) {
	if len(fc) == 0 {
		return "", false
	}

	info := parsePayload(body)
	r = withPayloadInfo(r, info)

	for _, f := range fc {
		if reason := f.Check(info.Content, info.Actor, r); reason != "" {
			return reason, true
		}
	}

	return "", false
}

// CheckVerbose runs all filters and returns diagnostic info.
func (fc filterChain) CheckVerbose(body []byte, r *http.Request) (reason string, blocked bool, info payloadInfo) {
	info = parsePayload(body)
	r = withPayloadInfo(r, info)

	if len(fc) == 0 {
		return "", false, info
	}

	for _, f := range fc {
		if reason := f.Check(info.Content, info.Actor, r); reason != "" {
			return reason, true, info
		}
	}

	return "", false, info
}

// ── MentionFilter ──────────────────────────────────────────────────────────

type MentionFilter struct {
	maxMentions int
	maxRatio    float64
	targetMode  string
	localDomain string
}

// minRatioMentions is the minimum mention count for the content-ratio
// check to apply. A single mention is an ordinary reply, never mass-mention
// spam, so exempting it keeps short one-to-one replies ("いいね", "わかる",
// a lone emoji, ...) from being blocked when their non-mention text is only
// a few runes.
const minRatioMentions = 2

func (f *MentionFilter) Check(content, actor string, r *http.Request) string {
	if content == "" {
		return ""
	}

	if !f.appliesTo(r, content) {
		return ""
	}

	// Use whichever is higher: content-based count or AP tag count.
	mentions := countMentions(content)
	if r != nil {
		if info, ok := r.Context().Value(payloadKey).(payloadInfo); ok && info.APMentions > mentions {
			mentions = info.APMentions
		}
	}

	if mentions == 0 {
		return ""
	}

	if mentions > f.maxMentions {
		return filters.Reason("mentions", "count", mentions, "max", f.maxMentions)
	}

	// Check ratio: if mentions dominate the content, it's spam even when the
	// count alone is under the limit. The threshold comes only from config
	// (maxRatio), but the check requires at least minRatioMentions mentions
	// so that short single-mention replies are never blocked.
	if mentions < minRatioMentions {
		return ""
	}
	if f.maxRatio >= 1.0 {
		// 1.0 disables the ratio check; mentionChars/total can never exceed it.
		return ""
	}
	nonMention := nonMentionContent(content)
	mentionChars := mentions * 50
	total := mentionChars + nonMention
	if total > 0 && float64(mentionChars)/float64(total) > f.maxRatio {
		return filters.Reason("content_ratio", "mentions", mentions, "non_mention_chars", nonMention)
	}

	return ""
}

// appliesTo reports whether the mention filter should be enforced for this
// activity based on the configured target mode. Without a target mode or
// local domain it falls back to the legacy "always" behavior.
func (f *MentionFilter) appliesTo(r *http.Request, content string) bool {
	if f.targetMode == "" || f.targetMode == targetAlways || f.localDomain == "" {
		return true
	}

	var info payloadInfo
	if r != nil {
		info, _ = r.Context().Value(payloadKey).(payloadInfo)
	}

	switch f.targetMode {
	case targetMentioned:
		return f.mentionedLocally(info, content)
	case targetInReplyTo:
		return f.inReplyToLocally(info)
	case targetMentionedOrInReplyTo:
		return f.mentionedLocally(info, content) || f.inReplyToLocally(info)
	}
	return true
}

// mentionedLocally reports whether any mention of the payload targets the
// local domain, across AP tags, to/cc recipients, HTML content, and plain text.
func (f *MentionFilter) mentionedLocally(info payloadInfo, content string) bool {
	for _, u := range info.MentionURLs {
		if hostMatches(u, f.localDomain) {
			return true
		}
	}
	for _, n := range info.MentionNames {
		if acctMatches(n, f.localDomain) {
			return true
		}
	}
	for _, u := range info.ToCC {
		if hostMatches(u, f.localDomain) {
			return true
		}
	}
	for _, h := range mentionHrefs(content) {
		if hostMatches(h, f.localDomain) {
			return true
		}
	}
	return plainMentionMatches(content, f.localDomain)
}

// inReplyToLocally reports whether the payload is a reply to a local post.
func (f *MentionFilter) inReplyToLocally(info payloadInfo) bool {
	return info.InReplyTo != "" && hostMatches(info.InReplyTo, f.localDomain)
}

// hostMatches reports whether raw is a URL (or acct URI) whose host equals
// the given domain. Uses exact host equality to avoid substring bypasses.
func hostMatches(raw, domain string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "" && u.Scheme != "" {
		// Opaque URI such as acct:user@domain.
		if i := strings.LastIndex(raw, "@"); i >= 0 {
			host = raw[i+1:]
		}
	}
	if host == "" {
		return false
	}
	host = strings.TrimSuffix(host, ".")
	domain = strings.TrimSuffix(domain, ".")
	return strings.EqualFold(host, domain)
}

// acctMatches reports whether an acct string (@user@domain or user@domain)
// belongs to the given domain. A port on the acct host is ignored, matching
// how normalizeDomain treats LOCAL_DOMAIN.
func acctMatches(acct, domain string) bool {
	acct = strings.TrimPrefix(acct, "@")
	i := strings.LastIndex(acct, "@")
	if i < 0 {
		return false
	}
	host := strings.TrimSuffix(acct[i+1:], ".")
	// Strip a :port suffix. A bare IPv6 literal has multiple colons and is
	// left untouched.
	if strings.Count(host, ":") == 1 {
		if j := strings.LastIndex(host, ":"); j > 0 {
			host = host[:j]
		}
	}
	return strings.EqualFold(host, domain)
}

// plainMentionMatches reports whether content contains a plain text
// @user@domain mention targeting the given domain.
func plainMentionMatches(content, domain string) bool {
	for _, word := range strings.Fields(content) {
		w := trimMentionToken(word)
		if strings.HasPrefix(w, "@") && strings.Count(w, "@") >= 2 && acctMatches(w, domain) {
			return true
		}
	}
	return false
}

var (
	anchorTagRe    = regexp.MustCompile(`(?i)<a\b[^>]*>`)
	attrRe         = regexp.MustCompile(`([a-zA-Z-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	contentURLRe   = regexp.MustCompile(`(?i)https?://[^\s"'<>()]+`)
	hCardClassRe   = regexp.MustCompile(`(?i)class\s*=\s*["'][^"']*h-card[^"']*["']`)
	mentionClassRe = regexp.MustCompile(`(?i)class\s*=\s*["'][^"']*mention[^"']*["']`)
	// mentionAnchorRe matches a full <a>...</a> mention link so its display
	// text can be excluded from non-mention length measurements.
	mentionAnchorRe = regexp.MustCompile(`(?i)<a\b[^>]*class\s*=\s*["'][^"']*mention[^"']*["'][^>]*>.*?</a>`)
	// hCardSpanRe matches a full h-card wrapper (Mastodon format).
	hCardSpanRe = regexp.MustCompile(`(?i)<[a-z]+\b[^>]*class\s*=\s*["'][^"']*h-card[^"']*["'][^>]*>.*?</[a-z]+>`)
)

// mentionHrefs extracts the href of every <a> tag whose class contains
// "mention" (Mastodon: "u-url mention", Misskey: "mention").
// Attribute parsing supports both single and double quotes, and the class
// check is case-insensitive.
func mentionHrefs(content string) []string {
	var hrefs []string
	for _, tag := range anchorTagRe.FindAllString(content, -1) {
		attrs := make(map[string]string)
		for _, m := range attrRe.FindAllStringSubmatch(tag, -1) {
			v := m[2]
			if m[3] != "" {
				v = m[3]
			}
			attrs[strings.ToLower(m[1])] = v
		}
		if !strings.Contains(strings.ToLower(attrs["class"]), "mention") {
			continue
		}
		if href := attrs["href"]; href != "" {
			hrefs = append(hrefs, href)
		}
	}
	return hrefs
}

// ── KeywordFilter ──────────────────────────────────────────────────────────

type KeywordFilter struct {
	keywords []string
}

func (f *KeywordFilter) Check(content, actor string, r *http.Request) string {
	if content == "" {
		return ""
	}
	// HTML arrives with entities encoded; match against the decoded text so
	// entity-obfuscated keywords cannot bypass the filter.
	lower := strings.ToLower(html.UnescapeString(content))
	for _, kw := range f.keywords {
		if strings.Contains(lower, strings.ToLower(kw)) {
			return filters.Reason("keyword", "match", kw)
		}
	}
	return ""
}

// ── DomainFilter ────────────────────────────────────────────────────────────

type DomainFilter struct {
	domains []string
}

func (f *DomainFilter) Check(content, actor string, r *http.Request) string {
	for _, d := range f.domains {
		if hostMatches(actor, d) {
			return filters.Reason("domain", "domain", d, "actor", actor)
		}
	}
	if content != "" {
		// Decode HTML entities once so "spam&#46;example.com" is matched the
		// same way the keyword filter treats entity-obfuscated text.
		decoded := html.UnescapeString(content)
		for _, d := range f.domains {
			if domainInContent(decoded, d) {
				return filters.Reason("domain_in_content", "domain", d)
			}
		}
	}
	return ""
}

// domainInContent reports whether content references the given domain as an
// exact host: either in a URL, as a bare domain token, or as the domain part
// of an @user@domain mention. Substring matching is deliberately avoided so
// that e.g. notspam.example.com does not match spam.example.com.
func domainInContent(content, domain string) bool {
	domain = strings.TrimSuffix(domain, ".")
	for _, raw := range contentURLRe.FindAllString(content, -1) {
		raw = strings.TrimRight(raw, ".,;:!?")
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			if strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), domain) {
				return true
			}
		}
	}
	for _, tok := range strings.Fields(content) {
		t := strings.Trim(tok, ".,;:!?()[]{}<>\"'`")
		if t == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSuffix(t, "."), domain) {
			return true
		}
		if i := strings.LastIndex(t, "@"); i >= 0 {
			if host := strings.Trim(t[i+1:], ".,;:!?()[]{}<>\"'`"); strings.EqualFold(strings.TrimSuffix(host, "."), domain) {
				return true
			}
		}
	}
	return false
}
