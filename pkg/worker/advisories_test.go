package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gedour/gedour/internal/testupstream"
	"github.com/gedour/gedour/pkg/collect"
)

// advisoriesUpstream serves releases and advisories from two fixture sets switched apart; fail answers 500 on the
// advisories, null a 200 with a JSON null.
type advisoriesUpstream struct {
	releases, advisories *testupstream.Server
	fail, null           atomic.Bool
	inm                  atomic.Int32
}

func (u *advisoriesUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("If-None-Match") != "" {
		u.inm.Add(1)
	}
	if strings.HasSuffix(r.URL.Path, "/security-advisories") {
		if u.fail.Load() {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		if u.null.Load() {
			_, _ = w.Write([]byte(`null`))
			return
		}
		u.advisories.ServeHTTP(w, r)
		return
	}
	u.releases.ServeHTTP(w, r)
}

// advisoryEvents lists a watch's events as "type subject", the subject a tag or a GHSA id.
func (e *env) advisoryEvents(t *testing.T, id string) []string {
	t.Helper()
	rows, _ := e.pool.Query(context.Background(), `SELECT type || ' ' || coalesce(payload->>'tag', payload->>'ghsa_id') FROM events WHERE watch_id = $1 ORDER BY id`, id)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// 022-AC2, 022-AC4, 022-AC6, 022-AC10, 022-AC11: through the worker, the advisories box on: the baseline is quiet and
// stores no embargoed entry, a failing advisories call holds back the release events of its run, then the run emits
// the release events with their own notes, then the advisory events with theirs; an unchanged run is quiet.
func TestRepoAdvisoriesThroughWorker(t *testing.T) {
	e := newEnv(t)
	up := &advisoriesUpstream{releases: testupstream.New(), advisories: testupstream.New()}
	srv := httptest.NewServer(up)
	defer srv.Close()
	id := e.addWatch(t, "github_repo", fmt.Sprintf(`{"repo":"example/app","api_url":%q,"include_prereleases":true,"advisories":true}`, srv.URL), "1m")
	w := e.worker(t, e.pool, collect.Collectors())
	run := func(k int, set string, fail bool) {
		t.Helper()
		up.releases.SetFixture(set)
		up.advisories.SetFixture(set)
		up.fail.Store(fail)
		e.clock.set(t0.Add(time.Duration(k) * time.Hour))
		tick(t, w)
		if r := e.row(t, id); fail != (*r.status == "error") || (fail && !strings.Contains(*r.lastErr, "HTTP 500")) {
			t.Fatalf("run %d: %s %v", k, *r.status, r.lastErr)
		}
	}
	run(0, "a", false)
	if ev := e.advisoryEvents(t, id); len(ev) != 0 {
		t.Fatalf("022-AC3 baseline: %v", ev)
	}
	// 022-AC4: the draft, closed and stateless entries of the fixture are not stored.
	if n := e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1 AND jsonb_array_length(state->'advisories') = 2
		AND state::text NOT LIKE '%GHSA-x2x3%' AND state::text NOT LIKE '%GHSA-h2h3%' AND state::text NOT LIKE '%GHSA-m2m3%'`, id); n != 1 {
		t.Fatalf("baseline state: %d", n)
	}
	run(1, "b", true)
	if n, ev := e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1`, id), e.advisoryEvents(t, id); n != 1 || len(ev) != 0 {
		t.Fatalf("022-AC6 failing call: %d states, events %v", n, ev)
	}
	run(2, "b", false)
	want := "release.promoted v2.104.0-rc.1,release.published v2.103.3,release.published v2.105.0," +
		"advisory.cve_assigned GHSA-j2j3-m4m5-r6r7,advisory.published GHSA-f2f3-q4q5-w6w7"
	if got := strings.Join(e.advisoryEvents(t, id), ","); got != want {
		t.Fatalf("events\n got  %s\n want %s", got, want)
	}
	// 022-AC10: each event keeps the notes of its own source.
	for _, tt := range []struct{ subject, cves, body string }{
		{"v2.103.3", `["CVE-2099-1234", "CVE-2099-20871"]`, "## Security"},
		{"GHSA-f2f3-q4q5-w6w7", `["CVE-2026-1234", "CVE-2026-90004"]`, "Session data is decoded"},
		{"GHSA-j2j3-m4m5-r6r7", `["CVE-2026-90002"]`, "A request with many small headers"},
	} {
		var cves, body string
		if err := e.pool.QueryRow(context.Background(), `SELECT payload->>'cves', payload->>'body' FROM events WHERE watch_id = $1
			AND coalesce(payload->>'tag', payload->>'ghsa_id') = $2`, id, tt.subject).Scan(&cves, &body); err != nil {
			t.Fatal(err)
		}
		if cves != tt.cves || !strings.HasPrefix(body, tt.body) {
			t.Errorf("%s: cves %s, body %.40q", tt.subject, cves, body)
		}
	}
	// 022-AC2: published at its publication date; 022-AC11: the assignment carries none.
	if n := e.count(t, `SELECT count(*) FROM events WHERE watch_id = $1 AND ((type = 'advisory.published' AND occurred_at = '2026-11-04T10:00:00Z')
		OR (type = 'advisory.cve_assigned' AND occurred_at IS NULL AND payload->>'severity' = 'medium'))`, id); n != 2 {
		t.Fatalf("occurred_at: %d", n)
	}
	run(3, "b", false)
	if n := len(e.advisoryEvents(t, id)); n != 5 {
		t.Fatalf("022-AC2 unchanged run: %d events", n)
	}
	// 022-AC2: with the box on, no list is read conditionally.
	if n := up.inm.Load(); n != 0 {
		t.Fatalf("%d conditional requests", n)
	}
}

// 022-AC3: a state stored with the box off is a baseline when it is checked; a box unchecked and checked back with no
// run in between keeps its list, so an advisory published meanwhile fires.
func TestRepoAdvisoriesBaseline(t *testing.T) {
	e := newEnv(t)
	up := &advisoriesUpstream{releases: testupstream.New(), advisories: testupstream.New()}
	srv := httptest.NewServer(up)
	defer srv.Close()
	off := fmt.Sprintf(`{"repo":"example/app","api_url":%q}`, srv.URL)
	on := fmt.Sprintf(`{"repo":"example/app","api_url":%q,"advisories":true}`, srv.URL)
	id := e.addWatch(t, "github_repo", off, "1m")
	w := e.worker(t, e.pool, collect.Collectors())
	run := func(k int, cfg, set string) {
		t.Helper()
		if _, err := e.pool.Exec(context.Background(), `UPDATE watches SET config = $2 WHERE id = $1`, id, cfg); err != nil {
			t.Fatal(err)
		}
		up.advisories.SetFixture(set)
		e.clock.set(t0.Add(time.Duration(k) * time.Hour))
		tick(t, w)
		if r := e.row(t, id); *r.status != "ok" {
			t.Fatalf("run %d: %s %v", k, *r.status, r.lastErr)
		}
	}
	run(0, off, "a")
	run(1, on, "b")
	if ev := e.advisoryEvents(t, id); len(ev) != 0 {
		t.Fatalf("box checked after a run with it off: %v", ev)
	}
	// Back to fixture A's list stored, then B with the box toggled off and on between the runs.
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM watch_states WHERE watch_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	run(2, on, "a")
	if _, err := e.pool.Exec(context.Background(), `UPDATE watches SET config = $2 WHERE id = $1`, id, off); err != nil {
		t.Fatal(err)
	}
	run(3, on, "b")
	if got := strings.Join(e.advisoryEvents(t, id), ","); got != "advisory.cve_assigned GHSA-j2j3-m4m5-r6r7,advisory.published GHSA-f2f3-q4q5-w6w7" {
		t.Fatalf("events %s", got)
	}
}

// A 200 with a JSON null fails the run and keeps the stored list: the next valid answer emits nothing.
func TestRepoAdvisoriesNullAnswer(t *testing.T) {
	e := newEnv(t)
	up := &advisoriesUpstream{releases: testupstream.New(), advisories: testupstream.New()}
	srv := httptest.NewServer(up)
	defer srv.Close()
	id := e.addWatch(t, "github_repo", fmt.Sprintf(`{"repo":"example/app","api_url":%q,"advisories":true}`, srv.URL), "1m")
	w := e.worker(t, e.pool, collect.Collectors())
	for k, null := range []bool{false, true, false} {
		up.null.Store(null)
		e.clock.set(t0.Add(time.Duration(k) * time.Hour))
		tick(t, w)
		if r := e.row(t, id); null != (*r.status == "error") || (null && !strings.Contains(*r.lastErr, "not a valid JSON array")) {
			t.Fatalf("run %d: %s %v", k, *r.status, r.lastErr)
		}
	}
	if n, ev := e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1`, id), e.advisoryEvents(t, id); n != 1 || len(ev) != 0 {
		t.Fatalf("%d states, events %v", n, ev)
	}
}
