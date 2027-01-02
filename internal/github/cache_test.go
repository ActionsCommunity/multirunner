package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v88/github"

	"github.com/GerardSmit/multirunner/internal/config"
)

func newETagTestClient(t *testing.T, server *httptest.Server, scope config.Scope, owner, repo string) (*Client, *etagTransport) {
	t.Helper()
	tr := newETagTransport(http.DefaultTransport, originOf(t, server.URL))
	baseURL := server.URL + "/"
	ghc, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: tr}), github.WithURLs(&baseURL, nil))
	if err != nil {
		t.Fatal(err)
	}
	return &Client{gh: ghc, scope: scope, owner: owner, repo: repo}, tr
}

func TestETagTransport_ConditionalGetAnd304Hit(t *testing.T) {
	var (
		mu         sync.Mutex
		version    = 1
		gotIfNone  []string
		statusSent []int
		requestSeq int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		v := version
		requestSeq++
		seq := requestSeq
		gotIfNone = append(gotIfNone, r.Header.Get("If-None-Match"))
		mu.Unlock()

		etag := fmt.Sprintf(`W/"v%d"`, v)
		w.Header().Set("X-GitHub-Request-Id", fmt.Sprintf("req-%d", seq))
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", 5000-v))
		if r.Header.Get("If-None-Match") == etag {
			mu.Lock()
			statusSent = append(statusSent, http.StatusNotModified)
			mu.Unlock()
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		mu.Lock()
		statusSent = append(statusSent, http.StatusOK)
		mu.Unlock()
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", `<https://example.invalid/page=2>; rel="next"`)
		_, _ = fmt.Fprintf(w, `{"version":%d}`, v)
	}))
	defer srv.Close()

	tr := newETagTransport(http.DefaultTransport, originOf(t, srv.URL))
	client := &http.Client{Transport: tr}

	readResp := func() (string, http.Header) {
		t.Helper()
		resp, err := client.Get(srv.URL + "/items")
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return string(body), resp.Header
	}

	// 1st GET: cache miss -> 200 OK.
	body1, hdr1 := readResp()
	if body1 != `{"version":1}` {
		t.Fatalf("body1 = %q", body1)
	}
	if hdr1.Get("X-GitHub-Request-Id") != "req-1" {
		t.Fatalf("req1 id = %q", hdr1.Get("X-GitHub-Request-Id"))
	}

	// 2nd GET: sends If-None-Match -> server returns 304 -> synthesized 200 OK
	// with cached body, preserved Link header, and fresh 304 metadata headers.
	body2, hdr2 := readResp()
	if body2 != `{"version":1}` {
		t.Fatalf("body2 = %q, want cached v1", body2)
	}
	if hdr2.Get("Link") != `<https://example.invalid/page=2>; rel="next"` {
		t.Fatalf("Link header lost on 304: %q", hdr2.Get("Link"))
	}
	if hdr2.Get("X-GitHub-Request-Id") != "req-2" {
		t.Fatalf("304 metadata header not overlaid: got %q, want req-2", hdr2.Get("X-GitHub-Request-Id"))
	}

	// Server updates resource -> 3rd GET sends v1 ETag -> 200 OK with v2.
	mu.Lock()
	version = 2
	mu.Unlock()
	body3, _ := readResp()
	if body3 != `{"version":2}` {
		t.Fatalf("body3 = %q, want v2", body3)
	}

	// 4th GET sends v2 ETag -> 304 -> cached v2 body.
	body4, hdr4 := readResp()
	if body4 != `{"version":2}` {
		t.Fatalf("body4 = %q, want cached v2", body4)
	}
	if hdr4.Get("X-RateLimit-Remaining") != "4998" {
		t.Fatalf("X-RateLimit-Remaining = %q, want 4998", hdr4.Get("X-RateLimit-Remaining"))
	}

	wantIfNone := []string{"", `W/"v1"`, `W/"v1"`, `W/"v2"`}
	wantStatus := []int{http.StatusOK, http.StatusNotModified, http.StatusOK, http.StatusNotModified}
	mu.Lock()
	defer mu.Unlock()
	for i := range wantIfNone {
		if gotIfNone[i] != wantIfNone[i] {
			t.Errorf("call %d If-None-Match = %q, want %q", i+1, gotIfNone[i], wantIfNone[i])
		}
		if statusSent[i] != wantStatus[i] {
			t.Errorf("call %d server status = %d, want %d", i+1, statusSent[i], wantStatus[i])
		}
	}
}

func TestETagTransport_304OverlaysAndPersistsLinkHeader(t *testing.T) {
	var call atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := call.Add(1)
		w.Header().Set("ETag", `W/"same"`)
		switch n {
		case 1:
			w.Header().Set("Link", `<https://example.invalid/page=2>; rel="next"`)
			_, _ = io.WriteString(w, `{"items":[1]}`)
		case 2:
			// 304 with updated Link header and unchanged ETag.
			w.Header().Set("Link", `<https://example.invalid/page=3>; rel="next"`)
			w.WriteHeader(http.StatusNotModified)
		case 3:
			// Subsequent 304 omitting Link must retain the persisted updated Link.
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer srv.Close()

	tr := newETagTransport(http.DefaultTransport, originOf(t, srv.URL))
	client := &http.Client{Transport: tr}

	getLink := func() string {
		t.Helper()
		resp, err := client.Get(srv.URL + "/paged")
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		return resp.Header.Get("Link")
	}

	if got := getLink(); got != `<https://example.invalid/page=2>; rel="next"` {
		t.Fatalf("call 1 Link = %q", got)
	}
	if got := getLink(); got != `<https://example.invalid/page=3>; rel="next"` {
		t.Fatalf("call 2 Link = %q, want updated page=3 link from 304", got)
	}
	if got := getLink(); got != `<https://example.invalid/page=3>; rel="next"` {
		t.Fatalf("call 3 Link = %q, want persisted page=3 link on subsequent 304", got)
	}
}

func TestETagTransport_InvalidationAndBypass(t *testing.T) {
	var mode atomic.Int32 // 0=200+etag, 1=200 no etag, 2=404, 3=oversized
	var lastIfNone atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastIfNone.Store(r.Header.Get("If-None-Match"))
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		switch mode.Load() {
		case 0:
			w.Header().Set("ETag", `"e1"`)
			_, _ = io.WriteString(w, "ok")
		case 1:
			_, _ = io.WriteString(w, "no-etag")
		case 2:
			http.NotFound(w, r)
		case 3:
			w.Header().Set("ETag", `"big"`)
			_, _ = io.WriteString(w, strings.Repeat("x", 128))
		}
	}))
	defer srv.Close()

	tr := newETagTransportWithLimits(http.DefaultTransport, originOf(t, srv.URL), 16, 32, 256)
	client := &http.Client{Transport: tr}

	doGet := func(modify func(*http.Request)) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/res", nil)
		if err != nil {
			t.Fatal(err)
		}
		if modify != nil {
			modify(req)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(b)
	}

	// Prime cache.
	doGet(nil)

	// Explicit Cache-Control: no-cache bypasses cache and sends no If-None-Match.
	doGet(func(r *http.Request) { r.Header.Set("Cache-Control", "no-cache") })
	if got := lastIfNone.Load().(string); got != "" {
		t.Fatalf("no-cache request sent If-None-Match = %q", got)
	}

	// Explicit caller If-None-Match is preserved verbatim.
	doGet(func(r *http.Request) { r.Header.Set("If-None-Match", `"caller"`) })
	if got := lastIfNone.Load().(string); got != `"caller"` {
		t.Fatalf("caller If-None-Match = %q, want \"caller\"", got)
	}

	// 200 without ETag evicts previous entry.
	mode.Store(1)
	_, body := doGet(nil)
	if body != "no-etag" {
		t.Fatalf("body = %q, want no-etag", body)
	}
	mode.Store(0)
	doGet(nil)
	if got := lastIfNone.Load().(string); got != "" {
		t.Fatalf("stale ETag survived 200-without-ETag: %q", got)
	}

	// 404 evicts cached entry.
	mode.Store(2)
	resp, _ := doGet(nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	mode.Store(0)
	doGet(nil)
	if got := lastIfNone.Load().(string); got != "" {
		t.Fatalf("stale ETag survived 404: %q", got)
	}

	// DELETE evicts cached entry for that URL.
	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/res", nil)
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	doGet(nil)
	if got := lastIfNone.Load().(string); got != "" {
		t.Fatalf("stale ETag survived DELETE: %q", got)
	}

	// Oversized response (> maxBodyBytes) streams full body without caching.
	mode.Store(3)
	_, bigBody := doGet(nil)
	if len(bigBody) != 128 {
		t.Fatalf("oversized body len = %d, want 128", len(bigBody))
	}
	mode.Store(0)
	doGet(nil)
	if got := lastIfNone.Load().(string); got != "" {
		t.Fatalf("oversized response should not have been cached, sent If-None-Match = %q", got)
	}
}

func TestETagTransport_BoundedLRUEviction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"`+r.URL.Path+`"`)
		_, _ = io.WriteString(w, strings.Repeat("a", 15))
	}))
	defer srv.Close()

	// maxEntries=2 and maxTotalBytes=30 allows at most 2 entries of 15 bytes each.
	tr := newETagTransportWithLimits(http.DefaultTransport, originOf(t, srv.URL), 2, 64, 30)
	client := &http.Client{Transport: tr}

	fetch := func(path string) {
		t.Helper()
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	fetch("/one")
	fetch("/two")
	// Touch /one so /two becomes least recently used.
	fetch("/one")
	fetch("/three")

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if got := len(tr.entries); got > 2 {
		t.Fatalf("entries = %d, want <= 2", got)
	}
	if tr.totalBytes > 30 {
		t.Fatalf("totalBytes = %d, want <= 30", tr.totalBytes)
	}
	has := func(path string) bool {
		for k := range tr.entries {
			if strings.HasPrefix(k, srv.URL+path+"\x00") {
				return true
			}
		}
		return false
	}
	if !has("/one") || !has("/three") || has("/two") {
		t.Fatalf("unexpected LRU contents: one=%v two=%v three=%v", has("/one"), has("/two"), has("/three"))
	}
}

func TestQueuedWorkflowJobs_ETagAndJobListCaching(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := t0.Add(10 * time.Second)

	type runState struct {
		id        int64
		status    string
		updatedAt time.Time
		jobs      []map[string]any
		jobsETag  string
	}

	var (
		mu       sync.Mutex
		runsETag = `"runs-v1"`
		runs     = map[int64]*runState{
			101: {
				id: 101, status: "queued", updatedAt: t0,
				jobs:     []map[string]any{{"status": "queued", "labels": []string{"self-hosted", "linux"}}},
				jobsETag: `"jobs-101-v1"`,
			},
			102: {
				id: 102, status: "in_progress", updatedAt: t0,
				jobs:     []map[string]any{{"status": "in_progress", "labels": []string{"self-hosted", "linux"}}},
				jobsETag: `"jobs-102-v1"`,
			},
		}
		run200Calls int
		run304Calls int
		job200Calls int
		job304Calls int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/repos/octo/hello/actions/runs":
			status := r.URL.Query().Get("status")
			etag := runsETag + "-" + status
			if r.Header.Get("If-None-Match") == etag {
				run304Calls++
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			run200Calls++
			var matching []map[string]any
			for _, rs := range runs {
				if rs.status == status {
					matching = append(matching, map[string]any{
						"id":               rs.id,
						"path":             ".github/workflows/ci.yml",
						"event":            "push",
						"head_branch":      "main",
						"status":           rs.status,
						"updated_at":       rs.updatedAt.Format(time.RFC3339),
						"triggering_actor": map[string]any{"login": "octocat"},
					})
				}
			}
			w.Header().Set("ETag", etag)
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": matching})

		case "/repos/octo/hello/actions/runs/101/jobs", "/repos/octo/hello/actions/runs/102/jobs":
			var id int64 = 101
			if strings.Contains(r.URL.Path, "/102/") {
				id = 102
			}
			rs := runs[id]
			if r.Header.Get("If-None-Match") == rs.jobsETag {
				job304Calls++
				w.Header().Set("ETag", rs.jobsETag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			job200Calls++
			w.Header().Set("ETag", rs.jobsETag)
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": rs.jobs})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, _ := newETagTestClient(t, srv, config.ScopeRepo, "octo", "hello")
	c.jobCache.now = func() time.Time { return now }
	c.jobCache.ttl = 5 * time.Minute

	resetCounts := func() (r200, r304, j200, j304 int) {
		mu.Lock()
		defer mu.Unlock()
		r200, r304, j200, j304 = run200Calls, run304Calls, job200Calls, job304Calls
		run200Calls, run304Calls, job200Calls, job304Calls = 0, 0, 0, 0
		return
	}

	// Poll 1 (cold): 3 run 200s + 2 job 200s.
	jobs, err := c.QueuedWorkflowJobs(context.Background())
	if err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	if len(jobs) != 1 || jobs[0].Labels[1] != "linux" {
		t.Fatalf("poll 1 jobs = %#v", jobs)
	}
	r200, r304, j200, j304 := resetCounts()
	if r200 != 3 || r304 != 0 || j200 != 2 || j304 != 0 {
		t.Fatalf("poll 1 counts = (%d,%d,%d,%d), want (3,0,2,0)", r200, r304, j200, j304)
	}

	// Poll 2 (unchanged within TTL): 3 run 304s, 0 job HTTP requests at all
	// (including the in_progress run that had 0 queued jobs).
	now = now.Add(30 * time.Second)
	jobs, err = c.QueuedWorkflowJobs(context.Background())
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if len(jobs) != 1 || jobs[0].Labels[1] != "linux" || jobs[0].Actor != "octocat" {
		t.Fatalf("poll 2 jobs = %#v", jobs)
	}
	r200, r304, j200, j304 = resetCounts()
	if r200 != 0 || r304 != 3 || j200 != 0 || j304 != 0 {
		t.Fatalf("poll 2 counts = (%d,%d,%d,%d), want (0,3,0,0)", r200, r304, j200, j304)
	}

	// Poll 3 (run 101 UpdatedAt advances and gains a second queued job; run 102 unchanged):
	// Only run 101 re-fetches jobs; run 102 stays a job-cache hit.
	now = t0.Add(65 * time.Second)
	mu.Lock()
	runsETag = `"runs-v2"`
	runs[101].updatedAt = t0.Add(time.Minute)
	runs[101].jobsETag = `"jobs-101-v2"`
	runs[101].jobs = []map[string]any{
		{"status": "queued", "labels": []string{"self-hosted", "linux"}},
		{"status": "queued", "labels": []string{"self-hosted", "windows"}},
	}
	mu.Unlock()

	jobs, err = c.QueuedWorkflowJobs(context.Background())
	if err != nil {
		t.Fatalf("poll 3: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("poll 3 jobs = %#v, want 2", jobs)
	}
	r200, r304, j200, j304 = resetCounts()
	if r200 != 3 || r304 != 0 || j200 != 1 || j304 != 0 {
		t.Fatalf("poll 3 counts = (%d,%d,%d,%d), want (3,0,1,0)", r200, r304, j200, j304)
	}

	// Poll 4 (same-second status transition queued -> in_progress on run 101 without UpdatedAt change):
	// Status mismatch invalidates run 101's job-cache entry; ETag still returns 304 since jobs didn't change.
	mu.Lock()
	runsETag = `"runs-v3"`
	runs[101].status = "in_progress"
	mu.Unlock()

	jobs, err = c.QueuedWorkflowJobs(context.Background())
	if err != nil {
		t.Fatalf("poll 4: %v", err)
	}
	if len(jobs) != 2 || jobs[0].Status != "in_progress" {
		t.Fatalf("poll 4 jobs = %#v", jobs)
	}
	r200, r304, j200, j304 = resetCounts()
	if r200 != 3 || r304 != 0 || j200 != 0 || j304 != 1 {
		t.Fatalf("poll 4 counts = (%d,%d,%d,%d), want (3,0,0,1)", r200, r304, j200, j304)
	}

	// Poll 5 (advance clock past 5m TTL): job cache expires, both runs revalidate via ETag 304 (0 quota!).
	now = now.Add(6 * time.Minute)
	jobs, err = c.QueuedWorkflowJobs(context.Background())
	if err != nil {
		t.Fatalf("poll 5: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("poll 5 jobs = %#v", jobs)
	}
	r200, r304, j200, j304 = resetCounts()
	if r200 != 0 || r304 != 3 || j200 != 0 || j304 != 2 {
		t.Fatalf("poll 5 counts = (%d,%d,%d,%d), want (0,3,0,2)", r200, r304, j200, j304)
	}

	// Poll 6 (immediately after TTL refresh): job cache is hot again -> 0 job HTTP requests.
	now = now.Add(30 * time.Second)
	if _, err := c.QueuedWorkflowJobs(context.Background()); err != nil {
		t.Fatalf("poll 6: %v", err)
	}
	r200, r304, j200, j304 = resetCounts()
	if r200 != 0 || r304 != 3 || j200 != 0 || j304 != 0 {
		t.Fatalf("poll 6 counts = (%d,%d,%d,%d), want (0,3,0,0)", r200, r304, j200, j304)
	}

	// Poll 7 (run 102 completes and disappears): pruned from jobCache.
	mu.Lock()
	runsETag = `"runs-v4"`
	delete(runs, 102)
	mu.Unlock()
	if _, err := c.QueuedWorkflowJobs(context.Background()); err != nil {
		t.Fatalf("poll 7: %v", err)
	}
	c.jobCache.mu.Lock()
	_, stillCached := c.jobCache.entries[102]
	c.jobCache.mu.Unlock()
	if stillCached {
		t.Fatal("completed run 102 was not pruned from jobCache")
	}
}

func TestQueuedWorkflowJobs_SameSecondUpdateNotCached(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := t0.Add(500 * time.Millisecond)

	var (
		mu       sync.Mutex
		jobsETag = `"jobs-v1"`
		jobs     = []map[string]any{{"status": "queued", "labels": []string{"self-hosted", "linux"}}}
		jobCalls int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/repos/octo/hello/actions/runs":
			if r.URL.Query().Get("status") != "in_progress" {
				_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []map[string]any{}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workflow_runs": []map[string]any{{
					"id":               101,
					"status":           "in_progress",
					"updated_at":       t0.Format(time.RFC3339),
					"path":             ".github/workflows/ci.yml",
					"event":            "push",
					"head_branch":      "main",
					"triggering_actor": map[string]any{"login": "octocat"},
				}},
			})
		case "/repos/octo/hello/actions/runs/101/jobs":
			jobCalls++
			if r.Header.Get("If-None-Match") == jobsETag {
				w.Header().Set("ETag", jobsETag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", jobsETag)
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, _ := newETagTestClient(t, srv, config.ScopeRepo, "octo", "hello")
	c.jobCache.now = func() time.Time { return now }

	// Poll 1 inside the same-second window as updated_at: must not be cached in jobCache.
	got1, err := c.QueuedWorkflowJobs(context.Background())
	if err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	if len(got1) != 1 || got1[0].Labels[1] != "linux" {
		t.Fatalf("poll 1 jobs = %#v", got1)
	}

	// Job transitions within the same timestamp second without changing run updated_at/status.
	mu.Lock()
	jobsETag = `"jobs-v2"`
	jobs = []map[string]any{{"id": 7, "status": "queued", "head_branch": "feature", "labels": []string{"self-hosted", "windows"}}}
	mu.Unlock()

	now = t0.Add(5 * time.Second)
	got2, err := c.QueuedWorkflowJobs(context.Background())
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if len(got2) != 1 || got2[0].Labels[1] != "windows" {
		t.Fatalf("poll 2 jobs = %#v, want updated windows label", got2)
	}

	// Now that updated_at is settled (>2s old), poll 3 serves from jobCache with 0 job HTTP calls.
	now = t0.Add(15 * time.Second)
	got3, err := c.QueuedWorkflowJobs(context.Background())
	if err != nil {
		t.Fatalf("poll 3: %v", err)
	}
	if len(got3) != 1 || got3[0].Labels[1] != "windows" {
		t.Fatalf("poll 3 jobs = %#v", got3)
	}
	// A cache hit must carry the same job identity as the fresh list it replaced.
	if got3[0].JobID != 7 || got3[0].HeadBranch != "feature" || got3[0].Ref != "feature" {
		t.Fatalf("poll 3 cache hit lost job identity: %#v", got3[0])
	}

	mu.Lock()
	defer mu.Unlock()
	if jobCalls != 2 {
		t.Fatalf("jobCalls = %d, want 2 (poll 1 + poll 2 revalidation, poll 3 cache hit)", jobCalls)
	}
}

func TestJobCacheRefreshesNewQueuedRunsDuringFanout(t *testing.T) {
	updated := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := updated.Add(5 * time.Second)
	cache := jobListCache{now: func() time.Time { return now }}
	cache.put(101, updated, "queued", []queuedJobDetail{{Labels: []string{"linux"}}})
	cache.put(102, updated, "queued", nil)
	cache.put(103, updated, "in_progress", nil)
	now = now.Add(9 * time.Second)
	if _, hit := cache.get(101, updated, "queued"); !hit {
		t.Fatal("early poll should still use cached labels")
	}
	now = now.Add(time.Second)
	for _, id := range []int64{101, 102} {
		if _, hit := cache.get(id, updated, "queued"); hit {
			t.Fatalf("queued run %d must revalidate even with unchanged run metadata", id)
		}
	}
	if _, hit := cache.get(103, updated, "in_progress"); !hit {
		t.Fatal("in-progress run lost normal TTL")
	}
	now = updated.Add(time.Minute)
	cache.put(104, updated, "queued", nil)
	now = now.Add(59 * time.Second)
	if _, hit := cache.get(104, updated, "queued"); !hit {
		t.Fatal("long queue should return to normal TTL")
	}
}

func TestQueuedWorkflowJobs_ZeroUpdatedAtNotCached(t *testing.T) {
	var jobCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octo/hello/actions/runs":
			if r.URL.Query().Get("status") != "queued" {
				_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []map[string]any{}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workflow_runs": []map[string]any{{"id": 101, "status": "queued"}},
			})
		case "/repos/octo/hello/actions/runs/101/jobs":
			jobCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobs": []map[string]any{{"status": "queued", "labels": []string{"self-hosted"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, config.ScopeRepo, "octo", "hello")
	for i := 0; i < 2; i++ {
		if _, err := c.QueuedWorkflowJobs(context.Background()); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if got := jobCalls.Load(); got != 2 {
		t.Fatalf("jobCalls = %d, want 2 when updated_at is missing", got)
	}
}

func TestClient_CachingConcurrentRaceSafety(t *testing.T) {
	var seq atomic.Int64
	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := seq.Add(1)
		switch {
		case r.URL.Path == "/repos/octo/hello/actions/runs":
			gen := n / 8
			etag := fmt.Sprintf(`"runs-%s-%d"`, r.URL.Query().Get("status"), gen)
			if r.Header.Get("If-None-Match") == etag {
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			ts := baseTime.Add(time.Duration(gen) * time.Second).Format(time.RFC3339)
			var runs []map[string]any
			if r.URL.Query().Get("status") == "queued" {
				for id := int64(1); id <= 6; id++ {
					runs = append(runs, map[string]any{
						"id":               id,
						"status":           "queued",
						"updated_at":       ts,
						"path":             ".github/workflows/ci.yml",
						"event":            "push",
						"head_branch":      "main",
						"triggering_actor": map[string]any{"login": "octocat"},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs})

		case strings.HasSuffix(r.URL.Path, "/jobs"):
			gen := n / 10
			etag := fmt.Sprintf(`"jobs-%s-%d"`, r.URL.Path, gen)
			if r.Header.Get("If-None-Match") == etag {
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobs": []map[string]any{{"status": "queued", "labels": []string{"self-hosted", "linux"}}},
			})

		case strings.HasPrefix(r.URL.Path, "/repos/octo/hello/actions/runners/"):
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			etag := fmt.Sprintf(`"runner-%d"`, n/5)
			if r.Header.Get("If-None-Match") == etag {
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "busy": n%2 == 0})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Use tiny cache capacities to stress concurrent LRU eviction + reads/writes.
	tr := newETagTransportWithLimits(http.DefaultTransport, originOf(t, srv.URL), 4, 4096, 8192)
	baseURL := srv.URL + "/"
	ghc, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: tr}), github.WithURLs(&baseURL, nil))
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{gh: ghc, scope: config.ScopeRepo, owner: "octo", repo: "hello"}
	c.jobCache.maxEntries = 3

	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			for i := 0; i < 15; i++ {
				if _, err := c.QueuedWorkflowJobs(ctx); err != nil {
					t.Errorf("goroutine %d iter %d QueuedWorkflowJobs: %v", id, i, err)
					return
				}
				if _, err := c.RunnerBusy(ctx, 42); err != nil {
					t.Errorf("goroutine %d iter %d RunnerBusy: %v", id, i, err)
					return
				}
				if i%5 == 0 {
					if err := c.DeleteRunner(ctx, 42); err != nil {
						t.Errorf("goroutine %d iter %d DeleteRunner: %v", id, i, err)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestAuthHTTPClient_WrapsWithETagTransport(t *testing.T) {
	httpClient, err := authHTTPClient(context.Background(), config.GitHub{}, config.Auth{PAT: "ghp_test"})
	if err != nil {
		t.Fatalf("authHTTPClient: %v", err)
	}
	et, ok := httpClient.Transport.(*etagTransport)
	if !ok {
		t.Fatalf("Transport = %T, want *etagTransport", httpClient.Transport)
	}
	if _, ok := et.base.(*patTransport); !ok {
		t.Fatalf("etagTransport.base = %T, want *patTransport", et.base)
	}
}
