package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/gedour/gedour/pkg/collect"
	"github.com/gedour/gedour/pkg/secret"
	"github.com/gedour/gedour/pkg/testpg"
	"github.com/gedour/gedour/pkg/worker"
)

const oldSecret, newSecret = "ghp_OLDSECRET0123456789", "ghp_NEWSECRET9876543210" //nolint:gosec // G101: test values

type credCounts struct {
	credJSON
	Failing int `json:"failing_count"`
	Pending int `json:"pending_count"`
}

func (a *devApp) newCredential(t *testing.T, u apiUser, name string) string {
	t.Helper()
	var c credJSON
	a.mustCall(t, u, http.MethodPost, "/api/v1/credentials", map[string]any{"name": name, "kind": "github_token", "secret": oldSecret}, http.StatusCreated, &c)
	return c.ID
}

// watchOn creates a github_repo watch using cred ("" for none), then sets its run status columns with clause.
func (a *devApp) watchOn(t *testing.T, u apiUser, name, cred, clause string) string {
	t.Helper()
	body := newWatch(name, "github_repo", map[string]any{"repo": "a/" + name})
	if cred != "" {
		body["credential_id"] = cred
	}
	var w watchJSON
	a.mustCall(t, u, http.MethodPost, "/api/v1/watches", body, http.StatusCreated, &w)
	a.exec(t, `UPDATE watches SET `+clause+` WHERE id = $1`, w.ID)
	return w.ID
}

func (a *devApp) due(t *testing.T, watch string) bool {
	t.Helper()
	var due bool
	if err := a.pool.QueryRow(context.Background(), `SELECT next_run_at <= now() FROM watches WHERE id = $1`, watch).Scan(&due); err != nil {
		t.Fatal(err)
	}
	return due
}

const (
	healthy     = `last_status = 'ok', next_run_at = now() + interval '1 hour'`
	failing     = `last_status = 'error', last_error = 'HTTP 401', consecutive_failures = 5, next_run_at = now() + interval '8 hours'`
	rateLimited = `last_status = 'rate_limited', next_run_at = now() + interval '1 hour'`
)

// 023-AC1, 023-AC2, 023-AC3, 023-AC6, 023-AC13, 023-AC21: a replacement makes every unpaused watch of the credential due, a rate
// limited one included, changes nothing else on them, and leaves the other watches alone.
func TestReplaceSecretRunsWatches(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	cred, other, bobs := a.newCredential(t, alice, "main"), a.newCredential(t, alice, "other"), a.newCredential(t, bob, "main")
	rerun := map[string]string{
		"failing": a.watchOn(t, alice, "failing", cred, failing),
		"healthy": a.watchOn(t, alice, "healthy", cred, healthy),
		"limited": a.watchOn(t, alice, "limited", cred, rateLimited),
		"running": a.watchOn(t, alice, "running", cred, healthy+`, claim_token = gen_random_uuid(), leased_until = now() + interval '5 minutes'`),
	}
	kept := map[string]string{
		"paused":         a.watchOn(t, alice, "paused", cred, failing+`, paused = true`),
		"paused running": a.watchOn(t, alice, "pausedrun", cred, failing+`, paused = true, claim_token = gen_random_uuid(), leased_until = now() + interval '5 minutes'`),
		"other":          a.watchOn(t, alice, "other", other, failing),
		"none":           a.watchOn(t, alice, "none", "", failing),
		"bob's":          a.watchOn(t, bob, "bobs", bobs, failing),
	}
	a.exec(t, `INSERT INTO watch_states (watch_id, state, state_hash) VALUES ($1, '{}', 'h')`, rerun["failing"])
	rest := func() (s string) {
		if err := a.pool.QueryRow(context.Background(), `SELECT string_agg((to_jsonb(w) - 'next_run_at')::text || (SELECT count(*) FROM watch_states s WHERE s.watch_id = w.id), '|' ORDER BY w.id)
			FROM watches w`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := rest()

	var c credCounts
	a.mustCall(t, alice, http.MethodGet, "/api/v1/credentials/"+cred, nil, http.StatusOK, &c)
	if c.UsedByCount != 6 || c.Failing != 1 || c.Pending != 2 {
		t.Fatalf("before: %+v", c)
	}
	a.mustCall(t, alice, http.MethodPut, "/api/v1/credentials/"+cred+"/secret", map[string]any{"secret": newSecret}, http.StatusOK, &c)
	if c.UsedByCount != 6 || c.Failing != 1 || c.Pending != 4 {
		t.Fatalf("after: %+v", c)
	}
	for name, id := range rerun {
		if !a.due(t, id) {
			t.Errorf("%s: not due", name)
		}
	}
	for name, id := range kept {
		if a.due(t, id) {
			t.Errorf("%s: made due", name)
		}
	}
	if after := rest(); after != before {
		t.Errorf("more than next_run_at changed:\n%s\n%s", before, after)
	}

	// The list counts the same way, and a disabled owner has nothing pending: no worker runs their watches.
	var list struct{ Items []credCounts }
	a.mustCall(t, alice, http.MethodGet, "/api/v1/credentials", nil, http.StatusOK, &list)
	if i := slices.IndexFunc(list.Items, func(c credCounts) bool { return c.ID == cred }); list.Items[i].Pending != 4 || list.Items[i].Failing != 1 {
		t.Fatalf("list: %+v", list.Items)
	}
	admin := a.actingAs(t, alice)
	a.exec(t, `UPDATE users SET disabled_at = now() WHERE id = $1`, alice.id)
	a.mustCall(t, admin, http.MethodGet, "/api/v1/credentials/"+cred, nil, http.StatusOK, &c)
	if c.Pending != 0 || c.Failing != 1 {
		t.Fatalf("disabled owner: %+v", c)
	}
}

// actingAs is an admin session acting as u, which outlives u's being disabled.
func (a *devApp) actingAs(t *testing.T, u apiUser) apiUser {
	t.Helper()
	admin := a.signIn(t, "acting-"+u.email)
	a.exec(t, `UPDATE sessions SET is_admin = true, acting_as = $2 WHERE user_id = $1`, admin.id, u.id)
	return admin
}

// 023-AC7: a refused replacement changes neither the secret nor the watches.
func TestReplaceSecretRefused(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	cred := a.newCredential(t, alice, "main")
	w := a.watchOn(t, alice, "w", cred, failing)
	for name, tt := range map[string]struct {
		as   apiUser
		body map[string]any
		code int
	}{
		"another user":  {bob, map[string]any{"secret": newSecret}, http.StatusNotFound},
		"short secret":  {alice, map[string]any{"secret": "short"}, http.StatusBadRequest},
		"with username": {alice, map[string]any{"secret": newSecret, "username": "u"}, http.StatusBadRequest},
	} {
		a.mustCall(t, tt.as, http.MethodPut, "/api/v1/credentials/"+cred+"/secret", tt.body, tt.code, nil)
		if a.due(t, w) || a.storedSecret(t, cred) != oldSecret {
			t.Errorf("%s: something changed", name)
		}
	}
}

func (a *devApp) storedSecret(t *testing.T, cred string) string {
	t.Helper()
	var ct, nonce []byte
	if err := a.pool.QueryRow(context.Background(), `SELECT secret_ciphertext, secret_nonce FROM credentials WHERE id = $1`, cred).Scan(&ct, &nonce); err != nil {
		t.Fatal(err)
	}
	box, err := secret.New(testKey)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := box.Open(ct, nonce, []byte(cred))
	if err != nil {
		t.Fatal(err)
	}
	return string(plain)
}

// 023-AC10, 023-AC11: a registry login changes its username with its password, in one call.
func TestReplaceSecretUsername(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var c credJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/credentials", map[string]any{"name": "reg", "kind": "registry_basic", "username": "robot", "secret": oldSecret}, http.StatusCreated, &c)
	path := "/api/v1/credentials/" + c.ID + "/secret"
	a.mustCall(t, alice, http.MethodPut, path, map[string]any{"secret": newSecret, "username": " robot2 "}, http.StatusOK, &c)
	if c.Username == nil || *c.Username != "robot2" || a.storedSecret(t, c.ID) != newSecret {
		t.Fatalf("%+v", c)
	}
	a.mustCall(t, alice, http.MethodPut, path, map[string]any{"secret": oldSecret}, http.StatusOK, &c)
	if c.Username == nil || *c.Username != "robot2" {
		t.Fatalf("absent username: %+v", c)
	}
	gh := a.newCredential(t, alice, "gh")
	for id, usernames := range map[string][]string{c.ID: {"", "  ", "a\x00b"}, gh: {"u", ""}} {
		for _, u := range usernames {
			var p problem
			a.mustCall(t, alice, http.MethodPut, "/api/v1/credentials/"+id+"/secret", map[string]any{"secret": newSecret, "username": u}, http.StatusBadRequest, &p)
			if len(p.Errors) != 1 || p.Errors[0].Location != "body.username" || a.storedSecret(t, id) != oldSecret {
				t.Errorf("%q: %+v", u, p)
			}
		}
	}
}

// 023-AC9: the audit row holds the metadata before and after, never a secret nor the run counts.
func TestReplaceSecretAudit(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	cred := a.newCredential(t, alice, "main")
	a.watchOn(t, alice, "w", cred, failing)
	a.mustCall(t, alice, http.MethodPut, "/api/v1/credentials/"+cred+"/secret", map[string]any{"secret": newSecret}, http.StatusOK, nil)
	rows, err := a.pool.Query(context.Background(), `SELECT action, COALESCE(before::text, ''), after::text FROM audit_log WHERE target_id = $1 ORDER BY id`, cred)
	if err != nil {
		t.Fatal(err)
	}
	type row struct{ Action, Before, After string }
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil || len(got) != 2 || got[1].Action != "credential.secret_rotated" {
		t.Fatalf("%+v %v", got, err)
	}
	if !strings.Contains(got[1].Before, "6789") || !strings.Contains(got[1].After, "3210") || !strings.Contains(got[1].After, `"used_by_count": 1`) {
		t.Errorf("metadata: %+v", got[1])
	}
	for _, r := range got {
		for _, leak := range []string{oldSecret, newSecret, "failing_count", "pending_count"} {
			if strings.Contains(r.Before+r.After, leak) {
				t.Errorf("%s holds %q: %+v", r.Action, leak, r)
			}
		}
	}
}

// 023-AC1, 023-AC5: a run that read the old secret and fails after the replacement leaves the watch due, not backed off,
// and the next run sends the new secret.
func TestReplaceSecretDuringRun(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	cred := a.newCredential(t, alice, "main")
	w := a.watchOn(t, alice, "w", cred, `last_status = 'error', consecutive_failures = 5, schedule = '24h', next_run_at = now()`)
	box, err := secret.New(testKey)
	if err != nil {
		t.Fatal(err)
	}
	seen, release := make(chan string), make(chan struct{})
	col := collectorFunc(func(ctx context.Context, c *collect.Credential) (json.RawMessage, error) {
		select {
		case seen <- c.Secret:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if c.Secret == oldSecret {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, errors.New("GET x: HTTP 401")
		}
		return json.RawMessage(`{}`), nil
	})
	wk, err := worker.New(a.pool, zap.NewNop(), box, http.DefaultClient, map[string]collect.Collector{"github_repo": col},
		worker.NewMetrics(prometheus.NewRegistry()), worker.Options{Poll: 10 * time.Millisecond, Concurrency: 1, DrainTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { wk.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	next := func() string {
		t.Helper()
		select {
		case s := <-seen:
			return s
		case <-time.After(10 * time.Second):
			t.Fatal("no run")
			return ""
		}
	}
	if s := next(); s != oldSecret {
		t.Fatalf("first run sent %q", s)
	}
	a.mustCall(t, alice, http.MethodPut, "/api/v1/credentials/"+cred+"/secret", map[string]any{"secret": newSecret}, http.StatusOK, nil)
	close(release)
	if s := next(); s != newSecret {
		t.Fatalf("rerun sent %q", s)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var c credCounts
		a.mustCall(t, alice, http.MethodGet, "/api/v1/credentials/"+cred, nil, http.StatusOK, &c)
		if c.Pending == 0 && c.Failing == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watch %s never recovered: %+v", w, c)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type collectorFunc func(ctx context.Context, c *collect.Credential) (json.RawMessage, error)

func (f collectorFunc) Collect(ctx context.Context, _ *collect.Fetcher, _ json.RawMessage, c *collect.Credential) (json.RawMessage, error) {
	return f(ctx, c)
}

func (collectorFunc) Diff(_, _ json.RawMessage) ([]collect.Event, error) { return nil, nil }

// 023-AC8: a replacement behind a key's retarget, a transfer or a purge that holds the watch and wants the credential waits
// for it. Locking the credential first deadlocks here, and testpg fails the test on the retry.
func TestReplaceSecretLockOrder(t *testing.T) {
	for name, tt := range map[string]struct {
		rival       func(t *testing.T, m *mcpApp, alice, bob, admin apiUser, watch string) <-chan int
		rivalCode   int
		replaceCode int
	}{
		"key retarget": {func(t *testing.T, m *mcpApp, alice, _, _ apiUser, watch string) <-chan int {
			out := make(chan int, 1)
			go func() {
				code, _ := m.asKey(t, alice, http.MethodPatch, "/api/v1/watches/"+watch, map[string]any{"config": map[string]any{"repo": "a/moved"}})
				out <- code
			}()
			return out
		}, http.StatusOK, http.StatusOK},
		"transfer": {func(_ *testing.T, m *mcpApp, _, bob, admin apiUser, watch string) <-chan int {
			return m.callAsync(admin, http.MethodPost, "/api/v1/admin/watches/"+watch+"/transfer", map[string]string{"to_user_id": bob.id})
		}, http.StatusOK, http.StatusNotFound},
		"purge": {func(_ *testing.T, m *mcpApp, alice, _, admin apiUser, _ string) <-chan int {
			return m.callAsync(admin, http.MethodPost, "/api/v1/admin/users/"+alice.id+"/purge", nil)
		}, http.StatusNoContent, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMCPApp(t)
			alice, bob, admin := m.user(t, "alice"), m.user(t, "bob"), m.user(t, "admin")
			m.exec(t, `UPDATE sessions SET is_admin = true WHERE user_id = $1`, admin.id)
			cred := m.newCredential(t, alice, "main")
			w := m.watchOn(t, alice, "w", cred, failing)
			if name == "key retarget" {
				// Off the default host, so the key's edit moves the credential's target; another watch vouches for the new one.
				m.watchOn(t, alice, "w2", cred, healthy)
				m.exec(t, `UPDATE watches SET config = config || '{"api_url": "https://ghe.example.test/api/v3"}' WHERE id = $1`, w)
			}
			as := m.actingAs(t, alice)
			if name == "purge" {
				m.exec(t, `UPDATE users SET disabled_at = now() WHERE id = $1`, alice.id)
			}
			ctx := context.Background()
			blocker, err := m.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(ctx) }()
			if _, err := blocker.Exec(ctx, `SELECT 1 FROM watches WHERE id = $1 FOR UPDATE`, w); err != nil {
				t.Fatal(err)
			}
			rival := tt.rival(t, m, alice, bob, admin, w)
			testpg.WaitLockWaiters(t, m.pool, 1)
			replace := m.callAsync(as, http.MethodPut, "/api/v1/credentials/"+cred+"/secret", map[string]any{"secret": newSecret})
			testpg.WaitLockWaiters(t, m.pool, 2)
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if r, p := <-rival, <-replace; r != tt.rivalCode || p != tt.replaceCode {
				t.Fatalf("%s %d, replacement %d: want %d and %d", name, r, p, tt.rivalCode, tt.replaceCode)
			}
		})
	}
}

// 023-AC8: a watch attached after the replacement locked its watches is not waited on under the credential's lock.
func TestReplaceSecretLateAttach(t *testing.T) {
	a := newDevApp(t)
	alice, bob, admin := a.signIn(t, "alice"), a.signIn(t, "bob"), a.signIn(t, "admin")
	a.exec(t, `UPDATE sessions SET is_admin = true WHERE user_id = $1`, admin.id)
	cred := a.newCredential(t, alice, "main")
	w := a.watchOn(t, alice, "late", "", healthy)
	ctx := context.Background()
	blocker, err := a.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	// Holds the replacement at the credential, and lets a session's attach (KEY SHARE) through.
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM credentials WHERE id = $1 FOR NO KEY UPDATE`, cred); err != nil {
		t.Fatal(err)
	}
	replace := a.callAsync(alice, http.MethodPut, "/api/v1/credentials/"+cred+"/secret", map[string]any{"secret": newSecret})
	testpg.WaitLockWaiters(t, a.pool, 1)
	a.mustCall(t, alice, http.MethodPatch, "/api/v1/watches/"+w, map[string]any{"credential_id": cred}, http.StatusOK, nil)
	transfer := a.callAsync(admin, http.MethodPost, "/api/v1/admin/watches/"+w+"/transfer", map[string]string{"to_user_id": bob.id})
	testpg.WaitLockWaiters(t, a.pool, 2)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r, tr := <-replace, <-transfer; r != http.StatusOK || tr != http.StatusOK {
		t.Fatalf("replacement %d, transfer %d", r, tr)
	}
}

// 023-AC12: a new credential on a watch, or none, runs it at once; the same one does not. A key leaves a rate limit's hold.
func TestCredentialChangeRunsWatch(t *testing.T) {
	m := newMCPApp(t)
	alice := m.user(t, "alice")
	c1, c2 := m.newCredential(t, alice, "one"), m.newCredential(t, alice, "two")
	w := m.watchOn(t, alice, "w", c1, failing)
	for _, tt := range []struct {
		name, from, to, status string
		key, due               bool
	}{
		{"swap", c1, c2, failing, false, true},
		{"detach", c1, "", failing, false, true},
		{"attach", "", c1, failing, false, true},
		{"same", c1, c1, failing, false, false},
		{"none to none", "", "", failing, false, false},
		{"session over a hold", c1, c2, rateLimited, false, true},
		{"key", c1, c2, failing, true, true},
		{"key under a hold", c1, c2, rateLimited, true, false},
	} {
		m.exec(t, `UPDATE watches SET credential_id = NULLIF($2, '')::uuid, `+tt.status+` WHERE id = $1`, w, tt.from)
		var code int
		body := map[string]any{"credential_id": tt.to}
		if tt.key {
			code, _ = m.asKey(t, alice, http.MethodPatch, "/api/v1/watches/"+w, body)
		} else {
			code, _ = m.call(t, alice, http.MethodPatch, "/api/v1/watches/"+w, body)
		}
		if code != http.StatusOK || m.due(t, w) != tt.due {
			t.Errorf("%s: %d, due %v, want %v", tt.name, code, m.due(t, w), tt.due)
		}
	}
}

// 023-AC20: README walks through a replacement and warns about what it does not prove.
func TestDocsDescribeReplacement(t *testing.T) {
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(raw), "\n### Replacing a credential\n")
	section, _, _ = strings.Cut(section, "\n## ")
	text := strings.Join(strings.Fields(section), " ")
	if !found {
		t.Fatal("README.md has no section on replacing a credential")
	}
	for _, want := range []string{"Create the new token", "Replace secret", "none waiting to run and none failing", "Paused watches are not checked",
		"Revoke the old token", "not that it has every permission", "GitHub may refuse the right one too for a few minutes", `"Run all"`} {
		if !strings.Contains(text, want) {
			t.Errorf("README.md, replacing a credential: no %q", want)
		}
	}
	if !strings.Contains(string(raw), "a new schedule, an unpause, a new credential or a new config take effect, the run waits") {
		t.Error("README.md does not say that a key's new credential waits under a rate limit")
	}
}

// 023-AC36: README covers the expiry settings, the digest line, the reminder, the API, a transfer and the migrations.
func TestDocsDescribeExpiry(t *testing.T) {
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(string(raw)), " ")
	for _, want := range []string{"### Expiry dates", "put no secret in it", "a line at the top of every [digest]", "A digest with no event to list is not sent",
		"Settings > Expiry reminders (14:30 UTC until you save one)", "Everyone who reads a channel sees the credential's name and date",
		"`PATCH {expires_on, expiry_warn_days, note}`", "a `PUT` without `expires_on` clears the date", "with its expiry date and note, renamed",
		"Credential expiry (migrations 30 and 31)", "reruns no watch", "They erase the dates, days, notes and reminder times"} {
		if !strings.Contains(text, want) {
			t.Errorf("README.md: no %q", want)
		}
	}
}
