package auth

import (
	"encoding/json"
	"net/http"
	"testing"
)

type meReminder struct {
	Reminder Reminder `json:"reminder"`
}

func (e *env) reminderOf(t *testing.T, token string) string {
	t.Helper()
	code, raw := e.send(t, http.MethodGet, "/api/v1/me", token, "", nil)
	var me meReminder
	if err := json.Unmarshal(raw, &me); err != nil || code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	if me.Reminder.TZ == nil {
		return me.Reminder.Time + " null"
	}
	return me.Reminder.Time + " " + *me.Reminder.TZ
}

// 023-AC45, 023-AC46: 14:30 and no zone until saved; a change touches the signed-in user alone, and the audit row holds both values.
func TestReminderSettings(t *testing.T) {
	e := setup(t, false)
	id, token, csrf := e.signedIn(t, "alice", false)
	_, other, _ := e.signedIn(t, "bob", false)
	if got := e.reminderOf(t, token); got != "14:30 null" {
		t.Fatalf("default %q", got)
	}
	for _, step := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"tz": "Europe/Paris"}, "14:30 Europe/Paris"},
		{map[string]any{"time": "08:05"}, "08:05 Europe/Paris"},
		{map[string]any{}, "08:05 Europe/Paris"},
		{map[string]any{"time": "23:59", "tz": "UTC"}, "23:59 UTC"},
	} {
		code, raw := e.send(t, http.MethodPatch, "/api/v1/me", token, csrf, map[string]any{"reminder": step.body})
		if got := e.reminderOf(t, token); code != http.StatusOK || got != step.want {
			t.Fatalf("%v: %d %s, then %q", step.body, code, raw, got)
		}
	}
	if got := e.reminderOf(t, other); got != "14:30 null" {
		t.Fatalf("bob got alice's: %q", got)
	}
	if n := e.count(t, `SELECT count(*) FROM audit_log WHERE action = 'user.settings_updated' AND actor_user_id = $1 AND target_id = $1::text
		AND before = '{"reminder": {"time": "14:30", "tz": null}}' AND after = '{"reminder": {"time": "14:30", "tz": "Europe/Paris"}}'`, id); n != 1 {
		t.Fatalf("%d matching audit rows", n)
	}

	for _, tt := range []struct {
		field string
		value string
	}{{"time", "24:00"}, {"time", "9:00"}, {"time", ""}, {"time", "14:30:00"}, {"tz", ""}, {"tz", "Local"}, {"tz", "Mars/Olympus"}, {"tz", "../etc/passwd"}} {
		code, raw := e.send(t, http.MethodPatch, "/api/v1/me", token, csrf, map[string]any{"reminder": map[string]any{tt.field: tt.value}})
		var p struct{ Errors []struct{ Location string } }
		_ = json.Unmarshal(raw, &p)
		if code != http.StatusBadRequest || len(p.Errors) != 1 || p.Errors[0].Location != "body.reminder."+tt.field {
			t.Errorf("%s=%q: %d %s", tt.field, tt.value, code, raw)
		}
	}
	if got := e.reminderOf(t, token); got != "23:59 UTC" {
		t.Fatalf("a refused change stored %q", got)
	}
	if code, _ := e.send(t, http.MethodPatch, "/api/v1/me", token, "", map[string]any{"reminder": map[string]any{"time": "10:00"}}); code != http.StatusForbidden {
		t.Errorf("without the CSRF token: %d", code)
	}
}

// 023-AC45, 023-AC46: an admin acting as someone changes that account, on its behalf; a purge resets it.
func TestReminderActingAndPurge(t *testing.T) {
	e := setup(t, false)
	admin, token, csrf := e.signedIn(t, "admin", true)
	alice, _, _ := e.signedIn(t, "alice", false)
	e.exec(t, `UPDATE sessions SET acting_as = $2 WHERE user_id = $1`, admin, alice)
	body := map[string]any{"reminder": map[string]any{"time": "07:00", "tz": "Asia/Tokyo"}}
	if code, raw := e.send(t, http.MethodPatch, "/api/v1/me", token, csrf, body); code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	if n := e.count(t, `SELECT count(*) FROM users WHERE id = $1 AND reminder_at = '07:00' AND reminder_tz = 'Asia/Tokyo'`, alice); n != 1 {
		t.Fatal("not alice's")
	}
	if n := e.count(t, `SELECT count(*) FROM audit_log WHERE action = 'user.settings_updated' AND actor_user_id = $1 AND on_behalf_of = $2`, admin, alice); n != 1 {
		t.Fatal("the audit row does not name the admin")
	}
	e.exec(t, `UPDATE sessions SET acting_as = NULL`)
	e.exec(t, `UPDATE users SET disabled_at = now() WHERE id = $1`, alice)
	if code, raw := e.purge(t, token, csrf, alice); code != http.StatusNoContent {
		t.Fatalf("purge %d %s", code, raw)
	}
	if n := e.count(t, `SELECT count(*) FROM users WHERE id = $1 AND reminder_at = '14:30' AND reminder_tz IS NULL`, alice); n != 1 {
		t.Fatal("the purge kept the reminder settings")
	}
}

// 023-AC46: a change that waited behind a purge does not bring settings back to the blanked account.
func TestReminderRacingPurge(t *testing.T) {
	e := setup(t, false)
	alice, token, csrf := e.signedIn(t, "alice", false)
	tx := e.begin(t)
	if _, err := tx.Exec(t.Context(), `UPDATE users SET purged_at = now(), disabled_at = now() WHERE id = $1`, alice); err != nil {
		t.Fatal(err)
	}
	patch := e.sendAsync(http.MethodPatch, "/api/v1/me", token, csrf, map[string]any{"reminder": map[string]any{"tz": "Asia/Tokyo"}})
	e.waitLockWaiters(t, 1)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code := <-patch; code != http.StatusConflict || e.count(t, `SELECT count(*) FROM users WHERE reminder_tz IS NOT NULL`) != 0 {
		t.Fatalf("%d", code)
	}
}
