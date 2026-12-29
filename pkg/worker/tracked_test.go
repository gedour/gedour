package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gedour/gedour/pkg/collect"
)

func ghPullJSON(n int, state, title, author string, created, updated time.Time, closed, merged *time.Time) map[string]any {
	m := map[string]any{
		"number":     n,
		"state":      state,
		"title":      title,
		"user":       map[string]any{"login": author},
		"labels":     []any{},
		"html_url":   fmt.Sprintf("https://github.com/o/r/pull/%d", n),
		"created_at": created.UTC().Format(time.RFC3339),
		"updated_at": updated.UTC().Format(time.RFC3339),
		"closed_at":  nil,
		"merged_at":  nil,
	}
	if closed != nil {
		m["closed_at"] = closed.UTC().Format(time.RFC3339)
	}
	if merged != nil {
		m["merged_at"] = merged.UTC().Format(time.RFC3339)
	}
	return m
}

func glMRJSON(iid int, state, title, author string, created, updated time.Time, closed, merged *time.Time) map[string]any {
	m := map[string]any{
		"iid":        iid,
		"state":      state,
		"title":      title,
		"author":     map[string]any{"username": author},
		"labels":     []string{},
		"web_url":    fmt.Sprintf("https://gitlab.com/g/p/-/merge_requests/%d", iid),
		"created_at": created.UTC().Format(time.RFC3339),
		"updated_at": updated.UTC().Format(time.RFC3339),
		"closed_at":  nil,
		"merged_at":  nil,
	}
	if closed != nil {
		m["closed_at"] = closed.UTC().Format(time.RFC3339)
	}
	if merged != nil {
		m["merged_at"] = merged.UTC().Format(time.RFC3339)
	}
	return m
}

// 024-AC6, 024-AC7, 024-AC8, 024-AC10: through the worker and PostgreSQL: quiet baseline, two PRs
// closing in the same poll with distinct dedup_keys, same-poll open+merge, LastOKAt recovery after
// error and rate_limited runs, and page-2 failure leaving no partial state.
func TestTrackedPRsThroughWorker(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var page1, page2 []map[string]any
	var p2Mode atomic.Int32 // 0=ok, 1=500, 2=429
	var pageHits [3]atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/pulls" {
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		if page == "2" {
			pageHits[2].Add(1)
			switch p2Mode.Load() {
			case 1:
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			case 2:
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			mu.Lock()
			out := page2
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		pageHits[1].Add(1)
		mu.Lock()
		out, hasP2 := page1, len(page2) > 0
		mu.Unlock()
		if hasP2 {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2>; rel="next"`, srv.URL))
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	id := e.addWatch(t, "github_repo", fmt.Sprintf(`{"repo":"o/r","api_url":%q,"releases":false,"new_prs":true}`, srv.URL), "5m")
	w := e.worker(t, e.pool, collect.Collectors())
	evList := func() []string {
		rows, _ := e.pool.Query(context.Background(), `SELECT type || ' ' || coalesce(payload->>'number', payload->>'iid') || ' ' || coalesce(payload->>'from','') || '>' || coalesce(payload->>'to','') FROM events WHERE watch_id = $1 ORDER BY id`, id)
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// Run 0 (024-AC6): baseline is quiet.
	mu.Lock()
	page1 = []map[string]any{ghPullJSON(10, "open", "old", "a", t0.Add(-time.Hour), t0, nil, nil)}
	mu.Unlock()
	tick(t, w)
	if r := e.row(t, id); *r.status != "ok" || len(evList()) != 0 {
		t.Fatalf("baseline: %+v events=%v", r, evList())
	}

	// Run 1 (024-AC7, 024-AC8): #11 and #12 open, #13 opens and merges in the same poll.
	t1 := t0.Add(10 * time.Minute)
	mu.Lock()
	page1 = []map[string]any{
		ghPullJSON(13, "closed", "fast", "carol", t1.Add(-time.Minute), t1, &t1, &t1),
		ghPullJSON(12, "open", "two", "bob", t1, t1, nil, nil),
		ghPullJSON(11, "open", "one", "alice", t1, t1, nil, nil),
	}
	mu.Unlock()
	e.clock.set(t1)
	tick(t, w)
	if got := strings.Join(evList(), ","); got != "pr.opened 11 >,pr.opened 12 >,pr.opened 13 >,pr.state_changed 13 open>merged" {
		t.Fatalf("run 1: %s", got)
	}

	// Run 2 (024-AC7): #11 and #12 BOTH close in the same poll -> distinct dedup keys, both inserted.
	t2 := t0.Add(20 * time.Minute)
	mu.Lock()
	page1 = []map[string]any{
		ghPullJSON(12, "closed", "two", "bob", t1, t2, &t2, nil),
		ghPullJSON(11, "closed", "one", "alice", t1, t2, &t2, nil),
	}
	mu.Unlock()
	e.clock.set(t2)
	tick(t, w)
	if got := strings.Join(evList(), ","); !strings.HasSuffix(got, ",pr.state_changed 11 open>closed,pr.state_changed 12 open>closed") {
		t.Fatalf("run 2: %s", got)
	}

	// Run 3 & 4 (024-AC10): page 2 fails with 500, then 429; both advance watches.last_run_at and store no state.
	// Run 5 recovers: because last_status != "ok", worker falls back to watch_states.observed_at - RunTimeout (t2 - 60s),
	// so page 1's oldest entry at t2+2m is >= LastOKAt and page 2 IS read, catching #11 reopening during the outage!
	t3 := t0.Add(30 * time.Minute)
	t4 := t0.Add(50 * time.Minute)
	t5 := t0.Add(70 * time.Minute)
	outageAt := t2.Add(2 * time.Minute)
	mu.Lock()
	page1 = make([]map[string]any, 0, 100)
	for i := range 100 {
		page1 = append(page1, ghPullJSON(1000-i, "open", "busy", "bot", outageAt, outageAt, nil, nil))
	}
	page2 = []map[string]any{
		ghPullJSON(11, "open", "one", "alice", t1, outageAt.Add(-time.Second), nil, nil),
	}
	mu.Unlock()
	statesBefore := e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1`, id)

	p2Mode.Store(1)
	e.clock.set(t3)
	tick(t, w)
	if r := e.row(t, id); *r.status != "error" || e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1`, id) != statesBefore {
		t.Fatalf("error run: %+v", r)
	}

	p2Mode.Store(2)
	e.clock.set(t4)
	tick(t, w)
	if r := e.row(t, id); *r.status != "rate_limited" || e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1`, id) != statesBefore {
		t.Fatalf("rate_limited run: %+v", r)
	}

	p2Mode.Store(0)
	p2Before := pageHits[2].Load()
	e.clock.set(t5)
	tick(t, w)
	if r := e.row(t, id); *r.status != "ok" {
		t.Fatalf("recovery run: %+v", r)
	}
	if pageHits[2].Load() != p2Before+1 {
		t.Fatalf("page 2 was not fetched on recovery (LastOKAt did not fall back to observed_at)")
	}
	if n := e.count(t, `SELECT count(*) FROM events WHERE watch_id = $1 AND type = 'pr.state_changed' AND payload->>'number' = '11' AND payload->>'to' = 'open'`, id); n != 1 {
		t.Fatalf("missed #11 reopen across outage: count=%d", n)
	}
}

// 024-AC9: upgrading a pre-024 watch_states row with legacy prs works end-to-end through the worker,
// seeding still-open legacy PRs silently so their later close/merge emits pr.state_changed.
func TestTrackedPRLegacyUpgradeThroughWorker(t *testing.T) {
	e := newEnv(t)
	var merged98 atomic.Bool
	tMerge := t0.Add(10 * time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pr98 := ghPullJSON(98, "open", "open before upgrade", "carol", t0.Add(-2*time.Hour), t0.Add(-time.Hour), nil, nil)
		if merged98.Load() {
			pr98 = ghPullJSON(98, "closed", "open before upgrade", "carol", t0.Add(-2*time.Hour), tMerge, &tMerge, &tMerge)
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			ghPullJSON(105, "open", "after upgrade", "alice", t0, t0, nil, nil),
			ghPullJSON(100, "closed", "before upgrade", "bob", t0.Add(-time.Hour), t0, &t0, &t0),
			pr98,
		})
	}))
	defer srv.Close()

	nonEmpty := e.addWatch(t, "github_repo", fmt.Sprintf(`{"repo":"o/r","api_url":%q,"releases":false,"new_prs":true}`, srv.URL), "5m")
	empty := e.addWatch(t, "github_repo", fmt.Sprintf(`{"repo":"o/r","api_url":%q,"releases":false,"new_prs":true}`, srv.URL), "5m")
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO watch_states (watch_id, observed_at, state, state_hash) VALUES ($1, $3, '{"prs":[100,98]}', 'h1'), ($2, $3, '{"prs":[]}', 'h2')`,
		nonEmpty, empty, t0.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	w := e.worker(t, e.pool, collect.Collectors())
	tick(t, w)

	if got := strings.Join(e.events(t, nonEmpty), ","); got != "pr.opened 105" {
		t.Fatalf("non-empty legacy upgrade: %s", got)
	}
	if got := e.events(t, empty); len(got) != 0 {
		t.Fatalf("empty legacy upgrade emitted: %v", got)
	}

	// Next poll: legacy open PR #98 merges and emits pr.state_changed.
	merged98.Store(true)
	e.clock.set(tMerge)
	tick(t, w)
	if got := strings.Join(e.events(t, nonEmpty), ","); got != "pr.opened 105,pr.state_changed 98" {
		t.Fatalf("after legacy open PR merge: %s", got)
	}
	if n := e.count(t, `SELECT count(*) FROM events WHERE watch_id = $1 AND type = 'pr.state_changed' AND payload->>'number' = '98' AND payload->>'from' = 'open' AND payload->>'to' = 'merged'`, nonEmpty); n != 1 {
		t.Fatalf("expected 1 open->merged event for #98, got %d", n)
	}
}

// 024-AC11: gitlab_project with new_mrs through the worker: quiet baseline, two MRs closing in the
// same poll, same-poll open+merge, X-Next-Page recovery after error and rate_limited runs, and page-2 failure.
func TestTrackedMRsThroughWorker(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var page1, page2 []map[string]any
	var p2Mode atomic.Int32 // 0=ok, 1=500, 2=429
	var pageHits [3]atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/merge_requests") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("page") == "2" {
			pageHits[2].Add(1)
			switch p2Mode.Load() {
			case 1:
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			case 2:
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			mu.Lock()
			out := page2
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		pageHits[1].Add(1)
		mu.Lock()
		out, hasP2 := page1, len(page2) > 0
		mu.Unlock()
		if hasP2 {
			w.Header().Set("X-Next-Page", "2")
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	id := e.addWatch(t, "gitlab_project", fmt.Sprintf(`{"project":"g/p","base_url":%q,"releases":false,"new_mrs":true}`, srv.URL), "5m")
	w := e.worker(t, e.pool, collect.Collectors())
	evList := func() []string {
		rows, _ := e.pool.Query(context.Background(), `SELECT type || ' ' || (payload->>'iid') || ' ' || coalesce(payload->>'from','') || '>' || coalesce(payload->>'to','') FROM events WHERE watch_id = $1 ORDER BY id`, id)
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// Run 0: quiet baseline.
	mu.Lock()
	page1 = []map[string]any{glMRJSON(10, "opened", "pre", "a", t0.Add(-time.Hour), t0, nil, nil)}
	mu.Unlock()
	tick(t, w)
	if r := e.row(t, id); *r.status != "ok" || len(evList()) != 0 {
		t.Fatalf("baseline: %+v events=%v", r, evList())
	}

	// Run 1: #11 and #12 open, #13 opens and merges in the same poll.
	t1 := t0.Add(10 * time.Minute)
	mu.Lock()
	page1 = []map[string]any{
		glMRJSON(13, "merged", "fast", "carol", t1.Add(-time.Minute), t1, nil, &t1),
		glMRJSON(12, "opened", "two", "bob", t1, t1, nil, nil),
		glMRJSON(11, "opened", "one", "alice", t1, t1, nil, nil),
	}
	mu.Unlock()
	e.clock.set(t1)
	tick(t, w)
	if got := strings.Join(evList(), ","); got != "mr.opened 11 >,mr.opened 12 >,mr.opened 13 >,mr.state_changed 13 opened>merged" {
		t.Fatalf("run 1: %s", got)
	}

	// Run 2: #11 and #12 both close in one poll -> distinct dedup keys.
	t2 := t0.Add(20 * time.Minute)
	mu.Lock()
	page1 = []map[string]any{
		glMRJSON(12, "closed", "two", "bob", t1, t2, &t2, nil),
		glMRJSON(11, "closed", "one", "alice", t1, t2, &t2, nil),
	}
	mu.Unlock()
	e.clock.set(t2)
	tick(t, w)
	if got := strings.Join(evList(), ","); !strings.HasSuffix(got, ",mr.state_changed 11 opened>closed,mr.state_changed 12 opened>closed") {
		t.Fatalf("run 2: %s", got)
	}

	// Run 3 & 4: page 2 errors (500) then rate limits (429); Run 5 recovers across X-Next-Page via observed_at fallback.
	t3 := t0.Add(30 * time.Minute)
	t4 := t0.Add(50 * time.Minute)
	t5 := t0.Add(70 * time.Minute)
	outageAt := t2.Add(2 * time.Minute)
	mu.Lock()
	page1 = make([]map[string]any, 0, 100)
	for i := range 100 {
		page1 = append(page1, glMRJSON(1000-i, "opened", "busy", "bot", outageAt, outageAt, nil, nil))
	}
	page2 = []map[string]any{
		glMRJSON(11, "opened", "one", "alice", t1, outageAt.Add(-time.Second), nil, nil),
	}
	mu.Unlock()
	statesBefore := e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1`, id)

	p2Mode.Store(1)
	e.clock.set(t3)
	tick(t, w)
	if r := e.row(t, id); *r.status != "error" || e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1`, id) != statesBefore {
		t.Fatalf("error run: %+v", r)
	}

	p2Mode.Store(2)
	e.clock.set(t4)
	tick(t, w)
	if r := e.row(t, id); *r.status != "rate_limited" || e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1`, id) != statesBefore {
		t.Fatalf("rate_limited run: %+v", r)
	}

	p2Mode.Store(0)
	p2Before := pageHits[2].Load()
	e.clock.set(t5)
	tick(t, w)
	if r := e.row(t, id); *r.status != "ok" || pageHits[2].Load() != p2Before+1 {
		t.Fatalf("recovery: status=%v p2Hits=%d", r.status, pageHits[2].Load()-p2Before)
	}
	if n := e.count(t, `SELECT count(*) FROM events WHERE watch_id = $1 AND type = 'mr.state_changed' AND payload->>'iid' = '11' AND payload->>'to' = 'opened'`, id); n != 1 {
		t.Fatalf("missed #11 reopen across outage: count=%d", n)
	}
}

type spyNeedsPrev struct {
	collect.NeedsPrev
	onCollect func(f *collect.Fetcher)
}

func (s spyNeedsPrev) Collect(ctx context.Context, f *collect.Fetcher, cfg json.RawMessage, cred *collect.Credential) (json.RawMessage, error) {
	s.onCollect(f)
	return s.NeedsPrev.Collect(ctx, f, cfg, cred)
}

// 024-AC6, 024-AC10: after a retarget clears watch_states while last_status stays 'ok', the worker
// passes LastOKAt == nil and Prev == nil so the next run baselines cleanly in 1 page with 0 events.
func TestTrackedRetargetClearsLastOKAt(t *testing.T) {
	e := newEnv(t)
	var hits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2>; rel="next"`, srv.URL))
		page := make([]map[string]any, 100)
		for i := range 100 {
			page[i] = ghPullJSON(200-i, "open", "pr", "u", t0, t0, nil, nil)
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer srv.Close()

	var mu sync.Mutex
	var seenLastOK []*time.Time
	var seenPrev []bool
	cols := collect.Collectors()
	cols["github_repo"] = spyNeedsPrev{
		NeedsPrev: cols["github_repo"].(collect.NeedsPrev),
		onCollect: func(f *collect.Fetcher) {
			mu.Lock()
			defer mu.Unlock()
			seenLastOK = append(seenLastOK, f.LastOKAt)
			seenPrev = append(seenPrev, len(f.Prev) > 0)
		},
	}

	id := e.addWatch(t, "github_repo", fmt.Sprintf(`{"repo":"o/r","api_url":%q,"releases":false,"new_prs":true}`, srv.URL), "5m")
	w := e.worker(t, e.pool, cols)

	// Run 0: initial baseline (no prior state -> LastOKAt nil).
	tick(t, w)
	// Run 1: normal subsequent run (has prior state + last_status ok -> LastOKAt non-nil).
	e.clock.set(t0.Add(10 * time.Minute))
	tick(t, w)

	// Simulate retarget: watch_states cleared, last_status remains 'ok' and last_run_at set, next_run_at due.
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM watch_states WHERE watch_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	t2 := t0.Add(20 * time.Minute)
	if _, err := e.pool.Exec(context.Background(), `UPDATE watches SET next_run_at = $2 WHERE id = $1`, id, t2); err != nil {
		t.Fatal(err)
	}
	hitsBefore := hits.Load()
	e.clock.set(t2)
	tick(t, w)

	mu.Lock()
	defer mu.Unlock()
	if len(seenLastOK) != 3 || seenLastOK[0] != nil || seenLastOK[1] == nil || seenLastOK[2] != nil || seenPrev[2] {
		t.Fatalf("seenLastOK=%v seenPrev=%v", seenLastOK, seenPrev)
	}
	if hits.Load()-hitsBefore != 1 {
		t.Fatalf("retarget baseline read %d pages, want 1", hits.Load()-hitsBefore)
	}
	if ev := e.events(t, id); len(ev) != 0 {
		t.Fatalf("retarget baseline emitted %v", ev)
	}
}
