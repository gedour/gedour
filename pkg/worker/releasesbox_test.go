package worker

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gedour/gedour/internal/testupstream"
	"github.com/gedour/gedour/pkg/collect"
)

// 022-AC14, 022-AC15: through the worker, releases off and new_issues on: no releases request, the issue of fixture B
// and no release event, no releases key; checked back, the releases out are a baseline, and the next ones fire.
func TestRepoReleasesBoxThroughWorker(t *testing.T) {
	e := newEnv(t)
	up := testupstream.New()
	srv := httptest.NewServer(up)
	defer srv.Close()
	off := fmt.Sprintf(`{"repo":"cli/cli","api_url":%q,"include_prereleases":true,"new_issues":true,"releases":false}`, srv.URL)
	on := fmt.Sprintf(`{"repo":"cli/cli","api_url":%q,"include_prereleases":true,"new_issues":true}`, srv.URL)
	id := e.addWatch(t, "github_repo", off, "1m")
	w := e.worker(t, e.pool, collect.Collectors())
	run := func(k int, cfg, set string) {
		t.Helper()
		if _, err := e.pool.Exec(context.Background(), `UPDATE watches SET config = $2 WHERE id = $1`, id, cfg); err != nil {
			t.Fatal(err)
		}
		up.SetFixture(set)
		e.clock.set(t0.Add(time.Duration(k) * time.Hour))
		tick(t, w)
		if r := e.row(t, id); *r.status != "ok" {
			t.Fatalf("run %d: %s %v", k, *r.status, r.lastErr)
		}
	}
	run(0, off, "a")
	run(1, off, "b")
	if got := strings.Join(e.events(t, id), ","); got != "issue.opened 9513" {
		t.Fatalf("releases off: %s", got)
	}
	if n := up.Hits("/repos/cli/cli/releases"); n != 0 {
		t.Fatalf("%d releases requests", n)
	}
	if n := e.count(t, `SELECT count(*) FROM watch_states WHERE watch_id = $1 AND state ? 'releases'`, id); n != 0 {
		t.Fatalf("%d states with a releases key", n)
	}
	// Checked back on fixture A: its releases are the baseline; fixture B's then fire as with the box always on.
	run(2, on, "a")
	if got := strings.Join(e.events(t, id), ","); got != "issue.opened 9513" {
		t.Fatalf("releases checked back: %s", got)
	}
	run(3, on, "b")
	// Fixture A took issue 9513 back out, so fixture B reports it again.
	want := "issue.opened 9513,release.promoted v2.104.0-rc.1,release.published v2.103.3,release.published v2.105.0,issue.opened 9513"
	if got := strings.Join(e.events(t, id), ","); got != want {
		t.Fatalf("events\n got  %s\n want %s", got, want)
	}
}
