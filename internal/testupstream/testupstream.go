// Package testupstream is a fake GitHub, GitLab and OCI registry serving recorded fixtures, for the
// collector tests and the e2e run. Fixture set "a" is the first observation, "b" the changed one.
// For the e2e channels it also stands in for the Telegram Bot API, a Nextcloud Talk server, webhook
// receivers and a Web Push service.
package testupstream

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gedour/gedour/pkg/notify/webpush"
)

//go:embed fixtures/*.json
var fixtures embed.FS

// Fixture returns fixtures/<kind>_<set>.json; it panics on a missing file (a test bug).
func Fixture(kind, set string) []byte {
	b, err := fixtures.ReadFile(fmt.Sprintf("fixtures/%s_%s.json", kind, set))
	if err != nil {
		panic(err)
	}
	return b
}

// Part returns one top-level key of a bundled fixture (PR, MR and tag fixtures hold several responses).
func Part(kind, set, key string) json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(Fixture(kind, set), &m); err != nil {
		panic(err)
	}
	return m[key]
}

// TagPages returns the tag lists of an oci_tags fixture, page by page.
func TagPages(set string) [][]string {
	var pages []struct {
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(Part("oci_tags", set, "pages"), &pages); err != nil {
		panic(err)
	}
	out := make([][]string, len(pages))
	for i, p := range pages {
		out[i] = p.Tags
	}
	return out
}

// IssueNumber is the issue of the github_issue fixtures; other numbers get the github_pr comments.
const IssueNumber = "9400"

// Server serves the current fixture set.
type Server struct {
	// RegistryUser and RegistryPass, when set, make the token endpoint require that basic login.
	RegistryUser, RegistryPass string
	// RegistryBasic challenges with Basic instead of the Bearer token dance.
	RegistryBasic bool

	mu       sync.Mutex
	set      string
	now      func() time.Time
	hits     map[string]int
	mux      *http.ServeMux
	received []Received
	// states overrides the listed state of a github_schedules workflow, by id, until the next SetFixture.
	states map[string]string
	// mergedPulls marks PR numbers in github_pulls as merged until the next SetFixture.
	mergedPulls map[int]bool
}

// Received is one request a fake channel endpoint got.
type Received struct {
	// Endpoint is "telegram", the webhook's name (POST /_hooks/{name}), "talk-<token>" for a Talk message
	// accepted, "talk-<token>-rejected" for one refused, "push-<id>" for a Web Push message accepted (Body
	// is the decrypted payload), "push-<id>-rejected" for one refused, "enable-<id>" for a workflow re-enable (PUT).
	Endpoint string            `json:"endpoint"`
	Header   map[string]string `json:"header"`
	Body     string            `json:"body"`
}

// maxReceived bounds what the fake keeps: the oldest requests go first.
const maxReceived = 200

// New returns a server on fixture set "a".
func New() *Server {
	s := &Server{
		set:         "a",
		now:         time.Now,
		hits:        map[string]int{},
		mux:         http.NewServeMux(),
		states:      map[string]string{},
		mergedPulls: map[int]bool{},
	}
	s.mux.HandleFunc("GET /repos/{o}/{r}/releases", s.static("github_repo", ""))
	s.mux.HandleFunc("GET /repos/{o}/{r}/issues", s.static("github_issues", ""))
	s.mux.HandleFunc("GET /repos/{o}/{r}/pulls", s.pulls)
	s.mux.HandleFunc("GET /repos/{o}/{r}/discussions", s.discussions)
	s.mux.HandleFunc("GET /repos/{o}/{r}/security-advisories", s.static("github_advisories", ""))
	s.mux.HandleFunc("GET /repos/{o}/{r}/discussions/{n}", s.static("github_discussion", "discussion"))
	s.mux.HandleFunc("GET /repos/{o}/{r}/discussions/{n}/comments", s.static("github_discussion", "comments"))
	s.mux.HandleFunc("GET /repos/{o}/{r}", s.static("github_schedules", "repo"))
	s.mux.HandleFunc("GET /repos/{o}/{r}/commits", s.lastCommit)
	s.mux.HandleFunc("GET /repos/{o}/{r}/actions/workflows", s.workflows)
	s.mux.HandleFunc("GET /repos/{o}/{r}/actions/workflows/{id}/runs", s.workflowRuns)
	// Like GitHub: 204, and the workflow is listed active from then on.
	s.mux.HandleFunc("PUT /repos/{o}/{r}/actions/workflows/{id}/enable", func(w http.ResponseWriter, r *http.Request) {
		s.record("enable-"+r.PathValue("id"), r, nil)
		s.SetWorkflowState(r.PathValue("id"), "active")
		w.WriteHeader(http.StatusNoContent)
	})
	s.mux.HandleFunc("GET /repos/{o}/{r}/contents/{path...}", s.contents)
	s.mux.HandleFunc("GET /repos/{o}/{r}/pulls/{n}", s.static("github_pr", "pull"))
	s.mux.HandleFunc("GET /repos/{o}/{r}/pulls/{n}/reviews", s.static("github_pr", "reviews"))
	s.mux.HandleFunc("GET /repos/{o}/{r}/pulls/{n}/comments", s.static("github_pr", "review_comments"))
	// GitHub serves a PR's conversation item and comments on the issues routes too: the number picks the fixture.
	byNumber := func(issue, pr http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("n") == IssueNumber {
				issue(w, r)
				return
			}
			pr(w, r)
		}
	}
	s.mux.HandleFunc("GET /repos/{o}/{r}/issues/{n}", byNumber(s.static("github_issue", "issue"), s.static("github_pr", "issue")))
	s.mux.HandleFunc("GET /repos/{o}/{r}/issues/{n}/comments", byNumber(s.static("github_issue", "comments"), s.static("github_pr", "issue_comments")))
	s.mux.HandleFunc("GET /repos/{o}/{r}/commits/{sha}/check-runs", s.static("github_pr", "check_runs"))
	s.mux.HandleFunc("GET /repos/{o}/{r}/commits/{sha}/status", s.static("github_pr", "status"))
	s.mux.HandleFunc("GET /api/v4/projects/{p}/releases", s.static("gitlab_project", ""))
	s.mux.HandleFunc("GET /api/v4/projects/{p}/merge_requests", s.static("gitlab_mrs", ""))
	s.mux.HandleFunc("GET /api/v4/projects/{p}/merge_requests/{iid}", s.static("gitlab_mr", "merge_request"))
	s.mux.HandleFunc("GET /api/v4/projects/{p}/merge_requests/{iid}/approvals", s.static("gitlab_mr", "approvals"))
	s.mux.HandleFunc("GET /v2/{rest...}", s.tags)
	s.mux.HandleFunc("GET /token", s.token)
	// Bot API under /tg (GEDOUR_TELEGRAM_API_URL=<fake>/tg): /tg/bot<token>/sendMessage. A mux wildcard
	// must span a whole segment, hence the prefix check.
	s.mux.HandleFunc("POST /tg/{bot}/sendMessage", s.receive(func(r *http.Request) string {
		if !strings.HasPrefix(r.PathValue("bot"), "bot") {
			return "fail-not-telegram"
		}
		return "telegram"
	}))
	s.mux.HandleFunc("POST /ocs/v2.php/apps/spreed/api/v1/bot/{token}/message", s.talk)
	s.mux.HandleFunc("POST /push/{id}", s.push)
	// Names starting with "fail" answer 500, to drive retries.
	s.mux.HandleFunc("POST /_hooks/{name}", s.receive(func(r *http.Request) string { return r.PathValue("name") }))
	s.mux.HandleFunc("GET /_received", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(append([]Received{}, s.received...))
	})
	s.mux.HandleFunc("POST /_fixture/{set}", func(w http.ResponseWriter, r *http.Request) {
		s.SetFixture(r.PathValue("set"))
		w.WriteHeader(http.StatusNoContent)
	})
	s.mux.HandleFunc("POST /_pulls/{n}/merge", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(r.PathValue("n"))
		if err != nil || n <= 0 {
			http.Error(w, "bad pull number", http.StatusBadRequest)
			return
		}
		s.MergePull(n)
		w.WriteHeader(http.StatusNoContent)
	})
	return s
}

func (s *Server) receive(endpoint func(*http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		name := endpoint(r)
		s.record(name, r, body)
		if strings.HasPrefix(name, "fail") {
			http.Error(w, "receiver down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

func (s *Server) record(name string, r *http.Request, body []byte) {
	hdr := map[string]string{}
	for k := range r.Header {
		hdr[k] = r.Header.Get(k)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received = append(s.received, Received{Endpoint: name, Header: hdr, Body: string(body)})
	if len(s.received) > maxReceived {
		s.received = s.received[1:]
	}
}

// TalkSecret is the shared secret of the fake Talk bot; any other secret is answered 401.
const TalkSecret = "fake-talk-bot-shared-secret-0123456789abcdef" //nolint:gosec // test fixture

// talkStatus answers like Talk's BotController (nextcloud/spreed e224e2d, getBotFromHeaders): the
// signature is an HMAC of the random header followed by the decoded message. Tokens starting with
// force404 or force429 force that status.
func talkStatus(r *http.Request, token string, body []byte) int {
	switch {
	case strings.HasPrefix(token, "force404"):
		return http.StatusNotFound
	case strings.HasPrefix(token, "force429"):
		return http.StatusTooManyRequests
	case r.Header.Get("OCS-APIRequest") != "true":
		return http.StatusPreconditionFailed // Nextcloud's CSRF check
	}
	var msg struct {
		Message string `json:"message"`
	}
	random, signature := r.Header.Get("X-Nextcloud-Talk-Bot-Random"), r.Header.Get("X-Nextcloud-Talk-Bot-Signature")
	if json.Unmarshal(body, &msg) != nil || strings.TrimSpace(msg.Message) == "" || len(random) < 32 || signature == "" {
		return http.StatusBadRequest
	}
	mac := hmac.New(sha256.New, []byte(TalkSecret))
	mac.Write([]byte(random + msg.Message))
	if !hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(strings.ToLower(signature))) {
		return http.StatusUnauthorized
	}
	if utf8.RuneCountInString(msg.Message) > 32000 {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusCreated
}

func (s *Server) talk(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	code := talkStatus(r, token, body)
	name := "talk-" + token
	if code != http.StatusCreated {
		name += "-rejected"
	}
	s.record(name, r, body)
	w.WriteHeader(code)
}

// Received lists what the fake channel endpoints got, oldest first.
func (s *Server) Received() []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Received(nil), s.received...)
}

// SetFixture switches every route to fixture set ("a" or "b").
func (s *Server) SetFixture(set string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.set = set
	clear(s.states)
	clear(s.mergedPulls)
}

// MergePull marks a PR number in github_pulls as merged until the next SetFixture.
func (s *Server) MergePull(number int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mergedPulls[number] = true
}

// SetWorkflowState lists the github_schedules workflow id in state, over the fixture's, until the next SetFixture.
func (s *Server) SetWorkflowState(id, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[id] = state
}

// SetNow sets the clock the workflow runs are dated from.
func (s *Server) SetNow(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// Hits counts requests by escaped path.
func (s *Server) Hits(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func (s *Server) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.set
}

// RefusedToken starts a GitHub token every route answers 401, like an expired one.
const RefusedToken = "force401"

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.hits[r.URL.EscapedPath()]++
	s.mu.Unlock()
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+RefusedToken) {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// static serves a fixture (or one part of it) with an ETag, honouring If-None-Match.
func (s *Server) static(kind, part string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := Fixture(kind, s.current())
		if part != "" {
			body = Part(kind, s.current(), part)
		}
		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

// pulls serves github_pulls with any MergePull overrides applied.
func (s *Server) pulls(w http.ResponseWriter, r *http.Request) {
	body := Fixture("github_pulls", s.current())
	s.mu.Lock()
	hasOverrides := len(s.mergedPulls) > 0
	var merged map[int]bool
	if hasOverrides {
		merged = make(map[int]bool, len(s.mergedPulls))
		for k, v := range s.mergedPulls {
			merged[k] = v
		}
	}
	s.mu.Unlock()
	if hasOverrides {
		var list []map[string]any
		if err := json.Unmarshal(body, &list); err != nil {
			panic(err)
		}
		for _, pr := range list {
			if n, ok := pr["number"].(float64); ok && merged[int(n)] {
				pr["state"] = "closed"
				pr["merged_at"] = "2026-11-04T09:00:00Z"
				pr["closed_at"] = "2026-11-04T09:00:00Z"
				pr["updated_at"] = "2026-11-04T09:00:00Z"
			}
		}
		var err error
		if body, err = json.Marshal(list); err != nil {
			panic(err)
		}
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// discussions pages the fixture list like GitHub: per_page and page, with a Link rel="last" past one page.
func (s *Server) discussions(w http.ResponseWriter, r *http.Request) {
	var all []json.RawMessage
	if err := json.Unmarshal(Fixture("github_discussions", s.current()), &all); err != nil {
		panic(err)
	}
	per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if per < 1 {
		per = 30
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	if last := (len(all) + per - 1) / per; last > 1 {
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?per_page=%d&page=%d>; rel="last"`, r.Host, r.URL.Path, per, last))
	}
	lo := min((page-1)*per, len(all))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(append([]json.RawMessage{}, all[lo:min(lo+per, len(all))]...))
}

// workflows serves the github_schedules workflow list, with the states set by SetWorkflowState.
func (s *Server) workflows(w http.ResponseWriter, _ *http.Request) {
	var body map[string]any
	if err := json.Unmarshal(Part("github_schedules", s.current(), "workflows"), &body); err != nil {
		panic(err)
	}
	list, _ := body["workflows"].([]any)
	s.mu.Lock()
	for _, wf := range list {
		if m, ok := wf.(map[string]any); ok {
			if st, ok := s.states[fmt.Sprint(m["id"])]; ok {
				m["state"] = st
			}
		}
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// workflowRuns serves a workflow's last scheduled run from the github_schedules fixture, whatever the status filter.
// The run is dated an hour before the server's clock: a fixed date would make the healthy workflows stale years on.
func (s *Server) workflowRuns(w http.ResponseWriter, r *http.Request) {
	var runs map[string]struct {
		TotalCount   int              `json:"total_count"`
		WorkflowRuns []map[string]any `json:"workflow_runs"`
	}
	if err := json.Unmarshal(Part("github_schedules", s.current(), "runs"), &runs); err != nil {
		panic(err)
	}
	s.mu.Lock()
	at := s.now().Add(-time.Hour).UTC().Format(time.RFC3339)
	s.mu.Unlock()
	body := runs[r.PathValue("id")]
	if body.WorkflowRuns == nil {
		body.WorkflowRuns = []map[string]any{}
	}
	for _, run := range body.WorkflowRuns {
		run["created_at"], run["updated_at"], run["run_started_at"] = at, at, at
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// lastCommit serves the default branch's last commit from the github_schedules fixture, dated commit_age_days before
// the server's clock for the same reason as workflowRuns: a fixed date would leave the warning window.
func (s *Server) lastCommit(w http.ResponseWriter, _ *http.Request) {
	var commits []map[string]any
	var days int
	if json.Unmarshal(Part("github_schedules", s.current(), "commits"), &commits) != nil ||
		json.Unmarshal(Part("github_schedules", s.current(), "commit_age_days"), &days) != nil {
		panic("github_schedules fixture: bad commits or commit_age_days")
	}
	s.mu.Lock()
	at := s.now().Add(-time.Duration(days) * 24 * time.Hour).UTC().Format(time.RFC3339)
	s.mu.Unlock()
	for _, c := range commits {
		commit, _ := c["commit"].(map[string]any)
		for _, who := range []string{"author", "committer"} {
			if p, ok := commit[who].(map[string]any); ok {
				p["date"] = at
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(commits)
}

// contents serves the workflows directory listing, and each workflow file raw.
func (s *Server) contents(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("path")
	if p == ".github/workflows" {
		s.static("github_schedules", "contents")(w, r)
		return
	}
	var files map[string]string
	if err := json.Unmarshal(Part("github_schedules", s.current(), "files"), &files); err != nil {
		panic(err)
	}
	body, ok := files[p]
	if !ok {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.github.raw+json")
	_, _ = w.Write([]byte(body))
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if s.RegistryUser != "" {
		if u, p, ok := r.BasicAuth(); !ok || u != s.RegistryUser || p != s.RegistryPass {
			http.Error(w, `{"details":"incorrect username or password"}`, http.StatusUnauthorized)
			return
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok-" + r.URL.Query().Get("scope"), "expires_in": 300})
}

func (s *Server) tags(w http.ResponseWriter, r *http.Request) {
	repo, ok := strings.CutSuffix(r.PathValue("rest"), "/tags/list")
	if !ok {
		http.NotFound(w, r)
		return
	}
	want := "Bearer tok-repository:" + repo + ":pull"
	challenge := fmt.Sprintf(`Bearer realm="http://%s/token",service="fake-registry",scope="repository:%s:pull"`, r.Host, repo)
	if s.RegistryBasic {
		req := &http.Request{Header: http.Header{}}
		req.SetBasicAuth(s.RegistryUser, s.RegistryPass)
		want, challenge = req.Header.Get("Authorization"), `Basic realm="fake-registry"`
	}
	if r.Header.Get("Authorization") != want {
		w.Header().Set("WWW-Authenticate", challenge)
		http.Error(w, `{"errors":[{"code":"UNAUTHORIZED"}]}`, http.StatusUnauthorized)
		return
	}
	pages := TagPages(s.current())
	page := 0
	if last := r.URL.Query().Get("last"); last != "" {
		for i, p := range pages {
			if len(p) > 0 && p[len(p)-1] == last {
				page = i + 1
			}
		}
	}
	if page >= len(pages) {
		page = len(pages) - 1
	}
	if page+1 < len(pages) {
		last := pages[page][len(pages[page])-1]
		w.Header().Set("Link", fmt.Sprintf(`</v2/%s/tags/list?last=%s&n=1000>; rel="next"`, repo, last))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": pages[page]})
}

// The fake push service's subscription keys, from the RFC 8291 section 5 example: a device registered
// with PushP256DH and PushAuth gets its pushes decrypted and recorded.
const (
	PushPrivateKey = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94" //nolint:gosec // test fixture
	PushP256DH     = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	PushAuth       = "BTBZMqHH6r4Tts7J_aSIgg" //nolint:gosec // test fixture
)

var pushKey = func() *ecdh.PrivateKey {
	raw, err := base64.RawURLEncoding.DecodeString(PushPrivateKey)
	if err != nil {
		panic(err)
	}
	k, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		panic(err)
	}
	return k
}()

// PushSubscription is a subscription to the fake push service at endpoint (<base>/push/<id>).
func PushSubscription(endpoint string) webpush.Subscription {
	auth, _ := base64.RawURLEncoding.DecodeString(PushAuth)
	return webpush.Subscription{Endpoint: endpoint, P256DH: pushKey.PublicKey().Bytes(), Auth: auth}
}

// pushStatus answers like a push service (RFC 8030, RFC 8292): ids starting with gone answer 410, fail
// 500 (push holds hang ones until the sender gives up); a VAPID token that does not verify for this
// origin is 403, a body that does not decrypt 400.
func pushStatus(r *http.Request, id string, body []byte) (int, []byte) {
	switch {
	case strings.HasPrefix(id, "gone"):
		return http.StatusGone, nil
	case strings.HasPrefix(id, "fail"):
		return http.StatusInternalServerError, nil
	case r.Header.Get("Content-Encoding") != "aes128gcm" || r.Header.Get("TTL") == "":
		return http.StatusBadRequest, nil
	}
	token, key, err := webpush.ParseAuthorization(r.Header.Get("Authorization"))
	origin := "http://" + r.Host
	if r.TLS != nil {
		origin = "https://" + r.Host
	}
	if err != nil || webpush.VerifyJWT(token, key, origin, time.Now()) != nil {
		return http.StatusForbidden, nil
	}
	plain, err := webpush.Decrypt(body, pushKey, PushSubscription("").Auth)
	if err != nil {
		return http.StatusBadRequest, nil
	}
	return http.StatusCreated, plain
}

func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if strings.HasPrefix(id, "hang") {
		// The server notices the client leave only once the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	code, plain := pushStatus(r, id, body)
	name := "push-" + id
	if code != http.StatusCreated {
		name += "-rejected"
	}
	s.record(name, r, plain)
	w.WriteHeader(code)
}
