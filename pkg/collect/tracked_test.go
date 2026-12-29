package collect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gedour/gedour/internal/testupstream"
)

func enrichTracked(c Collector, prev, cur json.RawMessage, f *Fetcher) ([]Event, error) {
	ev, err := c.Diff(prev, cur)
	if err != nil {
		return nil, err
	}
	ev = WithAdvisories(WithStateItems(WithItems(ev, f.Items), f.StateItems), f.Advisories)
	WithNotes(ev, f.Notes)
	return ev, nil
}

// 024-AC6, 024-AC7, 024-AC10: github_repo with new_prs baselines on fixture A in 1 page, ignores
// pre-existing PR #9512 merging in fixture B, and emits pr.opened for #9514 with no /issues calls.
func TestTrackedPRFixtures(t *testing.T) {
	up := testupstream.New()
	srv := httptest.NewServer(up)
	defer srv.Close()
	c := Collectors()["github_repo"]
	if _, ok := c.(NeedsPrev); !ok {
		t.Fatal("github_repo must implement NeedsPrev")
	}
	if _, ok := c.(Deadman); ok {
		t.Fatal("github_repo must not implement Deadman")
	}
	cfg := cfgJSON(t, map[string]any{"repo": "cli/cli", "api_url": srv.URL, "releases": false, "new_prs": true})

	up.SetFixture("a")
	fa := fetcher(t)
	sa, err := c.Collect(t.Context(), fa, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if up.Hits("/repos/cli/cli/issues") != 0 || up.Hits("/repos/cli/cli/pulls") != 1 {
		t.Fatalf("hits: issues=%d pulls=%d", up.Hits("/repos/cli/cli/issues"), up.Hits("/repos/cli/cli/pulls"))
	}
	wantA := `{"tracked_prs":{"since":"2026-11-01T10:15:00Z","floor_number":9512,"items":[]}}`
	if string(sa) != wantA {
		t.Fatalf("baseline state %s, want %s", sa, wantA)
	}

	up.SetFixture("b")
	fb := fetcher(t)
	fb.Prev = sa
	sb, err := c.Collect(t.Context(), fb, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := enrichTracked(c, sa, sb, fb)
	if err != nil {
		t.Fatal(err)
	}
	wantPR := `pr.opened 9514 {"author":"dependabot[bot]","created_at":"2026-11-03T06:00:05Z","labels":[],` +
		`"number":9514,"title":"Bump github.com/spf13/cobra to 1.11.0","url":"https://github.com/cli/cli/pull/9514"}`
	check(t, summary(t, ev), []string{wantPR})
	if ev[0].OccurredAt == nil || ev[0].OccurredAt.Format(time.RFC3339) != "2026-11-03T06:00:05Z" {
		t.Fatalf("occurred_at %v", ev[0].OccurredAt)
	}
}

type mockPR struct {
	Number    int
	State     string
	Title     string
	Author    string
	Labels    []string
	CreatedAt time.Time
	UpdatedAt time.Time
	ClosedAt  *time.Time
	MergedAt  *time.Time
}

func (p mockPR) ghJSON() map[string]any {
	labels := make([]map[string]any, 0, len(p.Labels))
	for _, l := range p.Labels {
		labels = append(labels, map[string]any{"name": l})
	}
	m := map[string]any{
		"number":     p.Number,
		"state":      p.State,
		"title":      p.Title,
		"user":       map[string]any{"login": p.Author},
		"labels":     labels,
		"html_url":   fmt.Sprintf("https://github.com/o/r/pull/%d", p.Number),
		"created_at": p.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at": p.UpdatedAt.UTC().Format(time.RFC3339),
		"closed_at":  nil,
		"merged_at":  nil,
	}
	if p.ClosedAt != nil {
		m["closed_at"] = p.ClosedAt.UTC().Format(time.RFC3339)
	}
	if p.MergedAt != nil {
		m["merged_at"] = p.MergedAt.UTC().Format(time.RFC3339)
	}
	return m
}

func (p mockPR) glJSON() map[string]any {
	labels := p.Labels
	if labels == nil {
		labels = []string{}
	}
	m := map[string]any{
		"iid":        p.Number,
		"state":      p.State,
		"title":      p.Title,
		"author":     map[string]any{"username": p.Author},
		"labels":     labels,
		"web_url":    fmt.Sprintf("https://gitlab.com/g/p/-/merge_requests/%d", p.Number),
		"created_at": p.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at": p.UpdatedAt.UTC().Format(time.RFC3339),
		"closed_at":  nil,
		"merged_at":  nil,
	}
	if p.ClosedAt != nil {
		m["closed_at"] = p.ClosedAt.UTC().Format(time.RFC3339)
	}
	if p.MergedAt != nil {
		m["merged_at"] = p.MergedAt.UTC().Format(time.RFC3339)
	}
	return m
}

// 024-AC6, 024-AC7, 024-AC8: full PR lifecycle past 50 newer PRs, out-of-order late admission,
// same-poll open+merge/close, pre-existing silence, and WithNotes release-only allowlist.
func TestTrackedPRLifecycleAndOrder(t *testing.T) {
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var pulls []mockPR
	setPulls := func(ps ...mockPR) {
		mu.Lock()
		defer mu.Unlock()
		pulls = ps
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/releases":
			// Tags colliding with PR subjects verify WithNotes' release.* allowlist.
			_, _ = w.Write([]byte(`[{"tag_name":"101","published_at":"2026-11-01T12:00:00Z","body":"CVE-2026-1"},{"tag_name":"101:open>closed","published_at":"2026-11-01T12:00:00Z","body":"CVE-2026-2"}]`))
		case "/repos/o/r/pulls":
			mu.Lock()
			out := make([]map[string]any, 0, len(pulls))
			for _, p := range pulls {
				out = append(out, p.ghJSON())
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := Collectors()["github_repo"]
	cfg := cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL, "new_prs": true})
	run := func(prev json.RawMessage) (json.RawMessage, []Event) {
		t.Helper()
		f := fetcher(t)
		f.Prev = prev
		cur, err := c.Collect(t.Context(), f, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		if prev == nil {
			return cur, nil
		}
		ev, err := enrichTracked(c, prev, cur, f)
		if err != nil {
			t.Fatal(err)
		}
		return cur, ev
	}

	// Baseline: PR #100 open before enabling.
	setPulls(mockPR{Number: 100, State: "open", Title: "old", Author: "a", CreatedAt: base.Add(-time.Hour), UpdatedAt: base})
	st, _ := run(nil)

	// Poll 1: pre-existing #100 merges (silent); #102 opens first (out of order before #101).
	t1 := base.Add(10 * time.Minute)
	setPulls(
		mockPR{Number: 102, State: "open", Title: "second", Author: "bob", CreatedAt: t1, UpdatedAt: t1},
		mockPR{Number: 100, State: "closed", Title: "old", Author: "a", CreatedAt: base.Add(-time.Hour), UpdatedAt: t1, ClosedAt: &t1, MergedAt: &t1},
	)
	st, ev := run(st)
	check(t, summary(t, ev), []string{
		`pr.opened 102 {"author":"bob","created_at":"2026-11-01T12:10:00Z","labels":[],"number":102,"title":"second","url":"https://github.com/o/r/pull/102"}`,
	})

	// Poll 2 (024-AC7): #101 arrives out of order after #102, plus 60 newer PRs (#103..#162) pushing #101 past a 50-item window.
	t2 := base.Add(20 * time.Minute)
	batch := []mockPR{{Number: 101, State: "open", Title: "first", Author: "alice", Labels: []string{"bug"}, CreatedAt: base.Add(5 * time.Minute), UpdatedAt: t2}}
	for n := 103; n <= 162; n++ {
		batch = append(batch, mockPR{Number: n, State: "open", Title: fmt.Sprintf("p%d", n), Author: "bot", CreatedAt: t2, UpdatedAt: t2})
	}
	setPulls(batch...)
	st, ev = run(st)
	if len(ev) != 61 || ev[0].Type != "pr.opened" || ev[0].Subject != "101" {
		t.Fatalf("expected 61 opened starting with 101, got %d first=%v", len(ev), ev[:min(3, len(ev))])
	}
	if _, hasBody := ev[0].Payload["body"]; hasBody {
		t.Fatalf("pr.opened must not receive release notes: %v", ev[0].Payload)
	}

	// Poll 3 (024-AC7): #101 closes past 60 newer PRs; closed_at becomes occurred_at; no body/cves despite colliding tag.
	t3 := base.Add(30 * time.Minute)
	setPulls(mockPR{Number: 101, State: "closed", Title: "first", Author: "alice", CreatedAt: base.Add(5 * time.Minute), UpdatedAt: t3, ClosedAt: &t3})
	st, ev = run(st)
	check(t, summary(t, ev), []string{
		`pr.state_changed 101:open>closed {"from":"open","number":101,"title":"first","to":"closed","url":"https://github.com/o/r/pull/101"}`,
	})
	if ev[0].OccurredAt == nil || !ev[0].OccurredAt.Equal(t3) {
		t.Fatalf("closed occurred_at %v, want %v", ev[0].OccurredAt, t3)
	}

	// Poll 4 (024-AC7): #101 reopens (occurred_at nil).
	t4 := base.Add(40 * time.Minute)
	setPulls(mockPR{Number: 101, State: "open", Title: "first", Author: "alice", CreatedAt: base.Add(5 * time.Minute), UpdatedAt: t4})
	st, ev = run(st)
	check(t, summary(t, ev), []string{
		`pr.state_changed 101:closed>open {"from":"closed","number":101,"title":"first","to":"open","url":"https://github.com/o/r/pull/101"}`,
	})
	if ev[0].OccurredAt != nil {
		t.Fatalf("reopen occurred_at %v, want nil", ev[0].OccurredAt)
	}

	// Poll 5 (024-AC7, 024-AC8): #101 merges; #200 opens and merges in the same poll; #201 opens and closes in the same poll.
	t5 := base.Add(50 * time.Minute)
	t5c := base.Add(51 * time.Minute)
	setPulls(
		mockPR{Number: 201, State: "closed", Title: "quick close", Author: "carol", CreatedAt: t5, UpdatedAt: t5c, ClosedAt: &t5c},
		mockPR{Number: 200, State: "closed", Title: "quick merge", Author: "dave", Labels: []string{"fast"}, CreatedAt: t5, UpdatedAt: t5c, ClosedAt: &t5c, MergedAt: &t5c},
		mockPR{Number: 101, State: "closed", Title: "first", Author: "alice", CreatedAt: base.Add(5 * time.Minute), UpdatedAt: t5, ClosedAt: &t5, MergedAt: &t5},
	)
	_, ev = run(st)
	check(t, summary(t, ev), []string{
		`pr.state_changed 101:open>merged {"from":"open","number":101,"title":"first","to":"merged","url":"https://github.com/o/r/pull/101"}`,
		`pr.opened 200 {"author":"dave","created_at":"2026-11-01T12:50:00Z","labels":["fast"],"number":200,"title":"quick merge","url":"https://github.com/o/r/pull/200"}`,
		`pr.state_changed 200:open>merged {"from":"open","number":200,"title":"quick merge","to":"merged","url":"https://github.com/o/r/pull/200"}`,
		`pr.opened 201 {"author":"carol","created_at":"2026-11-01T12:50:00Z","labels":[],"number":201,"title":"quick close","url":"https://github.com/o/r/pull/201"}`,
		`pr.state_changed 201:open>closed {"from":"open","number":201,"title":"quick close","to":"closed","url":"https://github.com/o/r/pull/201"}`,
	})
	if ev[0].OccurredAt == nil || !ev[0].OccurredAt.Equal(t5) || ev[1].OccurredAt == nil || !ev[1].OccurredAt.Equal(t5) ||
		ev[2].OccurredAt == nil || !ev[2].OccurredAt.Equal(t5c) || ev[4].OccurredAt == nil || !ev[4].OccurredAt.Equal(t5c) {
		t.Fatalf("occurred_at mismatch: %+v", ev)
	}
}

// 024-AC9: upgrading a pre-024 github_repo state with non-empty legacy prs emits pr.opened (and
// state_changed if already merged) for PRs > max(prs), silently seeds still-open legacy PRs into
// tracked_prs so their later closes/merges fire while keeping closed legacy PRs silent, and an empty
// legacy prs: [] baselines quietly in 1 page with 0 events.
func TestTrackedPRLegacyUpgrade(t *testing.T) {
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	mergedAt := base.Add(5 * time.Minute)
	laterMerge := base.Add(20 * time.Minute)
	var mu sync.Mutex
	pr8Merged := false
	pageHits := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		merged8 := pr8Merged
		pageHits++
		mu.Unlock()
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2>; rel="next"`, srv.URL))
		pr8 := mockPR{Number: 8, State: "open", Title: "still open", Author: "carol", CreatedAt: base.Add(-2 * time.Hour), UpdatedAt: base.Add(-time.Hour)}
		if merged8 {
			pr8.State = "closed"
			pr8.UpdatedAt = laterMerge
			pr8.ClosedAt = &laterMerge
			pr8.MergedAt = &laterMerge
		}
		list := []map[string]any{
			(mockPR{Number: 15, State: "closed", Title: "fast", Author: "bob", CreatedAt: base, UpdatedAt: mergedAt, ClosedAt: &mergedAt, MergedAt: &mergedAt}).ghJSON(),
			(mockPR{Number: 14, State: "open", Title: "new", Author: "alice", CreatedAt: base, UpdatedAt: base}).ghJSON(),
			(mockPR{Number: 12, State: "closed", Title: "pre merged", Author: "old", CreatedAt: base.Add(-time.Hour), UpdatedAt: mergedAt, ClosedAt: &mergedAt, MergedAt: &mergedAt}).ghJSON(),
			(mockPR{Number: 10, State: "closed", Title: "pre closed", Author: "old", CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-30 * time.Minute), ClosedAt: &mergedAt}).ghJSON(),
			pr8.ghJSON(),
			(mockPR{Number: 3, State: "open", Title: "older than legacy list", Author: "old", CreatedAt: base.Add(-48 * time.Hour), UpdatedAt: base.Add(-24 * time.Hour)}).ghJSON(),
		}
		_ = json.NewEncoder(w).Encode(list)
	}))
	defer srv.Close()

	c := Collectors()["github_repo"]
	cfg := cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL, "releases": false, "new_prs": true})

	t.Run("non-empty legacy prs", func(t *testing.T) {
		t.Cleanup(func() {
			mu.Lock()
			pr8Merged = false
			mu.Unlock()
		})
		old := json.RawMessage(`{"prs":[12,10,8,8]}`)
		f := fetcher(t)
		f.Prev = old
		cur, err := c.Collect(t.Context(), f, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(cur), `"prs"`) {
			t.Fatalf("legacy prs still written: %s", cur)
		}
		// Raw Diff must not emit a placeholder for silently seeded open legacy PR #8.
		rawEv, err := c.Diff(old, cur)
		if err != nil {
			t.Fatal(err)
		}
		rawSubjects := make([]string, len(rawEv))
		for i, e := range rawEv {
			rawSubjects[i] = e.Type + " " + e.Subject
		}
		check(t, rawSubjects, []string{
			prOpenedListed + " 14",
			prOpenedListed + " 15",
			prStateListed + " 15:open>merged",
		})
		ev, err := enrichTracked(c, old, cur, f)
		if err != nil {
			t.Fatal(err)
		}
		check(t, summary(t, ev), []string{
			`pr.opened 14 {"author":"alice","created_at":"2026-11-01T12:00:00Z","labels":[],"number":14,"title":"new","url":"https://github.com/o/r/pull/14"}`,
			`pr.opened 15 {"author":"bob","created_at":"2026-11-01T12:00:00Z","labels":[],"number":15,"title":"fast","url":"https://github.com/o/r/pull/15"}`,
			`pr.state_changed 15:open>merged {"from":"open","number":15,"title":"fast","to":"merged","url":"https://github.com/o/r/pull/15"}`,
		})
		var st ReleaseState
		if err := json.Unmarshal(cur, &st); err != nil || st.TrackedPRs == nil {
			t.Fatalf("unmarshal upgraded state: %s %v", cur, err)
		}
		wantItems := []TrackedItem{{Number: 8, State: "open"}, {Number: 14, State: "open"}, {Number: 15, State: "merged"}}
		if !slices.Equal(st.TrackedPRs.Items, wantItems) {
			t.Fatalf("upgraded items = %+v, want %+v", st.TrackedPRs.Items, wantItems)
		}

		// Next poll: seeded legacy open PR #8 merges -> emits pr.state_changed.
		mu.Lock()
		pr8Merged = true
		mu.Unlock()
		f2 := fetcher(t)
		f2.Prev = cur
		cur2, err := c.Collect(t.Context(), f2, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		ev2, err := enrichTracked(c, cur, cur2, f2)
		if err != nil {
			t.Fatal(err)
		}
		check(t, summary(t, ev2), []string{
			`pr.state_changed 8:open>merged {"from":"open","number":8,"title":"still open","to":"merged","url":"https://github.com/o/r/pull/8"}`,
		})
	})

	t.Run("empty legacy prs baselines quietly", func(t *testing.T) {
		mu.Lock()
		pageHits = 0
		mu.Unlock()
		old := json.RawMessage(`{"prs":[]}`)
		f := fetcher(t)
		f.Prev = old
		cur, err := c.Collect(t.Context(), f, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		hits := pageHits
		mu.Unlock()
		if hits != 1 {
			t.Fatalf("empty legacy prs read %d pages, want 1", hits)
		}
		ev, err := enrichTracked(c, old, cur, f)
		if err != nil {
			t.Fatal(err)
		}
		check(t, summary(t, ev), []string{})
		var st ReleaseState
		if err := json.Unmarshal(cur, &st); err != nil || st.TrackedPRs == nil || st.TrackedPRs.FloorNumber != 15 || st.TrackedPRs.Since == nil || len(st.TrackedPRs.Items) != 0 {
			t.Fatalf("upgraded empty state: %s %v", cur, err)
		}
	})
}

// 024-AC10: pagination across >100 updated PRs via Link rel="next", LastOKAt cutoff, 5-page cap,
// cross-page deduplication keeping the newest copy, and full failure on page 2 error.
func TestTrackedPRPaginationAndFailures(t *testing.T) {
	base := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	makePage := func(startNum int, count int, updated time.Time, state string) []map[string]any {
		out := make([]map[string]any, 0, count)
		for i := range count {
			n := startNum - i
			p := mockPR{Number: n, State: state, Title: fmt.Sprintf("pr %d", n), Author: "u", CreatedAt: updated, UpdatedAt: updated}
			out = append(out, p.ghJSON())
		}
		return out
	}

	t.Run("baseline stops at 1 page", func(t *testing.T) {
		hits := 0
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2>; rel="next"`, srv.URL))
			_ = json.NewEncoder(w).Encode(makePage(200, 100, base, "open"))
		}))
		defer srv.Close()
		b, err := Collectors()["github_repo"].Collect(t.Context(), fetcher(t),
			cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL, "releases": false, "new_prs": true}), nil)
		if err != nil || hits != 1 {
			t.Fatalf("hits=%d err=%v state=%s", hits, err, b)
		}
	})

	t.Run("2 pages with overlap dedup and LastOKAt cutoff", func(t *testing.T) {
		hits := 0
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			page := r.URL.Query().Get("page")
			switch page {
			case "", "1":
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2>; rel="next"`, srv.URL))
				// 100 entries all >= LastOKAt; #101 is closed on page 1 (newest copy).
				list := makePage(300, 99, base.Add(5*time.Minute), "open")
				closedAt := base.Add(4 * time.Minute)
				list = append(list, (mockPR{Number: 101, State: "closed", Title: "dup", Author: "u", CreatedAt: base, UpdatedAt: closedAt, ClosedAt: &closedAt}).ghJSON())
				_ = json.NewEncoder(w).Encode(list)
			case "2":
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=3>; rel="next"`, srv.URL))
				// #101 also appears as open on page 2 (stale copy: must be ignored in favour of page 1); #102 merged on page 2; oldest updated < LastOKAt stops before page 3.
				mergedAt := base.Add(2 * time.Minute)
				list := []map[string]any{
					(mockPR{Number: 101, State: "open", Title: "dup", Author: "u", CreatedAt: base, UpdatedAt: base.Add(3 * time.Minute)}).ghJSON(),
					(mockPR{Number: 102, State: "closed", Title: "p2", Author: "u", CreatedAt: base, UpdatedAt: mergedAt, ClosedAt: &mergedAt, MergedAt: &mergedAt}).ghJSON(),
				}
				list = append(list, makePage(99, 98, base.Add(-10*time.Minute), "open")...)
				_ = json.NewEncoder(w).Encode(list)
			default:
				t.Fatalf("unexpected page %q", page)
			}
		}))
		defer srv.Close()
		prev := json.RawMessage(`{"tracked_prs":{"since":"2026-11-02T11:00:00Z","floor_number":100,"items":[{"number":101,"state":"open"},{"number":102,"state":"open"}]}}`)
		cutoff := base.Add(time.Minute)
		f := fetcher(t)
		f.Prev = prev
		f.LastOKAt = &cutoff
		c := Collectors()["github_repo"]
		cur, err := c.Collect(t.Context(), f, cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL, "releases": false, "new_prs": true}), nil)
		if err != nil {
			t.Fatal(err)
		}
		if hits != 2 {
			t.Fatalf("hits %d, want 2", hits)
		}
		ev, err := enrichTracked(c, prev, cur, f)
		if err != nil {
			t.Fatal(err)
		}
		// #101 kept page 1's closed state, #102 saw page 2's merge, plus 99 new PRs (202..300).
		if len(ev) != 101 || ev[0].Type != "pr.state_changed" || ev[0].Subject != "101:open>closed" || ev[1].Subject != "102:open>merged" {
			t.Fatalf("first events: %q (total %d)", summary(t, ev[:min(4, len(ev))]), len(ev))
		}
	})

	t.Run("5-page cap", func(t *testing.T) {
		hits := 0
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			p, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if p < 1 {
				p = 1
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=%d>; rel="next"`, srv.URL, p+1))
			_ = json.NewEncoder(w).Encode(makePage(1000-p*100, 100, base.Add(5*time.Minute), "open"))
		}))
		defer srv.Close()
		prev := json.RawMessage(`{"tracked_prs":{"since":"2026-11-02T11:00:00Z","floor_number":10,"items":[]}}`)
		cutoff := base
		f := fetcher(t)
		f.Prev = prev
		f.LastOKAt = &cutoff
		if _, err := Collectors()["github_repo"].Collect(t.Context(), f, cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL, "releases": false, "new_prs": true}), nil); err != nil {
			t.Fatal(err)
		}
		if hits != maxTrackedPages {
			t.Fatalf("hits %d, want %d", hits, maxTrackedPages)
		}
	})

	t.Run("failure on page 2 fails whole run", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2>; rel="next"`, srv.URL))
			_ = json.NewEncoder(w).Encode(makePage(200, 100, base.Add(5*time.Minute), "open"))
		}))
		defer srv.Close()
		prev := json.RawMessage(`{"tracked_prs":{"since":"2026-11-02T11:00:00Z","floor_number":50,"items":[]}}`)
		cutoff := base
		f := fetcher(t)
		f.Prev = prev
		f.LastOKAt = &cutoff
		b, err := Collectors()["github_repo"].Collect(t.Context(), f, cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL, "releases": false, "new_prs": true}), nil)
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") || b != nil || f.Items != nil || f.StateItems != nil {
			t.Fatalf("page 2 failure: err=%v state=%s items=%v states=%v", err, b, f.Items, f.StateItems)
		}
	})
}

// 024-AC11: full gitlab_project new_mrs mirror: fixtures, lifecycle (opened/closed/reopened/locked/merged),
// same-poll open+merge, out-of-order late admission, X-Next-Page pagination, and page 2 failure.
func TestTrackedMRLifecycleAndPagination(t *testing.T) {
	t.Run("fixtures", func(t *testing.T) {
		up := testupstream.New()
		srv := httptest.NewServer(up)
		defer srv.Close()
		c := Collectors()["gitlab_project"]
		if _, ok := c.(NeedsPrev); !ok {
			t.Fatal("gitlab_project must implement NeedsPrev")
		}
		if _, ok := c.(Deadman); ok {
			t.Fatal("gitlab_project must not implement Deadman")
		}
		cfg := cfgJSON(t, map[string]any{"base_url": srv.URL, "project": "gitlab-org/gitlab-runner", "releases": false, "new_mrs": true})
		up.SetFixture("a")
		sa, err := c.Collect(t.Context(), fetcher(t), cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		if string(sa) != `{"tracked_mrs":{"since":"2026-11-01T10:15:00Z","floor_number":7764,"items":[]}}` {
			t.Fatalf("baseline %s", sa)
		}
		up.SetFixture("b")
		fb := fetcher(t)
		fb.Prev = sa
		sb, err := c.Collect(t.Context(), fb, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := enrichTracked(c, sa, sb, fb)
		if err != nil {
			t.Fatal(err)
		}
		want := `mr.opened 7765 {"author":"alice-q","created_at":"2026-11-03T08:30:00Z","iid":7765,"labels":["feature","cache"],` +
			`"title":"feat: support custom cache key prefix","url":"https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/7765"}`
		check(t, summary(t, ev), []string{want})
	})

	t.Run("lifecycle, out-of-order, same-poll open+merge, WithNotes allowlist", func(t *testing.T) {
		base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		var mrs []mockPR
		setMRs := func(ms ...mockPR) {
			mu.Lock()
			defer mu.Unlock()
			mrs = ms
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/releases") {
				_, _ = w.Write([]byte(`[{"tag_name":"11","released_at":"2026-11-01T12:00:00Z","description":"CVE-2026-9"}]`))
				return
			}
			mu.Lock()
			out := make([]map[string]any, 0, len(mrs))
			for _, m := range mrs {
				out = append(out, m.glJSON())
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(out)
		}))
		defer srv.Close()
		c := Collectors()["gitlab_project"]
		cfg := cfgJSON(t, map[string]any{"base_url": srv.URL, "project": "g/p", "new_mrs": true})
		run := func(prev json.RawMessage) (json.RawMessage, []Event) {
			t.Helper()
			f := fetcher(t)
			f.Prev = prev
			cur, err := c.Collect(t.Context(), f, cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			if prev == nil {
				return cur, nil
			}
			ev, err := enrichTracked(c, prev, cur, f)
			if err != nil {
				t.Fatal(err)
			}
			return cur, ev
		}
		setMRs(mockPR{Number: 10, State: "opened", Title: "pre", Author: "x", CreatedAt: base.Add(-time.Hour), UpdatedAt: base})
		st, _ := run(nil)

		t1 := base.Add(10 * time.Minute)
		setMRs(
			mockPR{Number: 12, State: "opened", Title: "second", Author: "bob", CreatedAt: t1, UpdatedAt: t1},
			mockPR{Number: 10, State: "merged", Title: "pre", Author: "x", CreatedAt: base.Add(-time.Hour), UpdatedAt: t1, MergedAt: &t1},
		)
		st, ev := run(st)
		check(t, summary(t, ev), []string{
			`mr.opened 12 {"author":"bob","created_at":"2026-11-01T12:10:00Z","iid":12,"labels":[],"title":"second","url":"https://gitlab.com/g/p/-/merge_requests/12"}`,
		})

		// Out-of-order #11 arrives, plus #13 opens and merges in one poll.
		t2 := base.Add(20 * time.Minute)
		setMRs(
			mockPR{Number: 13, State: "merged", Title: "instant", Author: "carol", CreatedAt: t1, UpdatedAt: t2, MergedAt: &t2},
			mockPR{Number: 11, State: "opened", Title: "late", Author: "alice", Labels: []string{"ops"}, CreatedAt: base.Add(5 * time.Minute), UpdatedAt: t2},
		)
		st, ev = run(st)
		check(t, summary(t, ev), []string{
			`mr.opened 11 {"author":"alice","created_at":"2026-11-01T12:05:00Z","iid":11,"labels":["ops"],"title":"late","url":"https://gitlab.com/g/p/-/merge_requests/11"}`,
			`mr.opened 13 {"author":"carol","created_at":"2026-11-01T12:10:00Z","iid":13,"labels":[],"title":"instant","url":"https://gitlab.com/g/p/-/merge_requests/13"}`,
			`mr.state_changed 13:opened>merged {"from":"opened","iid":13,"title":"instant","to":"merged","url":"https://gitlab.com/g/p/-/merge_requests/13"}`,
		})
		if ev[2].OccurredAt == nil || !ev[2].OccurredAt.Equal(t2) {
			t.Fatalf("merged occurred_at %v", ev[2].OccurredAt)
		}

		// #11 closes, reopens, locks, merges.
		t3 := base.Add(30 * time.Minute)
		setMRs(mockPR{Number: 11, State: "closed", Title: "late", Author: "alice", CreatedAt: base.Add(5 * time.Minute), UpdatedAt: t3, ClosedAt: &t3})
		st, ev = run(st)
		check(t, summary(t, ev), []string{`mr.state_changed 11:opened>closed {"from":"opened","iid":11,"title":"late","to":"closed","url":"https://gitlab.com/g/p/-/merge_requests/11"}`})

		t4 := base.Add(40 * time.Minute)
		setMRs(mockPR{Number: 11, State: "opened", Title: "late", Author: "alice", CreatedAt: base.Add(5 * time.Minute), UpdatedAt: t4})
		st, ev = run(st)
		check(t, summary(t, ev), []string{`mr.state_changed 11:closed>opened {"from":"closed","iid":11,"title":"late","to":"opened","url":"https://gitlab.com/g/p/-/merge_requests/11"}`})

		t5 := base.Add(50 * time.Minute)
		setMRs(mockPR{Number: 11, State: "locked", Title: "late", Author: "alice", CreatedAt: base.Add(5 * time.Minute), UpdatedAt: t5})
		_, ev = run(st)
		check(t, summary(t, ev), []string{`mr.state_changed 11:opened>locked {"from":"opened","iid":11,"title":"late","to":"locked","url":"https://gitlab.com/g/p/-/merge_requests/11"}`})
	})

	t.Run("X-Next-Page pagination, dedup and page 2 failure", func(t *testing.T) {
		base := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
		makeGLPage := func(startNum, count int, updated time.Time, state string) []map[string]any {
			out := make([]map[string]any, 0, count)
			for i := range count {
				n := startNum - i
				out = append(out, (mockPR{Number: n, State: state, Title: fmt.Sprintf("mr %d", n), Author: "u", CreatedAt: updated, UpdatedAt: updated}).glJSON())
			}
			return out
		}
		hits := 0
		failP2 := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			page := r.URL.Query().Get("page")
			if page == "2" && failP2 {
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			}
			switch page {
			case "", "1":
				w.Header().Set("X-Next-Page", "2")
				list := makeGLPage(300, 99, base.Add(5*time.Minute), "opened")
				closedAt := base.Add(4 * time.Minute)
				list = append(list, (mockPR{Number: 101, State: "closed", Title: "m1", Author: "u", CreatedAt: base, UpdatedAt: closedAt, ClosedAt: &closedAt}).glJSON())
				_ = json.NewEncoder(w).Encode(list)
			case "2":
				w.Header().Set("X-Next-Page", "3")
				mergedAt := base.Add(2 * time.Minute)
				list := []map[string]any{
					(mockPR{Number: 101, State: "opened", Title: "m1", Author: "u", CreatedAt: base, UpdatedAt: base.Add(3 * time.Minute)}).glJSON(),
					(mockPR{Number: 102, State: "merged", Title: "m2", Author: "u", CreatedAt: base, UpdatedAt: mergedAt, MergedAt: &mergedAt}).glJSON(),
				}
				list = append(list, makeGLPage(99, 98, base.Add(-10*time.Minute), "opened")...)
				_ = json.NewEncoder(w).Encode(list)
			default:
				t.Fatalf("unexpected page %q", page)
			}
		}))
		defer srv.Close()

		c := Collectors()["gitlab_project"]
		cfg := cfgJSON(t, map[string]any{"base_url": srv.URL, "project": "g/p", "releases": false, "new_mrs": true})
		prev := json.RawMessage(`{"tracked_mrs":{"since":"2026-11-02T11:00:00Z","floor_number":100,"items":[{"number":101,"state":"opened"},{"number":102,"state":"opened"}]}}`)
		cutoff := base.Add(time.Minute)

		f := fetcher(t)
		f.Prev = prev
		f.LastOKAt = &cutoff
		cur, err := c.Collect(t.Context(), f, cfg, nil)
		if err != nil || hits != 2 {
			t.Fatalf("hits=%d err=%v", hits, err)
		}
		ev, err := enrichTracked(c, prev, cur, f)
		if err != nil {
			t.Fatal(err)
		}
		if len(ev) != 101 || ev[0].Subject != "101:opened>closed" || ev[1].Subject != "102:opened>merged" {
			t.Fatalf("events: %q (total %d)", summary(t, ev[:min(4, len(ev))]), len(ev))
		}

		// Failure on page 2 fails the whole run.
		failP2 = true
		f2 := fetcher(t)
		f2.Prev = prev
		f2.LastOKAt = &cutoff
		b, err := c.Collect(t.Context(), f2, cfg, nil)
		if err == nil || b != nil || f2.Items != nil || f2.StateItems != nil {
			t.Fatalf("page 2 error: err=%v state=%s items=%v states=%v", err, b, f2.Items, f2.StateItems)
		}
	})
}

// 024-AC12: tracked items stay capped at 500 unchanged entries (evicting unchanged merged, then
// closed, then open/opened/locked, lowest number first); a PR merging at the cap is protected for
// that run, emits pr.state_changed, and becomes eligible on the next run; an evicted PR never re-emits opened.
func TestTrackedEvictionCap(t *testing.T) {
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	items := make([]TrackedItem, 0, maxTracked)
	// #1..#10 open, #11..#12 closed, #13..#14 merged, #15..#500 open.
	for n := 1; n <= maxTracked; n++ {
		st := "open"
		switch n {
		case 11, 12:
			st = "closed"
		case 13, 14:
			st = "merged"
		}
		items = append(items, TrackedItem{Number: n, State: st})
	}
	prev := &TrackedItems{Since: &base, FloorNumber: 0, Items: items}

	// Run 1: #500 merges at the 500 cap while 5 new PRs (#501..#505) open.
	// Expected evictions (5): #13 (merged), #14 (merged), #11 (closed), #12 (closed), #1 (lowest open).
	// #500 changed state in this run so it MUST NOT be evicted!
	t1 := base.Add(time.Hour)
	fetched := []rawTracked{
		{Number: 500, State: "merged", Title: "at cap", Author: "a", URL: "https://x/500", CreatedAt: &base, UpdatedAt: &t1, MergedAt: &t1},
	}
	for n := 501; n <= 505; n++ {
		fetched = append(fetched, rawTracked{Number: n, State: "open", Title: "new", Author: "b", URL: fmt.Sprintf("https://x/%d", n), CreatedAt: &t1, UpdatedAt: &t1})
	}
	next1, opened1, states1 := updateTrackedItems(prev, fetched, "pr")
	if len(next1.Items) != maxTracked {
		t.Fatalf("len %d, want %d", len(next1.Items), maxTracked)
	}
	if next1.FloorNumber != 14 {
		t.Fatalf("floor_number %d, want 14 (max evicted)", next1.FloorNumber)
	}
	hasNum := func(ts []TrackedItem, n int) bool {
		return slices.ContainsFunc(ts, func(it TrackedItem) bool { return it.Number == n })
	}
	for _, evicted := range []int{13, 14, 11, 12, 1} {
		if hasNum(next1.Items, evicted) {
			t.Fatalf("#%d should have been evicted", evicted)
		}
	}
	if !hasNum(next1.Items, 2) || !hasNum(next1.Items, 500) {
		t.Fatalf("#2 and #500 should stay")
	}
	ev1 := WithStateItems(WithItems(diffTracked("pr", "open", prev, next1, nil), opened1), states1)
	if len(ev1) != 6 || ev1[0].Type != "pr.state_changed" || ev1[0].Subject != "500:open>merged" {
		t.Fatalf("run 1 events: %q", summary(t, ev1))
	}

	// Run 2: #506 opens, AND previously evicted #13 gets updated -> #500 (now unchanged merged!) is evicted,
	// and evicted #13 (<= floor_number 14) does NOT re-emit pr.opened.
	t2 := base.Add(2 * time.Hour)
	fetched2 := []rawTracked{
		{Number: 506, State: "open", Title: "next", Author: "c", URL: "https://x/506", CreatedAt: &t2, UpdatedAt: &t2},
		{Number: 13, State: "merged", Title: "evicted", Author: "a", URL: "https://x/13", CreatedAt: &base, UpdatedAt: &t2, MergedAt: &t1},
	}
	next2, opened2, states2 := updateTrackedItems(next1, fetched2, "pr")
	if len(next2.Items) != maxTracked || hasNum(next2.Items, 500) || hasNum(next2.Items, 13) || next2.FloorNumber != 500 {
		t.Fatalf("run 2 state: len=%d has500=%v has13=%v floor=%d", len(next2.Items), hasNum(next2.Items, 500), hasNum(next2.Items, 13), next2.FloorNumber)
	}
	ev2 := WithStateItems(WithItems(diffTracked("pr", "open", next1, next2, nil), opened2), states2)
	check(t, summary(t, ev2), []string{
		`pr.opened 506 {"author":"c","created_at":"2026-11-01T14:00:00Z","labels":[],"number":506,"title":"next","url":"https://x/506"}`,
	})
}

// 024-AC10, 024-AC11, 024-AC12: oversized upstream pages (1200 items) are capped at trackedPerPage (100)
// per page during streaming decode so tracked items stay <= 500; invalid or non-array JSON is rejected.
func TestTrackedPageDecodeBounds(t *testing.T) {
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	ghList := make([]map[string]any, 1200)
	glList := make([]map[string]any, 1200)
	for i := range 1200 {
		p := mockPR{Number: 2000 - i, State: "open", Title: "x", Author: "u", CreatedAt: base, UpdatedAt: base}
		ghList[i] = p.ghJSON()
		p.State = "opened"
		glList[i] = p.glJSON()
	}
	ghBody, _ := json.Marshal(ghList)
	glBody, _ := json.Marshal(glList)

	ghItems, ghLen, _, err := decodeGitHubPulls(ghBody)
	if err != nil || ghLen != trackedPerPage || len(ghItems) != trackedPerPage {
		t.Fatalf("github oversized page: len=%d items=%d err=%v", ghLen, len(ghItems), err)
	}
	glItems, glLen, _, err := decodeGitLabMRs(glBody)
	if err != nil || glLen != trackedPerPage || len(glItems) != trackedPerPage {
		t.Fatalf("gitlab oversized page: len=%d items=%d err=%v", glLen, len(glItems), err)
	}

	// Even with 5 pages of 1200 items each, the stored state stays capped at maxTracked (500).
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if p < 1 {
			p = 1
		}
		if strings.HasSuffix(r.URL.Path, "/pulls") {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=all&sort=updated&direction=desc&per_page=100&page=%d>; rel="next"`, srv.URL, p+1))
			list := make([]map[string]any, 1200)
			for i := range 1200 {
				list[i] = (mockPR{Number: 10000 - (p-1)*1200 - i, State: "open", Title: "x", Author: "u", CreatedAt: base, UpdatedAt: base}).ghJSON()
			}
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		w.Header().Set("X-Next-Page", strconv.Itoa(p+1))
		list := make([]map[string]any, 1200)
		for i := range 1200 {
			list[i] = (mockPR{Number: 10000 - (p-1)*1200 - i, State: "opened", Title: "x", Author: "u", CreatedAt: base, UpdatedAt: base}).glJSON()
		}
		_ = json.NewEncoder(w).Encode(list)
	}))
	defer srv.Close()

	prevGH := json.RawMessage(`{"tracked_prs":{"since":"2026-11-01T11:00:00Z","floor_number":1,"items":[]}}`)
	fGH := fetcher(t)
	fGH.Prev = prevGH
	bGH, err := Collectors()["github_repo"].Collect(t.Context(), fGH, cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL, "releases": false, "new_prs": true}), nil)
	if err != nil {
		t.Fatal(err)
	}
	var stGH ReleaseState
	if err := json.Unmarshal(bGH, &stGH); err != nil || stGH.TrackedPRs == nil || len(stGH.TrackedPRs.Items) > maxTracked {
		t.Fatalf("github state items %d (max %d), err=%v", len(stGH.TrackedPRs.Items), maxTracked, err)
	}

	prevGL := json.RawMessage(`{"tracked_mrs":{"since":"2026-11-01T11:00:00Z","floor_number":1,"items":[]}}`)
	fGL := fetcher(t)
	fGL.Prev = prevGL
	bGL, err := Collectors()["gitlab_project"].Collect(t.Context(), fGL, cfgJSON(t, map[string]any{"project": "g/p", "base_url": srv.URL, "releases": false, "new_mrs": true}), nil)
	if err != nil {
		t.Fatal(err)
	}
	var stGL ReleaseState
	if err := json.Unmarshal(bGL, &stGL); err != nil || stGL.TrackedMRs == nil || len(stGL.TrackedMRs.Items) > maxTracked {
		t.Fatalf("gitlab state items %d (max %d), err=%v", len(stGL.TrackedMRs.Items), maxTracked, err)
	}

	// Non-array, malformed, trailing-garbage, and bad-element JSON payloads are rejected on both decoders.
	for _, bad := range []string{`{"message":"err"}`, `null`, `123`, `[`, `[] trailing`, `[{"number":"bad"}]`, `[{"iid":"bad"}]`} {
		if bad != `[{"iid":"bad"}]` {
			if _, _, _, err := decodeGitHubPulls([]byte(bad)); err == nil {
				t.Errorf("decodeGitHubPulls accepted %s", bad)
			}
		}
		if bad != `[{"number":"bad"}]` {
			if _, _, _, err := decodeGitLabMRs([]byte(bad)); err == nil {
				t.Errorf("decodeGitLabMRs accepted %s", bad)
			}
		}
	}
}

// 024-AC6: a pre-existing PR pushed off the 100-item baseline page (number > floor_number,
// created_at < since) stays silent when updated later.
func TestTrackedPRPreExistingAboveFloorSkipped(t *testing.T) {
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var pulls []mockPR
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		out := make([]map[string]any, 0, len(pulls))
		for _, p := range pulls {
			out = append(out, p.ghJSON())
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	// Baseline: 100 older PRs (#1..#100) recently touched at base, leaving pre-existing #150 off page 1.
	mu.Lock()
	for n := 100; n >= 1; n-- {
		pulls = append(pulls, mockPR{
			Number:    n,
			State:     "open",
			Title:     fmt.Sprintf("old %d", n),
			Author:    "a",
			CreatedAt: base.Add(-48 * time.Hour),
			UpdatedAt: base,
		})
	}
	mu.Unlock()

	c := Collectors()["github_repo"]
	cfg := cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL, "releases": false, "new_prs": true})
	f0 := fetcher(t)
	s0, err := c.Collect(t.Context(), f0, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Later poll: #150 (created before since, number > floor_number 100) gets updated.
	mu.Lock()
	pulls = []mockPR{{
		Number:    150,
		State:     "open",
		Title:     "pre-existing higher number",
		Author:    "bob",
		CreatedAt: base.Add(-2 * time.Hour),
		UpdatedAt: base.Add(10 * time.Minute),
	}}
	mu.Unlock()

	f1 := fetcher(t)
	f1.Prev = s0
	s1, err := c.Collect(t.Context(), f1, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := enrichTracked(c, s0, s1, f1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 0 {
		t.Fatalf("expected 0 events for pre-existing PR #150, got %v", summary(t, ev))
	}
	var st ReleaseState
	if err := json.Unmarshal(s1, &st); err != nil {
		t.Fatal(err)
	}
	if st.TrackedPRs == nil || len(st.TrackedPRs.Items) != 0 {
		t.Fatalf("expected empty tracked items, got %+v", st.TrackedPRs)
	}
}
