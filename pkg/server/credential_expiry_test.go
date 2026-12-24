package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gedour/gedour/pkg/testpg"
)

type credExpiry struct {
	credCounts
	ExpiresOn *string `json:"expires_on"`
	WarnDays  int     `json:"expiry_warn_days"`
	In        *int    `json:"expires_in_days"`
	Note      string  `json:"note"`
}

func (c credExpiry) is(t *testing.T, step, on string, warn int, note string) {
	t.Helper()
	got := ""
	if c.ExpiresOn != nil {
		got = *c.ExpiresOn
	}
	if got != on || c.WarnDays != warn || c.Note != note || (c.In == nil) != (on == "") {
		t.Fatalf("%s: %q %d %q in %v, want %q %d %q", step, got, c.WarnDays, c.Note, c.In, on, warn, note)
	}
}

// inDays is the UTC date n days from today.
func inDays(n int) string { return time.Now().UTC().AddDate(0, 0, n).Format(time.DateOnly) }

// 023-AC22, 023-AC24, 023-AC26: the date, the days and the note are set on create, changed alone, and follow a replacement:
// the date goes with the old secret, the days and the note stay.
func TestCredentialExpirySettings(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var c credExpiry
	a.mustCall(t, alice, http.MethodPost, "/api/v1/credentials", map[string]any{"name": "plain", "kind": "github_token", "secret": oldSecret, "expires_on": "", "note": ""}, http.StatusCreated, &c)
	c.is(t, "defaults", "", 14, "")
	c = credExpiry{}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/credentials", map[string]any{"name": "full", "kind": "github_token", "secret": oldSecret,
		"expires_on": inDays(30), "expiry_warn_days": 7, "note": "ask ops\nscopes: repo"}, http.StatusCreated, &c)
	c.is(t, "created", inDays(30), 7, "ask ops\nscopes: repo")
	if *c.In != 30 {
		t.Fatalf("in %d days", *c.In)
	}
	path := "/api/v1/credentials/" + c.ID
	w := a.watchOn(t, alice, "w", c.ID, failing)
	patch := func(body map[string]any) (c credExpiry) {
		t.Helper()
		a.mustCall(t, alice, http.MethodPatch, path, body, http.StatusOK, &c)
		return c
	}
	patch(map[string]any{}).is(t, "empty patch", inDays(30), 7, "ask ops\nscopes: repo")
	patch(map[string]any{"expires_on": inDays(-2)}).is(t, "past date", inDays(-2), 7, "ask ops\nscopes: repo")
	patch(map[string]any{"expiry_warn_days": 365}).is(t, "days", inDays(-2), 365, "ask ops\nscopes: repo")
	patch(map[string]any{"note": strings.Repeat("é", 1000)}).is(t, "long note", inDays(-2), 365, strings.Repeat("é", 1000))
	patch(map[string]any{"expires_on": "", "note": ""}).is(t, "cleared", "", 365, "")
	if a.storedSecret(t, c.ID) != oldSecret || a.due(t, w) {
		t.Fatal("a patch touched the secret or the watch")
	}

	patch(map[string]any{"expires_on": inDays(3), "note": "keep"})
	replace := func(body map[string]any) (c credExpiry) {
		t.Helper()
		body["secret"] = newSecret
		a.mustCall(t, alice, http.MethodPut, path+"/secret", body, http.StatusOK, &c)
		return c
	}
	replace(map[string]any{}).is(t, "replaced", "", 365, "keep")
	replace(map[string]any{"expires_on": inDays(90), "expiry_warn_days": 10, "note": "new"}).is(t, "replaced with settings", inDays(90), 10, "new")
	replace(map[string]any{"expires_on": "", "note": ""}).is(t, "replaced and cleared", "", 10, "")
	var one credExpiry
	a.mustCall(t, alice, http.MethodGet, path, nil, http.StatusOK, &one)
	one.is(t, "read back", "", 10, "")
}

// 023-AC23, 023-AC24: a bad setting is a 400 naming the field on every route that takes it, and changes nothing.
func TestCredentialExpiryRefused(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	cred := a.newCredential(t, alice, "main")
	w := a.watchOn(t, alice, "w", cred, failing)
	path := "/api/v1/credentials/" + cred
	for _, tt := range []struct {
		field string
		value any
	}{
		{"expires_on", "2027-13-01"}, {"expires_on", "01/02/2027"}, {"expires_on", "2027-01-02T00:00:00Z"}, {"expires_on", "0000-01-01"}, {"expires_on", " "},
		{"expiry_warn_days", 0}, {"expiry_warn_days", 366}, {"expiry_warn_days", -1},
		{"note", strings.Repeat("x", 1001)}, {"note", "a\x00b"},
	} {
		for _, r := range []struct {
			method, path string
			body         map[string]any
		}{
			{http.MethodPost, "/api/v1/credentials", map[string]any{"name": "new", "kind": "github_token", "secret": newSecret}},
			{http.MethodPatch, path, map[string]any{}},
			{http.MethodPut, path + "/secret", map[string]any{"secret": newSecret}},
		} {
			r.body[tt.field] = tt.value
			var p problem
			a.mustCall(t, alice, r.method, r.path, r.body, http.StatusBadRequest, &p)
			if len(p.Errors) != 1 || p.Errors[0].Location != "body."+tt.field {
				t.Errorf("%s %s=%v: %+v", r.method, tt.field, tt.value, p)
			}
		}
	}
	a.mustCall(t, bob, http.MethodPatch, path, map[string]any{"note": "x"}, http.StatusNotFound, nil)
	var c credExpiry
	a.mustCall(t, alice, http.MethodGet, path, nil, http.StatusOK, &c)
	c.is(t, "unchanged", "", 14, "")
	if a.storedSecret(t, cred) != oldSecret || a.due(t, w) || a.countRows(t, `SELECT count(*) FROM credentials`) != 1 {
		t.Fatal("a refused request changed something")
	}
}

// 023-AC9, 023-AC25: the audit log holds the dates and the days, that a note changed but never its text, and no run count.
func TestCredentialExpiryAudit(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	const note = "NOTETEXT"
	var c credExpiry
	a.mustCall(t, alice, http.MethodPost, "/api/v1/credentials", map[string]any{"name": "c", "kind": "github_token", "secret": oldSecret, "note": note + "1", "expires_on": "2027-01-02"}, http.StatusCreated, &c)
	path := "/api/v1/credentials/" + c.ID
	a.mustCall(t, alice, http.MethodPatch, path, map[string]any{"note": note + "2", "expires_on": "2027-03-04", "expiry_warn_days": 5}, http.StatusOK, nil)
	a.mustCall(t, alice, http.MethodPatch, path, map[string]any{"expiry_warn_days": 6}, http.StatusOK, nil)
	a.mustCall(t, alice, http.MethodPut, path+"/secret", map[string]any{"secret": newSecret, "note": note + "3"}, http.StatusOK, nil)
	a.mustCall(t, alice, http.MethodPut, path+"/secret", map[string]any{"secret": newSecret}, http.StatusOK, nil)
	a.mustCall(t, alice, http.MethodDelete, path, nil, http.StatusNoContent, nil)
	rows, err := a.pool.Query(context.Background(), `SELECT action, COALESCE(before, 'null'), COALESCE(after, 'null') FROM audit_log WHERE target_id = $1 ORDER BY id`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		Action        string
		Before, After map[string]any
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil || len(got) != 6 {
		t.Fatalf("%+v %v", got, err)
	}
	raw, _ := json.Marshal(got)
	for _, leak := range []string{note, `"note"`, "failing_count", "pending_count", "expires_in_days"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the audit log holds %q: %s", leak, raw)
		}
	}
	for i, want := range []struct {
		action  string
		changed any
	}{{"credential.created", nil}, {"credential.updated", true}, {"credential.updated", false}, {"credential.secret_rotated", true}, {"credential.secret_rotated", false}, {"credential.deleted", nil}} {
		if got[i].Action != want.action || got[i].After["note_changed"] != want.changed {
			t.Errorf("%d: %+v, want %+v", i, got[i], want)
		}
	}
	if b, af := got[1].Before, got[1].After; b["expires_on"] != "2027-01-02" || b["expiry_warn_days"] != 14.0 || af["expires_on"] != "2027-03-04" || af["expiry_warn_days"] != 5.0 {
		t.Errorf("updated: %+v", got[1])
	}
}

// 023-AC42: a new secret, date or owner forgets the last warning; other edits, the same date again included, keep it.
func TestCredentialWarningStartsOver(t *testing.T) {
	a := newDevApp(t)
	alice, bob, admin := a.signIn(t, "alice"), a.signIn(t, "bob"), a.signIn(t, "admin")
	a.exec(t, `UPDATE sessions SET is_admin = true WHERE user_id = $1`, admin.id)
	cred := a.newCredential(t, alice, "main")
	w := a.watchOn(t, alice, "w", cred, healthy)
	path := "/api/v1/credentials/" + cred
	for _, tt := range []struct {
		name string
		do   func()
		kept bool
	}{
		{"days", func() {
			a.mustCall(t, alice, http.MethodPatch, path, map[string]any{"expiry_warn_days": 3}, http.StatusOK, nil)
		}, true},
		{"note", func() { a.mustCall(t, alice, http.MethodPatch, path, map[string]any{"note": "n"}, http.StatusOK, nil) }, true},
		{"same date", func() {
			a.mustCall(t, alice, http.MethodPatch, path, map[string]any{"expires_on": "2027-01-02"}, http.StatusOK, nil)
		}, true},
		{"date", func() {
			a.mustCall(t, alice, http.MethodPatch, path, map[string]any{"expires_on": "2027-01-03"}, http.StatusOK, nil)
		}, false},
		{"no date", func() {
			a.mustCall(t, alice, http.MethodPatch, path, map[string]any{"expires_on": ""}, http.StatusOK, nil)
		}, false},
		{"secret, same date", func() {
			a.mustCall(t, alice, http.MethodPut, path+"/secret", map[string]any{"secret": newSecret, "expires_on": "2027-01-02"}, http.StatusOK, nil)
		}, false},
		{"owner", func() {
			a.mustCall(t, admin, http.MethodPost, "/api/v1/admin/watches/"+w+"/transfer", map[string]string{"to_user_id": bob.id}, http.StatusOK, nil)
		}, false},
	} {
		a.exec(t, `UPDATE credentials SET expires_on = '2027-01-02', expiry_warned_at = now(), expiry_notice_at = now() WHERE id = $1`, cred)
		tt.do()
		if n := a.countRows(t, `SELECT num_nonnulls(expiry_warned_at, expiry_notice_at) FROM credentials WHERE id = $1`, cred); n != map[bool]int{true: 2}[tt.kept] {
			t.Errorf("%s: %d of the 2 marks left", tt.name, n)
		}
	}
}

// 023-AC22: two edits of different fields at once both hold: each reads the row under its lock.
func TestCredentialPatchesDoNotOverwrite(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	path := "/api/v1/credentials/" + a.newCredential(t, alice, "main")
	ctx := context.Background()
	blocker, err := a.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM credentials FOR NO KEY UPDATE`); err != nil {
		t.Fatal(err)
	}
	note := a.callAsync(alice, http.MethodPatch, path, map[string]any{"note": "n"})
	date := a.callAsync(alice, http.MethodPatch, path, map[string]any{"expires_on": "2027-01-02"})
	testpg.WaitLockWaiters(t, a.pool, 2)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n, d := <-note, <-date; n != http.StatusOK || d != http.StatusOK {
		t.Fatal(n, d)
	}
	var c credExpiry
	a.mustCall(t, alice, http.MethodGet, path, nil, http.StatusOK, &c)
	c.is(t, "both", "2027-01-02", 14, "n")
}
