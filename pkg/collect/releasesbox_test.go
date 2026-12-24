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
		"gitlab_release": {"project": "g/p", "base_url": empty.URL},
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

// 022-AC15: only an absent releases key is a baseline; a stored null or [] is an empty list whose first release
// fires, on github_repo and gitlab_release.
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
	gl := encode(normalizeGitLabReleases(testupstream.Fixture("gitlab_release", "a")))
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
		{"gitlab_release", `{"releases":null}`, gl, true},
		{"gitlab_release", `{"releases":[]}`, gl, true},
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
	if !strings.Contains(string(gh), `"releases":[`) {
		t.Fatalf("fixture state %s", gh)
	}
}
