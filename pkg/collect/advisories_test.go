package collect

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gedour/gedour/internal/testupstream"
)

func advisories(t *testing.T, body []byte) (ReleaseState, map[string]Event) {
	t.Helper()
	list, published, err := normalizeGitHubAdvisories(body)
	if err != nil {
		t.Fatal(err)
	}
	return ReleaseState{Advisories: &list}, published
}

func ids(s ReleaseState) []string {
	var out []string
	for _, a := range *s.Advisories {
		out = append(out, a.GHSAID+"/"+a.CVEID)
	}
	return out
}

// 022-AC2, 022-AC4, 022-AC11: fixture B publishes one advisory and gives a stored one its CVE id; the draft, triage,
// closed and stateless entries are never stored; A to A and B to B are quiet.
func TestGitHubAdvisoriesFixtures(t *testing.T) {
	a, _ := advisories(t, testupstream.Fixture("github_advisories", "a"))
	b, published := advisories(t, testupstream.Fixture("github_advisories", "b"))
	if got := ids(a); !slices.Equal(got, []string{"GHSA-j2j3-m4m5-r6r7/", "GHSA-c2c3-p4p5-q6q7/CVE-2026-90001"}) {
		t.Fatalf("list A %v", got)
	}
	if got := ids(b); !slices.Equal(got, []string{"GHSA-f2f3-q4q5-w6w7/CVE-2026-1234", "GHSA-j2j3-m4m5-r6r7/CVE-2026-90002", "GHSA-c2c3-p4p5-q6q7/CVE-2026-90001"}) {
		t.Fatalf("list B %v", got)
	}
	events := WithAdvisories(diffReleases(a, b), published)
	check(t, summary(t, events), []string{
		`advisory.cve_assigned GHSA-j2j3-m4m5-r6r7 {"body":"A request with many small headers makes the server allocate without limit.",` +
			`"cve_id":"CVE-2026-90002","cves":["CVE-2026-90002"],"cvss_score":5.3,"cvss_vector":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:L",` +
			`"cwes":["CWE-400"],"ghsa_id":"GHSA-j2j3-m4m5-r6r7","published_at":"2026-10-20T08:30:00Z","severity":"medium",` +
			`"summary":"Unbounded memory use when parsing headers","url":"https://github.com/example/app/security/advisories/GHSA-j2j3-m4m5-r6r7",` +
			`"vulnerabilities":[{"package":"example.com/app","ecosystem":"go","vulnerable":"\u003e= 2.0.0, \u003c 2.1.2","patched":"2.1.2"}]}`,
		`advisory.published GHSA-f2f3-q4q5-w6w7 {"body":"Session data is decoded with an unsafe deserializer. This also fixes CVE-2026-90004 and CVE-2026-1234 in the CLI.",` +
			`"cve_id":"CVE-2026-1234","cves":["CVE-2026-1234","CVE-2026-90004"],"cvss_score":9.8,"cvss_vector":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",` +
			`"cwes":["CWE-502"],"ghsa_id":"GHSA-f2f3-q4q5-w6w7","published_at":"2026-11-04T10:00:00Z","severity":"critical",` +
			`"summary":"Remote code execution through crafted session data","url":"https://github.com/example/app/security/advisories/GHSA-f2f3-q4q5-w6w7",` +
			`"vulnerabilities":[{"package":"example.com/app","ecosystem":"go","vulnerable":"\u003c 1.2.3","patched":"1.2.3"},` +
			`{"package":"example.com/app","ecosystem":"go","vulnerable":"\u003e= 1.3.0, \u003c 1.3.4","patched":"1.3.4"}]}`,
	})
	// 022-AC2: published at its publication date; 022-AC11: the assignment has none.
	if at := events[1].OccurredAt; at == nil || at.Format(time.RFC3339) != "2026-11-04T10:00:00Z" {
		t.Fatalf("published occurred at %v", at)
	}
	if events[0].OccurredAt != nil {
		t.Fatalf("cve_assigned occurred at %v", events[0].OccurredAt)
	}
	check(t, summary(t, WithAdvisories(diffReleases(a, a), published)), []string{})
	check(t, summary(t, WithAdvisories(diffReleases(b, b), published)), []string{})
	// 022-AC4: the dropped entries reach no event either.
	if got := slices.Sorted(maps.Keys(published)); len(got) != 3 || slices.Contains(got, "GHSA-x2x3-w4w5-h6h7") {
		t.Fatalf("published %v", got)
	}
	if _, _, err := normalizeGitHubAdvisories([]byte(`{"message":"x"}`)); err == nil {
		t.Fatal("object accepted as advisory list")
	}
}

func adv(id, date, cve string) Advisory {
	at, _ := time.Parse(time.DateOnly, date)
	return Advisory{GHSAID: id, PublishedAt: at, CVEID: cve}
}

func advs(a ...Advisory) *[]Advisory { return &a }

// 022-AC3, 022-AC5, 022-AC11: which advisories are new or got a CVE id, from the stored list and the current one.
func TestAdvisoryDiff(t *testing.T) {
	x, y, z := adv("GHSA-x", "2026-03-01", ""), adv("GHSA-y", "2026-02-01", "CVE-2026-1"), adv("GHSA-z", "2026-01-01", "")
	for _, tt := range []struct {
		name     string
		old, cur ReleaseState
		want     []string
	}{
		{"022-AC3 box just checked: baseline", ReleaseState{Issues: ptr(1)}, ReleaseState{Issues: ptr(1), Advisories: advs(x, y)}, nil},
		{"022-AC3 state stored before 022", ReleaseState{}, ReleaseState{Advisories: advs(x)}, nil},
		{"box unchecked", ReleaseState{Advisories: advs(y)}, ReleaseState{}, nil},
		{"022-AC3 empty list stored: no floor", ReleaseState{Advisories: advs()}, ReleaseState{Advisories: advs(y, z)}, []string{"advisory.listed GHSA-z", "advisory.listed GHSA-y"}},
		{"022-AC2 one new", ReleaseState{Advisories: advs(y)}, ReleaseState{Advisories: advs(x, y)}, []string{"advisory.listed GHSA-x"}},
		{"same date as the oldest stored is new", ReleaseState{Advisories: advs(x, y)}, ReleaseState{Advisories: advs(x, adv("GHSA-w", "2026-02-01", ""), y)}, []string{"advisory.listed GHSA-w"}},
		{"022-AC5 slid back below the oldest stored", ReleaseState{Advisories: advs(x, y)}, ReleaseState{Advisories: advs(x, y, z)}, nil},
		{"022-AC5 window slid back after a deletion", ReleaseState{Advisories: advs(x, y)}, ReleaseState{Advisories: advs(x, z)}, nil},
		{"022-AC11 CVE id assigned", ReleaseState{Advisories: advs(x, y)}, ReleaseState{Advisories: advs(adv("GHSA-x", "2026-03-01", "CVE-2026-2"), y)}, []string{"advisory.cve_listed GHSA-x"}},
		{"022-AC11 CVE id replaced", ReleaseState{Advisories: advs(y)}, ReleaseState{Advisories: advs(adv("GHSA-y", "2026-02-01", "CVE-2026-3"))}, nil},
		{"022-AC11 CVE id removed", ReleaseState{Advisories: advs(y)}, ReleaseState{Advisories: advs(adv("GHSA-y", "2026-02-01", ""))}, nil},
		{"022-AC11 new with its CVE id: published only", ReleaseState{Advisories: advs(z)}, ReleaseState{Advisories: advs(y, z)}, []string{"advisory.listed GHSA-y"}},
		{"after releases and items, oldest first", ReleaseState{Issues: ptr(1), Advisories: advs(z)},
			ReleaseState{Issues: ptr(2, 1), Advisories: advs(x, adv("GHSA-z", "2026-01-01", "CVE-2026-4"))},
			[]string{"item.listed 2", "advisory.cve_listed GHSA-z", "advisory.listed GHSA-x"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, e := range diffReleases(tt.old, tt.cur) {
				got = append(got, e.Type+" "+e.Subject)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// advisoryJSON is one published advisory of a list, with the given fields over the defaults.
func advisoryJSON(id string, fields string) string {
	return fmt.Sprintf(`{"ghsa_id":%q,"state":"published","published_at":"2026-05-01T00:00:00Z"%s}`, id, fields)
}

func payloadOf(t *testing.T, items ...string) map[string]any {
	t.Helper()
	_, published := advisories(t, []byte("["+strings.Join(items, ",")+"]"))
	if len(published) != 1 {
		t.Fatalf("published %v", published)
	}
	for _, e := range published {
		return roundTrip(t, e.Payload)
	}
	return nil
}

// 022-AC7: v4, then v3, each set only with a score and a vector; the legacy rating is never read.
func TestAdvisoryCVSS(t *testing.T) {
	const v4, v3, legacy = `{"vector_string":"CVSS:4.0/x","score":9.3}`, `{"vector_string":"CVSS:3.1/x","score":7.5}`, `{"vector_string":"CVSS:3.0/x","score":6.1}`
	const none = `{"vector_string":null,"score":null}`
	for _, tt := range []struct {
		name   string
		fields string
		score  float64
		vector string
	}{
		{"022-AC7 v4 set", `,"cvss_severities":{"cvss_v4":` + v4 + `,"cvss_v3":` + v3 + `},"cvss":` + legacy, 9.3, "CVSS:4.0/x"},
		{"022-AC7 v4 null, v3 set", `,"cvss_severities":{"cvss_v4":` + none + `,"cvss_v3":` + v3 + `}`, 7.5, "CVSS:3.1/x"},
		{"022-AC7 v4 absent, v3 set", `,"cvss_severities":{"cvss_v3":` + v3 + `}`, 7.5, "CVSS:3.1/x"},
		{"022-AC7 v4 scored without a vector", `,"cvss_severities":{"cvss_v4":{"vector_string":null,"score":0.0},"cvss_v3":` + v3 + `}`, 7.5, "CVSS:3.1/x"},
		{"022-AC7 v4 vector without a score", `,"cvss_severities":{"cvss_v4":{"vector_string":"CVSS:4.0/x","score":null},"cvss_v3":` + v3 + `}`, 7.5, "CVSS:3.1/x"},
		{"022-AC7 legacy only: not read", `,"cvss_severities":{"cvss_v4":null,"cvss_v3":` + none + `},"cvss":` + legacy, 0, ""},
		{"022-AC7 none set", `,"cvss_severities":{"cvss_v4":` + none + `,"cvss_v3":{"vector_string":"","score":0.0}}`, 0, ""},
		{"no rating fields", ``, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := payloadOf(t, advisoryJSON("GHSA-a", tt.fields))
			if p["cvss_score"] != tt.score || p["cvss_vector"] != tt.vector {
				t.Fatalf("score %v vector %q", p["cvss_score"], p["cvss_vector"])
			}
		})
	}
}

func strs(v any) []string {
	out := []string{}
	for _, s := range v.([]any) {
		out = append(out, s.(string))
	}
	return out
}

// 022-AC8: cve_id checked and uppercased, first in cves, then the description's ids, deduplicated and capped;
// body cut as in 004-AC2; null fields read as empty; strings and lists bounded.
func TestAdvisoryCVEs(t *testing.T) {
	long := "CVE-2026-" + strings.Repeat("1", 30)
	for _, tt := range []struct {
		name   string
		fields string
		cve    string
		cves   []string
	}{
		{"022-AC8 no CVE", `,"cve_id":null,"description":"nothing here"`, "", []string{}},
		{"022-AC8 description only", `,"cve_id":null,"description":"see cve-2026-8"`, "", []string{"CVE-2026-8"}},
		{"022-AC8 cve_id first, deduplicated", `,"cve_id":"CVE-2026-5","description":"fixes cve-2026-7 and CVE-2026-5, see CVE-2026-7"`, "CVE-2026-5", []string{"CVE-2026-5", "CVE-2026-7"}},
		{"022-AC8 cve_id alone", `,"cve_id":"CVE-2026-5","description":null`, "CVE-2026-5", []string{"CVE-2026-5"}},
		{"022-AC8 lower case uppercased", `,"cve_id":"cve-2026-5"`, "CVE-2026-5", []string{"CVE-2026-5"}},
		{"022-AC8 invalid", `,"cve_id":"CVE-2026-5 and more"`, "", []string{}},
		{"022-AC8 not the whole value", `,"cve_id":"xCVE-2026-5"`, "", []string{}},
		{"022-AC8 over 32 bytes", `,"cve_id":"` + long + `"`, "", []string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, published := advisories(t, []byte("["+advisoryJSON("GHSA-a", tt.fields)+"]"))
			p := roundTrip(t, published["GHSA-a"].Payload)
			if got := strs(p["cves"]); p["cve_id"] != tt.cve || (*s.Advisories)[0].CVEID != tt.cve || !slices.Equal(got, tt.cves) {
				t.Fatalf("cve_id %q, stored %q, cves %v", p["cve_id"], (*s.Advisories)[0].CVEID, got)
			}
		})
	}
	p := payloadOf(t, advisoryJSON("GHSA-a", `,"cve_id":null,"summary":null,"severity":null,"html_url":null,"description":null,`+
		`"cwes":null,"vulnerabilities":[{"package":{"ecosystem":"npm","name":"pkg"},"vulnerable_version_range":"< 1","patched_versions":null}]`))
	if p["cve_id"] != "" || p["summary"] != "" || p["severity"] != "" || p["url"] != "" || p["body"] != "" || len(p["cwes"].([]any)) != 0 {
		t.Fatalf("null fields %v", p)
	}
	if v := p["vulnerabilities"].([]any)[0].(map[string]any); v["patched"] != "" || v["package"] != "pkg" || v["ecosystem"] != "npm" || v["vulnerable"] != "< 1" {
		t.Fatalf("vulnerability %v", v)
	}
	if p := payloadOf(t, advisoryJSON("GHSA-a", "")); len(p["cwes"].([]any)) != 0 || len(p["vulnerabilities"].([]any)) != 0 || len(p["cves"].([]any)) != 0 {
		t.Fatalf("absent lists %v", p)
	}
	// 022-AC8: 004-AC2's cut, and the 200 cap holds with cve_id counted.
	var desc strings.Builder
	for i := range maxCVEs + 5 {
		fmt.Fprintf(&desc, "CVE-2026-%d ", 1000+i)
	}
	desc.WriteString(strings.Repeat("x", MaxNotes))
	d, _ := json.Marshal(desc.String())
	p = payloadOf(t, advisoryJSON("GHSA-a", `,"cve_id":"CVE-2026-9","description":`+string(d)))
	if cves := strs(p["cves"]); len(cves) != maxCVEs || cves[0] != "CVE-2026-9" || cves[1] != "CVE-2026-1000" {
		t.Fatalf("%d cves, first %v", len(cves), cves[:2])
	}
	if body := p["body"].(string); len(body) != MaxNotes {
		t.Fatalf("body of %d bytes", len(body))
	}
	// 022-AC8: strings over 4 KiB are cut on a UTF-8 boundary, lists past 200 entries dropped.
	big, _ := json.Marshal("x" + strings.Repeat("é", maxAdvisoryString))
	var cwes, vulns []string
	for i := range maxAdvisoryList + 3 {
		cwes = append(cwes, fmt.Sprintf(`{"cwe_id":"CWE-%d"}`, i))
		vulns = append(vulns, fmt.Sprintf(`{"package":{"name":%s,"ecosystem":"go"},"patched_versions":"1.%d"}`, big, i))
	}
	p = payloadOf(t, advisoryJSON("GHSA-a", `,"summary":`+string(big)+`,"cwes":[`+strings.Join(cwes, ",")+`],"vulnerabilities":[`+strings.Join(vulns, ",")+`]`))
	sum := p["summary"].(string)
	if len(sum) != maxAdvisoryString-1 || !strings.HasPrefix(sum, "xé") {
		t.Fatalf("summary of %d bytes", len(sum))
	}
	vs := p["vulnerabilities"].([]any)
	if len(p["cwes"].([]any)) != maxAdvisoryList || len(vs) != maxAdvisoryList || len(vs[0].(map[string]any)["package"].(string)) != maxAdvisoryString-1 {
		t.Fatalf("%d cwes, %d vulnerabilities", len(p["cwes"].([]any)), len(vs))
	}
}

// 022-AC4: only state "published" with an id and a date is kept; a withdrawn advisory is stored and fires nothing.
// 022-AC5: ties on the date store the same state in either order.
func TestAdvisoryStates(t *testing.T) {
	s, published := advisories(t, []byte(`[`+advisoryJSON("GHSA-p", "")+`,`+
		`{"ghsa_id":"GHSA-d","state":"draft","published_at":null},{"ghsa_id":"GHSA-t","state":"triage"},`+
		`{"ghsa_id":"GHSA-c","state":"closed","published_at":"2026-05-01T00:00:00Z"},{"ghsa_id":"GHSA-n","published_at":"2026-05-01T00:00:00Z"},`+
		`{"ghsa_id":"GHSA-P","state":"Published","published_at":"2026-05-01T00:00:00Z"},{"ghsa_id":"GHSA-k","state":"unknown","published_at":"2026-05-01T00:00:00Z"},`+
		`{"ghsa_id":"","state":"published","published_at":"2026-05-01T00:00:00Z"},{"ghsa_id":"GHSA-u","state":"published"},`+
		advisoryJSON("GHSA-w", `,"withdrawn_at":"2026-05-02T00:00:00Z"`)+`]`))
	if got := ids(s); !slices.Equal(got, []string{"GHSA-p/", "GHSA-w/"}) || len(published) != 1 || published["GHSA-p"].Type == "" {
		t.Fatalf("list %v, events %v", got, published)
	}
	// 022-AC4: the withdrawn advisory, new in the run, emits nothing.
	if ev := WithAdvisories(diffReleases(ReleaseState{Advisories: advs()}, s), published); len(ev) != 1 || ev[0].Subject != "GHSA-p" {
		t.Fatalf("events %v", summary(t, ev))
	}
	one, _ := advisories(t, []byte(`[`+advisoryJSON("GHSA-b", "")+`,`+advisoryJSON("GHSA-a", "")+`]`))
	two, _ := advisories(t, []byte(`[`+advisoryJSON("GHSA-a", "")+`,`+advisoryJSON("GHSA-b", "")+`]`))
	if !slices.Equal(*one.Advisories, *two.Advisories) || (*one.Advisories)[0].GHSAID != "GHSA-a" {
		t.Fatalf("tie order %v %v", *one.Advisories, *two.Advisories)
	}
}

// 022-AC10: release notes go to release events only; an advisory keeps its own body and cves, even when a tag
// equals its id.
func TestWithAdvisories(t *testing.T) {
	run := map[string]Event{"GHSA-a": {Type: "advisory.published", Subject: "GHSA-a", Payload: map[string]any{"body": "own", "cves": []string{"CVE-2026-1"}}}}
	got := WithAdvisories([]Event{
		{Type: advisoryListed, Subject: "GHSA-gone"},
		{Type: "release.published", Subject: "GHSA-a", Payload: map[string]any{}},
		{Type: cveListed, Subject: "GHSA-a"},
		{Type: advisoryListed, Subject: "GHSA-a"},
	}, run)
	WithNotes(got, map[string]string{"GHSA-a": "CVE-2026-2"})
	check(t, summary(t, got), []string{
		`release.published GHSA-a {"body":"CVE-2026-2","cves":["CVE-2026-2"]}`,
		`advisory.cve_assigned GHSA-a {"body":"own","cves":["CVE-2026-1"]}`,
		`advisory.published GHSA-a {"body":"own","cves":["CVE-2026-1"]}`,
	})
	if ev := WithAdvisories([]Event{{Type: advisoryListed, Subject: "GHSA-a"}}, nil); len(ev) != 0 {
		t.Fatalf("nil advisories kept %v", ev)
	}
}

// advisoryRecorder logs the requests of a fake upstream and keeps the advisories query; failAdvisories answers 500.
type advisoryRecorder struct {
	up             *testupstream.Server
	mu             sync.Mutex
	paths          []string
	query          string
	failAdvisories bool
}

func (r *advisoryRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path+" "+req.Header.Get("If-None-Match"))
	advisories := strings.HasSuffix(req.URL.Path, "/security-advisories")
	if advisories {
		r.query = req.URL.RawQuery
	}
	fail := r.failAdvisories && advisories
	r.mu.Unlock()
	if fail {
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
		return
	}
	r.up.ServeHTTP(w, req)
}

// 022-AC1, 022-AC2, 022-AC3, 022-AC6: box off, the releases request alone, conditional, and no advisories stored;
// box on, the releases list read unconditionally even with a cached ETag, one more request with the published
// filter; a repository with no advisory stores []; a failing advisories call fails the run.
func TestGitHubRepoAdvisoriesRequests(t *testing.T) {
	rec := &advisoryRecorder{up: testupstream.New()}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	c := Collectors()["github_repo"]
	var cache map[string]Validators
	run := func(cfg map[string]any) (*Fetcher, []byte, error) {
		rec.paths = nil
		f := fetcher(t)
		f.Cache = cache
		b, err := c.Collect(t.Context(), f, cfgJSON(t, cfg), nil)
		return f, b, err
	}
	f, b, err := run(map[string]any{"repo": "example/app", "api_url": srv.URL})
	if err != nil || !slices.Equal(rec.paths, []string{"/repos/example/app/releases "}) || strings.Contains(string(b), "advisories") ||
		len(f.Updates) != 1 || f.Advisories != nil {
		t.Fatalf("022-AC1 box off: %v %v %s %v", err, rec.paths, b, f.Updates)
	}
	cache = f.Updates
	if _, _, err := run(map[string]any{"repo": "example/app", "api_url": srv.URL}); !errors.Is(err, ErrNotModified) {
		t.Fatalf("022-AC1 box off, cached: %v", err)
	}
	f, b, err = run(map[string]any{"repo": "example/app", "api_url": srv.URL, "advisories": true})
	if err != nil || !slices.Equal(rec.paths, []string{"/repos/example/app/releases ", "/repos/example/app/security-advisories "}) || len(f.Updates) != 0 {
		t.Fatalf("022-AC2 box on, releases cached: %v %v %v", err, rec.paths, f.Updates)
	}
	if rec.query != "state=published&sort=published&direction=desc&per_page=50" {
		t.Fatalf("query %q", rec.query)
	}
	if !strings.HasSuffix(string(b), `,"advisories":[{"ghsa_id":"GHSA-j2j3-m4m5-r6r7","published_at":"2026-10-20T08:30:00Z","cve_id":""},`+
		`{"ghsa_id":"GHSA-c2c3-p4p5-q6q7","published_at":"2026-09-01T12:00:00Z","cve_id":"CVE-2026-90001"}]}`) || len(f.Advisories) != 2 {
		t.Fatalf("state %s, events %v", b, f.Advisories)
	}
	rec.failAdvisories = true
	f, b, err = run(map[string]any{"repo": "example/app", "api_url": srv.URL, "new_issues": true, "advisories": true})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") || b != nil || f.Items != nil || f.Advisories != nil {
		t.Fatalf("022-AC6 failing call: %v %s %v %v", err, b, f.Items, f.Advisories)
	}
	// 022-AC3: no advisory kept stores an empty list, not nothing.
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"ghsa_id":"GHSA-d","state":"draft","published_at":"2026-05-01T00:00:00Z"}]`))
	}))
	defer empty.Close()
	f = fetcher(t)
	if b, err := c.Collect(t.Context(), f, cfgJSON(t, map[string]any{"repo": "o/r", "api_url": empty.URL, "advisories": true}), nil); err != nil ||
		!strings.HasSuffix(string(b), `,"advisories":[]}`) {
		t.Fatalf("empty: %s %v", b, err)
	}
}

// 022-AC8: a repeated list key would restart the capped decode at each occurrence, so the second one fails the run,
// mixed case and a null in between included (encoding/json matches keys without case).
func TestAdvisoryListRepeatedKey(t *testing.T) {
	for _, list := range []string{`"vulnerabilities":[{}],"vulnerabilities":[{}]`, `"cwes":[],"CWEs":[]`,
		`"vulnerabilities":[{}],"vulnerabilities":null,"vulnerabilities":[{}]`, `"cwes":null,"cwes":null`} {
		body := `[{"ghsa_id":"GHSA-a","state":"published","published_at":"2026-01-01T00:00:00Z",` + list + `}]`
		if _, _, err := normalizeGitHubAdvisories([]byte(body)); !errors.Is(err, errAdvisoryList) {
			t.Errorf("%s: %v", list, err)
		}
	}
	body := `[{"ghsa_id":"GHSA-a","state":"published","published_at":"2026-01-01T00:00:00Z","cwes":null}]`
	if _, _, err := normalizeGitHubAdvisories([]byte(body)); err != nil {
		t.Errorf("a single null list: %v", err)
	}
	// A list failing on its last element counts too: the answer fails either way, so only the memory tells.
	bad := `"vulnerabilities":[` + strings.Repeat(`{},`, maxAdvisoryList-1) + `1]`
	flood := []byte(`[{"ghsa_id":"GHSA-a","state":"published","published_at":"2026-01-01T00:00:00Z",` +
		strings.Repeat(bad+",", 4999) + bad + `}]`)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, _, err := normalizeGitHubAdvisories(flood)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, errAdvisoryList) {
		t.Fatal(err)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 32<<20 {
		t.Fatalf("%d MiB allocated for a %d MiB body", alloc>>20, len(flood)>>20)
	}
}

// Security: a list far past the 50 asked for is read up to 50 entries, and a nested list up to 200 entries: an
// entry flooding vulnerabilities or cwes costs no more memory than its bytes.
func TestAdvisoryListBounded(t *testing.T) {
	var items []string
	for i := range 10_000 {
		items = append(items, advisoryJSON(fmt.Sprintf("GHSA-%05d", i), ""))
	}
	s, published := advisories(t, []byte("["+strings.Join(items, ",")+"]"))
	if len(*s.Advisories) != 50 || len(published) != 50 || published["GHSA-00049"].Type == "" {
		t.Fatalf("%d kept, %d events", len(*s.Advisories), len(published))
	}
	flood := strings.Repeat(`{},`, 1<<20) + `{}`
	body := []byte("[" + advisoryJSON("GHSA-a", `,"vulnerabilities":[`+flood+`],"cwes":[`+flood+`]`) + "]")
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, published, err := normalizeGitHubAdvisories(body)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	p := roundTrip(t, published["GHSA-a"].Payload)
	if len(p["vulnerabilities"].([]any)) != maxAdvisoryList || len(p["cwes"].([]any)) != maxAdvisoryList {
		t.Fatalf("%d vulnerabilities, %d cwes", len(p["vulnerabilities"].([]any)), len(p["cwes"].([]any)))
	}
	alloc := after.TotalAlloc - before.TotalAlloc
	if alloc > 32<<20 {
		t.Fatalf("%d MiB allocated for a %d MiB body", alloc>>20, len(body)>>20)
	}
	t.Logf("%d MiB allocated for a %d MiB body", alloc>>20, len(body)>>20)
}

// A body that is not one whole JSON array fails the run, whatever its first 50 entries hold.
func TestAdvisoryListMalformed(t *testing.T) {
	objects := func(n int) string {
		var out []string
		for i := range n {
			out = append(out, advisoryJSON(fmt.Sprintf("GHSA-%d", i), ""))
		}
		return strings.Join(out, ",")
	}
	for name, body := range map[string]string{
		"trailing text": `[]trailing`, "trailing object": `[]{}`, "bad close": `[}`,
		"bad close after an entry": `[{"state":"published"}}`, "50 unterminated": "[" + objects(50),
		"51 unterminated": "[" + objects(51), "51 then garbage": "[" + objects(51) + ",x]",
	} {
		if _, _, err := normalizeGitHubAdvisories([]byte(body)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Security: a malformed answer never puts upstream text, such as a draft's summary, into the run's error.
func TestAdvisoryErrorsHoldNoBody(t *testing.T) {
	for _, body := range []string{
		`[{"ghsa_id":"GHSA-EMBARGOED","state":"draft","summary":"EMBARGOED secret"}`,
		`[{"ghsa_id":"GHSA-EMBARGOED","state":"draft","summary":9876543210}]`,
		`[{"ghsa_id":"GHSA-EMBARGOED","state":"draft","vulnerabilities":[9876543210]}]`,
		`{"summary":"EMBARGOED secret"}`,
		// Time and number errors quote the upstream value.
		`[{"ghsa_id":"GHSA-EMBARGOED","state":"draft","published_at":"EMBARGOED secret"}]`,
		`[{"ghsa_id":"GHSA-EMBARGOED","state":"draft","withdrawn_at":"EMBARGOED"}]`,
		`[{"ghsa_id":"GHSA-EMBARGOED","state":"draft","cvss_severities":{"cvss_v4":{"score":9876543210e400}}}]`,
	} {
		_, _, err := normalizeGitHubAdvisories([]byte(body))
		if !errors.Is(err, errAdvisoryList) || strings.Contains(err.Error(), "EMBARGOED") || strings.Contains(err.Error(), "9876543210") {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// A top-level value other than an array fails the run: read as an empty list, it would clear the stored one and
// fire every advisory on the next valid answer.
func TestAdvisoryListNotArray(t *testing.T) {
	for _, body := range []string{`null`, `{}`, `{"message":"x"}`, `"x"`, `1`, ``, `[`, `[1]`} {
		if list, published, err := normalizeGitHubAdvisories([]byte(body)); err == nil {
			t.Errorf("%q accepted: %v %v", body, list, published)
		}
	}
	if s, _ := advisories(t, []byte(` [ ] `)); len(*s.Advisories) != 0 {
		t.Fatalf("empty list %v", *s.Advisories)
	}
}

// 022-AC2: severity is one of GitHub's four levels, lowercased; anything else reads as empty.
func TestAdvisorySeverity(t *testing.T) {
	for in, want := range map[string]string{`"critical"`: "critical", `"HIGH"`: "high", `"Medium"`: "medium", `"low"`: "low",
		`"moderate"`: "", `"unknown"`: "", `" high"`: "", `null`: ""} {
		if p := payloadOf(t, advisoryJSON("GHSA-a", `,"severity":`+in)); p["severity"] != want {
			t.Errorf("%s: severity %q, want %q", in, p["severity"], want)
		}
	}
}

// 022-AC7: a score outside 0..10 is no rating, so the next version is read.
func TestAdvisoryCVSSRange(t *testing.T) {
	const v3 = `{"vector_string":"CVSS:3.1/x","score":7.5}`
	for _, tt := range []struct {
		v4     string
		score  float64
		vector string
	}{
		{`{"vector_string":"CVSS:4.0/x","score":-1}`, 7.5, "CVSS:3.1/x"},
		{`{"vector_string":"CVSS:4.0/x","score":10.1}`, 7.5, "CVSS:3.1/x"},
		{`{"vector_string":"CVSS:4.0/x","score":1e400}`, 0, ""},
		{`{"vector_string":"CVSS:4.0/x","score":10}`, 10, "CVSS:4.0/x"},
		{`{"vector_string":"CVSS:4.0/x","score":0}`, 0, "CVSS:4.0/x"},
	} {
		fields := `,"cvss_severities":{"cvss_v4":` + tt.v4 + `,"cvss_v3":` + v3 + `}`
		if strings.Contains(tt.v4, "1e400") {
			// Out of float64 range: the decoder refuses it, so the list is an error, not a rating.
			if _, _, err := normalizeGitHubAdvisories([]byte("[" + advisoryJSON("GHSA-a", fields) + "]")); err == nil {
				t.Error("1e400 accepted")
			}
			continue
		}
		if p := payloadOf(t, advisoryJSON("GHSA-a", fields)); p["cvss_score"] != tt.score || p["cvss_vector"] != tt.vector {
			t.Errorf("%s: score %v vector %q", tt.v4, p["cvss_score"], p["cvss_vector"])
		}
	}
}
