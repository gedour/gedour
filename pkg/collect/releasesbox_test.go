package collect

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gedour/gedour/internal/testupstream"
)

// 022-AC14: releases off, the run reads no releases and stores no releases key; the other lists are read
// unconditionally, a cached ETag on them ignored.
func TestGitHubRepoReleasesOff(t *testing.T) {
	rec := &advisoryRecorder{up: testupstream.New()}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	f := fetcher(t)
	f.Cache = map[string]Validators{srv.URL + "/repos/o/r/issues?state=all&sort=created&direction=desc&per_page=50": {ETag: `"x"`}}
	b, err := Collectors()["github_repo"].Collect(t.Context(), f, cfgJSON(t, map[string]any{"repo": "o/r", "api_url": srv.URL,
		"releases": false, "include_prereleases": true, "new_issues": true}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rec.paths, []string{"/repos/o/r/issues "}) {
		t.Fatalf("requests %v", rec.paths)
	}
	if string(b) != `{"issues":[9511,9509]}` || f.Notes != nil {
		t.Fatalf("state %s, notes %v", b, f.Notes)
	}
}

// 022-AC13: releases on, both release kinds store today's bytes, "releases":null for a project without releases,
// and a stored state decodes and encodes back to the same bytes.
func TestReleaseStateBytes(t *testing.T) {
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) }))
	defer empty.Close()
	for kind, cfg := range map[string]map[string]any{
		"github_repo":    {"repo": "o/r", "api_url": empty.URL},
		"gitlab_project": {"project": "g/p", "base_url": empty.URL},
	} {
		b, err := Collectors()[kind].Collect(t.Context(), fetcher(t), cfgJSON(t, cfg), nil)
		if err != nil || string(b) != `{"releases":null}` {
			t.Fatalf("%s: %s %v", kind, b, err)
		}
	}
	for _, raw := range []string{`{"releases":null}`, `{"releases":[]}`, `{"releases":null,"issues":[1]}`,
		`{"releases":[{"tag":"v1","name":"","prerelease":false,"draft":false,"published_at":null,"url":""}],"prs":[],"advisories":[]}`,
		`{"issues":[1]}`, `{}`} {
		var st ReleaseState
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			t.Fatal(err)
		}
		if b, err := json.Marshal(st); err != nil || string(b) != raw {
			t.Errorf("%s re-encodes as %s %v", raw, b, err)
		}
	}
}

// 022-AC15, 024-AC4: only an absent releases key is a baseline; a stored null or [] is an empty list whose first release
// fires, on github_repo and gitlab_project.
func TestReleasesBaseline(t *testing.T) {
	encode := func(s ReleaseState, err error) []byte {
		t.Helper()
		b, merr := json.Marshal(s)
		if err != nil || merr != nil {
			t.Fatal(err, merr)
		}
		return b
	}
	gh := encode(normalizeGitHubReleases(testupstream.Fixture("github_repo", "a"), true))
	gl := encode(normalizeGitLabReleases(testupstream.Fixture("gitlab_project", "a")))
	for _, tt := range []struct {
		kind, old string
		cur       []byte
		fires     bool
	}{
		{"github_repo", `{"issues":[1]}`, gh, false},
		{"github_repo", `{}`, gh, false},
		{"github_repo", `{"releases":null}`, gh, true},
		{"github_repo", `{"releases":[]}`, gh, true},
		{"github_repo", `{"releases":null,"issues":[1]}`, gh, true},
		{"gitlab_project", `{}`, gl, false},
		{"gitlab_project", `{"releases":null}`, gl, true},
		{"gitlab_project", `{"releases":[]}`, gl, true},
	} {
		ev, err := Collectors()[tt.kind].Diff(json.RawMessage(tt.old), tt.cur)
		if err != nil {
			t.Fatal(err)
		}
		published := slices.ContainsFunc(ev, func(e Event) bool { return e.Type == "release.published" })
		if published != tt.fires {
			t.Errorf("%s from %s: %v", tt.kind, tt.old, summary(t, ev))
		}
	}
	// Releases off now: whatever is stored, no release event.
	if ev, err := Collectors()["github_repo"].Diff(gh, json.RawMessage(`{"issues":[1]}`)); err != nil || len(ev) != 0 {
		t.Fatalf("releases unchecked: %v %v", summary(t, ev), err)
	}
	if ev, err := Collectors()["gitlab_project"].Diff(gl, json.RawMessage(`{}`)); err != nil || len(ev) != 0 {
		t.Fatalf("gitlab releases unchecked: %v %v", summary(t, ev), err)
	}
	if !strings.Contains(string(gh), `"releases":[`) {
		t.Fatalf("fixture state %s", gh)
	}
}

// 024-AC4, 024-AC11: gitlab_project skips /releases when releases is false (still reading /merge_requests), and reads
// /releases unconditionally when new_mrs is on.
func TestGitLabProjectReleasesBox(t *testing.T) {
	rec := &advisoryRecorder{up: testupstream.New()}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	f := fetcher(t)
	b, err := Collectors()["gitlab_project"].Collect(t.Context(), f, cfgJSON(t, map[string]any{
		"base_url": srv.URL, "project": "gitlab-org/gitlab-runner", "releases": false, "new_mrs": true,
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rec.paths, []string{"/api/v4/projects/gitlab-org/gitlab-runner/merge_requests "}) ||
		string(b) != `{"tracked_mrs":{"since":"2026-11-01T10:15:00Z","floor_number":7764,"items":[]}}` || f.Notes != nil {
		t.Fatalf("releases off: paths %v state %s notes %v", rec.paths, b, f.Notes)
	}

	// With new_mrs on and releases on, a cached ETag must not produce a 304.
	rec.paths = nil
	f2 := fetcher(t)
	f2.Cache = map[string]Validators{srv.URL + "/api/v4/projects/gitlab-org%2Fgitlab-runner/releases?per_page=50": {ETag: `"x"`}}
	if _, err := Collectors()["gitlab_project"].Collect(t.Context(), f2, cfgJSON(t, map[string]any{
		"base_url": srv.URL, "project": "gitlab-org/gitlab-runner", "new_mrs": true,
	}), nil); err != nil {
		t.Fatalf("new_mrs on: %v", err)
	}
	if !slices.Equal(rec.paths, []string{
		"/api/v4/projects/gitlab-org/gitlab-runner/releases ",
		"/api/v4/projects/gitlab-org/gitlab-runner/merge_requests ",
	}) || f2.Notes == nil {
		t.Fatalf("new_mrs on: paths %v notes %v", rec.paths, f2.Notes != nil)
	}
}
