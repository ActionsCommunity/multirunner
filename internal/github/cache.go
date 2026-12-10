package github

import (
	"bytes"
	"container/list"
	"io"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultETagMaxEntries    = 512
	defaultETagMaxBodyBytes  = 4 << 20  // 4 MiB per cached response
	defaultETagMaxTotalBytes = 32 << 20 // 32 MiB total across cached responses

	defaultJobCacheTTL          = 60 * time.Second
	defaultJobCacheSettleWindow = 2 * time.Second
	defaultJobCacheMaxEntries   = 1024
)

type etagCacheEntry struct {
	key    string
	etag   string
	header http.Header // immutable once stored
	body   []byte      // immutable once stored
}

// etagTransport wraps an http.RoundTripper to send conditional GET requests
// using If-None-Match. When GitHub replies 304 Not Modified (which costs 0 REST
// rate-limit quota), it synthesizes a 200 OK response from the bounded LRU
// cache while overlaying fresh metadata headers (such as X-RateLimit-*).
type etagTransport struct {
	base          http.RoundTripper
	origin        string
	maxEntries    int
	maxBodyBytes  int64
	maxTotalBytes int64

	mu         sync.Mutex
	entries    map[string]*list.Element
	lru        *list.List
	totalBytes int64
}

func newETagTransport(base http.RoundTripper, origin string) *etagTransport {
	return newETagTransportWithLimits(
		base,
		origin,
		defaultETagMaxEntries,
		defaultETagMaxBodyBytes,
		defaultETagMaxTotalBytes,
	)
}

func newETagTransportWithLimits(base http.RoundTripper, origin string, maxEntries int, maxBodyBytes, maxTotalBytes int64) *etagTransport {
	if maxEntries <= 0 {
		maxEntries = defaultETagMaxEntries
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = defaultETagMaxBodyBytes
	}
	if maxTotalBytes <= 0 {
		maxTotalBytes = defaultETagMaxTotalBytes
	}
	return &etagTransport{
		base:          base,
		origin:        origin,
		maxEntries:    maxEntries,
		maxBodyBytes:  maxBodyBytes,
		maxTotalBytes: maxTotalBytes,
		entries:       make(map[string]*list.Element),
		lru:           list.New(),
	}
}

func (t *etagTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.origin != "" && !sameOrigin(req, t.origin) {
		return t.base.RoundTrip(req)
	}
	if req.Method != http.MethodGet {
		if req.Method != http.MethodHead && req.Method != http.MethodOptions {
			t.evictURL(req.URL.String())
		}
		return t.base.RoundTrip(req)
	}
	if shouldBypassETagCache(req) {
		return t.base.RoundTrip(req)
	}

	key := etagCacheKey(req)
	cached := t.get(key)

	outReq := req
	if cached != nil {
		outReq = req.Clone(req.Context())
		if outReq.Header == nil {
			outReq.Header = make(http.Header)
		}
		outReq.Header.Set("If-None-Match", cached.etag)
	}

	resp, err := t.base.RoundTrip(outReq)
	if err != nil {
		return nil, err
	}

	switch resp.StatusCode {
	case http.StatusNotModified:
		if cached == nil {
			return resp, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()

		merged := merge304Headers(cached.header, resp.Header)
		merged.Set("Content-Length", strconv.Itoa(len(cached.body)))
		merged.Del("Transfer-Encoding")

		updated := cached
		if cacheControlHas(resp.Header.Values("Cache-Control"), "no-store") {
			t.delete(key)
		} else if newETag := strings.TrimSpace(resp.Header.Get("ETag")); newETag != "" && newETag != cached.etag {
			updated = &etagCacheEntry{
				key:    cached.key,
				etag:   newETag,
				header: merged.Clone(),
				body:   cached.body,
			}
			t.replaceIfMatch(cached, updated)
		} else {
			t.putIfAbsent(cached)
		}

		return &http.Response{
			Status:        "200 OK",
			StatusCode:    http.StatusOK,
			Proto:         resp.Proto,
			ProtoMajor:    resp.ProtoMajor,
			ProtoMinor:    resp.ProtoMinor,
			Header:        merged,
			Body:          io.NopCloser(bytes.NewReader(updated.body)),
			ContentLength: int64(len(updated.body)),
			Request:       resp.Request,
		}, nil

	case http.StatusOK:
		etag := strings.TrimSpace(resp.Header.Get("ETag"))
		if etag == "" || cacheControlHas(resp.Header.Values("Cache-Control"), "no-store") {
			t.delete(key)
			return resp, nil
		}
		if resp.ContentLength > t.maxBodyBytes {
			t.delete(key)
			return resp, nil
		}

		buf, readErr := io.ReadAll(io.LimitReader(resp.Body, t.maxBodyBytes+1))
		if readErr != nil {
			_ = resp.Body.Close()
			return nil, readErr
		}
		if int64(len(buf)) > t.maxBodyBytes {
			t.delete(key)
			resp.Body = &prefixReadCloser{
				Reader: io.MultiReader(bytes.NewReader(buf), resp.Body),
				Closer: resp.Body,
			}
			return resp, nil
		}
		_ = resp.Body.Close()

		t.put(&etagCacheEntry{
			key:    key,
			etag:   etag,
			header: resp.Header.Clone(),
			body:   buf,
		})
		resp.Body = io.NopCloser(bytes.NewReader(buf))
		resp.ContentLength = int64(len(buf))
		return resp, nil

	case http.StatusNotFound, http.StatusGone:
		t.delete(key)
		return resp, nil

	default:
		return resp, nil
	}
}

func (t *etagTransport) get(key string) *etagCacheEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	elem, ok := t.entries[key]
	if !ok {
		return nil
	}
	t.lru.MoveToFront(elem)
	return elem.Value.(*etagCacheEntry)
}

func (t *etagTransport) put(entry *etagCacheEntry) {
	size := int64(len(entry.body))
	if size > t.maxBodyBytes || size > t.maxTotalBytes {
		t.delete(entry.key)
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if existing, ok := t.entries[entry.key]; ok {
		old := existing.Value.(*etagCacheEntry)
		t.totalBytes -= int64(len(old.body))
		existing.Value = entry
		t.totalBytes += size
		t.lru.MoveToFront(existing)
	} else {
		elem := t.lru.PushFront(entry)
		t.entries[entry.key] = elem
		t.totalBytes += size
	}
	t.evictLocked()
}

func (t *etagTransport) replaceIfMatch(expected, replacement *etagCacheEntry) {
	size := int64(len(replacement.body))
	if size > t.maxBodyBytes || size > t.maxTotalBytes {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if existing, ok := t.entries[replacement.key]; ok {
		if existing.Value.(*etagCacheEntry) != expected {
			return
		}
		old := existing.Value.(*etagCacheEntry)
		t.totalBytes -= int64(len(old.body))
		existing.Value = replacement
		t.totalBytes += size
		t.lru.MoveToFront(existing)
	} else {
		elem := t.lru.PushFront(replacement)
		t.entries[replacement.key] = elem
		t.totalBytes += size
	}
	t.evictLocked()
}

func (t *etagTransport) putIfAbsent(entry *etagCacheEntry) {
	size := int64(len(entry.body))
	if size > t.maxBodyBytes || size > t.maxTotalBytes {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if existing, ok := t.entries[entry.key]; ok {
		t.lru.MoveToFront(existing)
		return
	}
	elem := t.lru.PushFront(entry)
	t.entries[entry.key] = elem
	t.totalBytes += size
	t.evictLocked()
}

func (t *etagTransport) delete(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	elem, ok := t.entries[key]
	if !ok {
		return
	}
	t.removeElemLocked(elem)
}

func (t *etagTransport) evictURL(rawURL string) {
	prefix := rawURL + "\x00"
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, elem := range t.entries {
		if strings.HasPrefix(k, prefix) {
			t.removeElemLocked(elem)
		}
	}
}

func (t *etagTransport) evictLocked() {
	for t.lru.Len() > t.maxEntries || t.totalBytes > t.maxTotalBytes {
		back := t.lru.Back()
		if back == nil {
			break
		}
		t.removeElemLocked(back)
	}
}

func (t *etagTransport) removeElemLocked(elem *list.Element) {
	entry := elem.Value.(*etagCacheEntry)
	t.totalBytes -= int64(len(entry.body))
	delete(t.entries, entry.key)
	t.lru.Remove(elem)
}

func etagCacheKey(req *http.Request) string {
	return req.URL.String() + "\x00" + req.Header.Get("Accept") + "\x00" + req.Header.Get("Accept-Encoding")
}

func shouldBypassETagCache(req *http.Request) bool {
	if req.Header == nil {
		return false
	}
	if req.Header.Get("If-None-Match") != "" ||
		req.Header.Get("If-Modified-Since") != "" ||
		req.Header.Get("Range") != "" {
		return true
	}
	cc := req.Header.Values("Cache-Control")
	return cacheControlHas(cc, "no-cache") || cacheControlHas(cc, "no-store")
}

func cacheControlHas(values []string, directive string) bool {
	for _, header := range values {
		for _, part := range strings.Split(header, ",") {
			token := strings.TrimSpace(part)
			if eq := strings.IndexByte(token, '='); eq >= 0 {
				token = strings.TrimSpace(token[:eq])
			}
			if strings.EqualFold(token, directive) {
				return true
			}
		}
	}
	return false
}

func merge304Headers(cached, notMod http.Header) http.Header {
	merged := cached.Clone()
	if merged == nil {
		merged = make(http.Header)
	}
	for k, vals := range notMod {
		canon := textproto.CanonicalMIMEHeaderKey(k)
		if shouldOverlay304Header(canon) {
			cp := make([]string, len(vals))
			copy(cp, vals)
			merged[canon] = cp
		}
	}
	return merged
}

func shouldOverlay304Header(canonicalKey string) bool {
	if strings.HasPrefix(canonicalKey, "X-Ratelimit-") {
		return true
	}
	switch canonicalKey {
	case "Date", "Etag", "Cache-Control", "Expires", "Vary",
		"Last-Modified", "Retry-After", "X-Poll-Interval", "X-Github-Request-Id":
		return true
	default:
		return false
	}
}

type prefixReadCloser struct {
	io.Reader
	io.Closer
}

type jobListCacheEntry struct {
	runID     int64
	updatedAt time.Time
	status    string
	expiresAt time.Time
	labels    [][]string // immutable once stored
}

// jobListCache caches queued job label sets per workflow run keyed by
// (runID, run.UpdatedAt, run.Status) with a TTL and bounded LRU size. Its zero
// value is ready to use.
type jobListCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
	entries    map[int64]*list.Element
	lru        *list.List
}

func (c *jobListCache) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *jobListCache) entryTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return defaultJobCacheTTL
}

func (c *jobListCache) capLimit() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultJobCacheMaxEntries
}

func (c *jobListCache) get(runID int64, updatedAt time.Time, status string) ([][]string, bool) {
	if updatedAt.IsZero() {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil, false
	}
	elem, ok := c.entries[runID]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*jobListCacheEntry)
	if !c.nowTime().Before(entry.expiresAt) || !entry.updatedAt.Equal(updatedAt) || entry.status != status {
		c.lru.Remove(elem)
		delete(c.entries, runID)
		return nil, false
	}
	c.lru.MoveToFront(elem)
	return entry.labels, true
}

func (c *jobListCache) put(runID int64, updatedAt time.Time, status string, labels [][]string) {
	if updatedAt.IsZero() {
		return
	}
	// Avoid caching within the same 1-second RFC3339 window as run.UpdatedAt so
	// rapid job transitions sharing that timestamp are revalidated on the next poll.
	now := c.nowTime()
	if now.Sub(updatedAt) < defaultJobCacheSettleWindow {
		return
	}
	cloned := cloneLabelSets(labels)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[int64]*list.Element)
		c.lru = list.New()
	}
	entry := &jobListCacheEntry{
		runID:     runID,
		updatedAt: updatedAt,
		status:    status,
		expiresAt: now.Add(c.entryTTL()),
		labels:    cloned,
	}
	if existing, ok := c.entries[runID]; ok {
		existing.Value = entry
		c.lru.MoveToFront(existing)
	} else {
		elem := c.lru.PushFront(entry)
		c.entries[runID] = elem
	}
	for c.lru.Len() > c.capLimit() {
		back := c.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*jobListCacheEntry)
		delete(c.entries, old.runID)
		c.lru.Remove(back)
	}
}

func (c *jobListCache) prune(active map[int64]struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return
	}
	now := c.nowTime()
	for runID, elem := range c.entries {
		entry := elem.Value.(*jobListCacheEntry)
		if _, ok := active[runID]; !ok || !now.Before(entry.expiresAt) {
			delete(c.entries, runID)
			c.lru.Remove(elem)
		}
	}
}

func cloneLabelSets(in [][]string) [][]string {
	if len(in) == 0 {
		return nil
	}
	out := make([][]string, len(in))
	for i, s := range in {
		out[i] = append([]string(nil), s...)
	}
	return out
}
