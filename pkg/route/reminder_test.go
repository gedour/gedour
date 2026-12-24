package route

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/gedour/gedour/pkg/notify"
)

func instant(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// 023-AC40: half the days, rounded up, at the user's time in their zone, clock changes included, and never past the start of the date.
func TestRemindAt(t *testing.T) {
	for _, tt := range []struct {
		date     string
		warn     int
		hm, zone string
		want     string
	}{
		{"2027-01-15", 14, "14:30", "UTC", "2027-01-08T14:30:00Z"},
		{"2027-01-15", 15, "14:30", "UTC", "2027-01-07T14:30:00Z"},
		{"2027-01-15", 1, "14:30", "UTC", "2027-01-14T14:30:00Z"},
		{"2027-01-15", 365, "14:30", "UTC", "2026-07-16T14:30:00Z"},
		{"2027-01-15", 14, "14:30", "Europe/Paris", "2027-01-08T13:30:00Z"},
		{"2027-07-15", 14, "14:30", "Europe/Paris", "2027-07-08T12:30:00Z"},
		{"2027-01-15", 14, "08:00", "Pacific/Auckland", "2027-01-07T19:00:00Z"},
		// 02:30 does not exist that night, and exists twice this one.
		{"2027-04-04", 14, "02:30", "Europe/Paris", "2027-03-28T01:00:00Z"},
		{"2027-11-07", 14, "02:30", "Europe/Paris", "2027-10-31T00:30:00Z"},
		// 23:00 the day before is past midnight UTC in California.
		{"2027-01-15", 1, "23:00", "America/Los_Angeles", "2027-01-15T00:00:00Z"},
	} {
		loc, err := time.LoadLocation(tt.zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := remindAt(instant(t, tt.date+"T00:00:00Z"), tt.warn, tt.hm, loc); !got.Equal(instant(t, tt.want)) {
			t.Errorf("%+v: %s", tt, got.UTC().Format(time.RFC3339))
		}
	}
}

func (e *digestEnv) reminder(t *testing.T, pool *pgxpool.Pool, now *time.Time) *Reminder {
	t.Helper()
	d := e.deliverer(t, pool)
	r := NewReminder(pool, zap.NewNop(), e.box, d.sender, time.Second)
	r.clock = func(context.Context, pgx.Tx) (time.Time, error) { return *now, nil }
	return r
}

// dated stores a credential of owner that a watch uses, expiring on date.
func (e *env) dated(t *testing.T, owner, name, date string) string {
	t.Helper()
	id := e.credential(t, owner, name, nil, false)
	e.sql(t, `UPDATE credentials SET expires_on = $2::text::date WHERE id = $1`, id, date)
	return id
}

// 023-AC37, 023-AC38, 023-AC40, 023-AC44: one message without events at the time, then no other; not again after it was accepted.
func TestReminderOnce(t *testing.T) {
	e := newDigestEnv(t)
	e.digestRule(t, e.alice, nil, "", e.tgChannel(t, e.alice))
	e.dated(t, e.alice, "gh <1>", "2027-01-15")
	now := instant(t, "2027-01-08T14:29:59Z")
	r := e.reminder(t, e.pool, &now)
	r.pass(context.Background())
	if got := e.messages(); len(got) != 0 {
		t.Fatalf("early: %+v", got)
	}
	now = now.Add(time.Second)
	r.pass(context.Background())
	want := "<b>Credential expiry</b>\nCredential gh &lt;1&gt; expires in 7 days (2027-01-15)\n\n<a href=\"https://gedour.test/settings/credentials\">Open the credentials</a>"
	if got := e.messages(); len(got) != 1 || got[0].Text != want {
		t.Fatalf("%+v, want %q", got, want)
	}
	for range 3 {
		now = now.Add(2 * time.Hour)
		r.pass(context.Background())
	}
	if n := len(e.messages()); n != 1 || !slices.Equal(e.warned(t), []string{"gh <1>"}) {
		t.Fatalf("%d messages, warned %v", n, e.warned(t))
	}
}

// 023-AC40, 023-AC46: the owner's own time and zone, read at each pass; a zone that no longer loads counts as UTC.
func TestReminderUserTime(t *testing.T) {
	e := newDigestEnv(t)
	e.digestRule(t, e.alice, nil, "", e.tgChannel(t, e.alice))
	e.dated(t, e.alice, "gh", "2027-01-15")
	now := instant(t, "2027-01-08T07:00:00Z")
	r := e.reminder(t, e.pool, &now)
	for _, step := range []struct {
		at, zone string
		want     int
	}{{"08:01", "Europe/Paris", 0}, {"07:01", "Gone/Nowhere", 0}, {"08:00", "Europe/Paris", 1}} {
		e.sql(t, `UPDATE users SET reminder_at = $2, reminder_tz = $3 WHERE id = $1`, e.alice, step.at, step.zone)
		r.pass(context.Background())
		if n := len(e.messages()); n != step.want {
			t.Fatalf("%+v: %d messages", step, n)
		}
	}
	e.dated(t, e.alice, "other", "2027-01-15")
	e.sql(t, `UPDATE users SET reminder_at = '07:00', reminder_tz = 'Gone/Nowhere' WHERE id = $1`, e.alice)
	r.pass(context.Background())
	if n := len(e.messages()); n != 2 {
		t.Fatalf("unknown zone: %d messages", n)
	}
	// 08:00 in Auckland falls on the day before in UTC: 8 days left there, one more than the half.
	e.dated(t, e.alice, "south", "2027-01-15")
	e.sql(t, `UPDATE users SET reminder_at = '08:00', reminder_tz = 'Pacific/Auckland' WHERE id = $1`, e.alice)
	now = instant(t, "2027-01-07T18:59:59Z")
	r.pass(context.Background())
	if n := len(e.messages()); n != 2 {
		t.Fatalf("Auckland, early: %d messages", n)
	}
	now = instant(t, "2027-01-07T19:00:00Z")
	r.pass(context.Background())
	if got := e.messages(); len(got) != 3 || !strings.Contains(got[2].Text, "expires in 8 days") {
		t.Fatalf("Auckland: %+v", got)
	}
}

// 023-AC37, 023-AC41, 023-AC44: everything is checked again when the reminder is taken: a try left waiting does not outlive its reason.
func TestReminderNotDue(t *testing.T) {
	for name, tt := range map[string]struct {
		change string
		now    string
		want   int
	}{
		"due":             {`SELECT 1`, "2027-01-08T14:30:00Z", 1},
		"last minute":     {`SELECT 1`, "2027-01-15T23:59:00Z", 1},
		"over":            {`SELECT 1`, "2027-01-16T00:00:00Z", 0},
		"fewer days":      {`UPDATE credentials SET expiry_warn_days = 2`, "2027-01-08T14:30:00Z", 0},
		"digest warned":   {`UPDATE credentials SET expiry_warned_at = now()`, "2027-01-08T14:30:00Z", 0},
		"no date":         {`UPDATE credentials SET expires_on = NULL`, "2027-01-08T14:30:00Z", 0},
		"no watch":        {`UPDATE watches SET credential_id = NULL`, "2027-01-08T14:30:00Z", 0},
		"disabled owner":  {`UPDATE users SET disabled_at = now()`, "2027-01-08T14:30:00Z", 0},
		"waiting":         {`UPDATE credentials SET expiry_notice_at = '2027-01-08T14:31:00Z'`, "2027-01-08T14:30:00Z", 0},
		"waited":          {`UPDATE credentials SET expiry_notice_at = '2027-01-08T14:30:00Z'`, "2027-01-08T14:30:00Z", 1},
		"no channel left": {`UPDATE rules SET enabled = false`, "2027-01-08T14:30:00Z", 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newDigestEnv(t)
			e.digestRule(t, e.alice, nil, "", e.tgChannel(t, e.alice))
			e.dated(t, e.alice, "gh", "2027-01-15")
			e.sql(t, tt.change)
			now := instant(t, tt.now)
			e.reminder(t, e.pool, &now).pass(context.Background())
			if got := e.messages(); len(got) != tt.want {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// 023-AC39: the digest rules' channels, or every enabled rule's when there are none; only types that take a digest, never another user's.
func TestReminderChannels(t *testing.T) {
	e := newDigestEnv(t)
	bob := e.user(t, "bob")
	digest, both, plain, off, hook, bobs := e.tgChannel(t, e.alice), e.tgChannel(t, e.alice), e.tgChannel(t, e.alice), e.tgChannel(t, e.alice), e.webhook(t, e.alice, "https://x.test"), e.tgChannel(t, bob)
	rules := []string{e.digestRule(t, e.alice, nil, "", digest, both, hook)}
	e.rule(t, e.alice, nil, "", both, plain, hook)
	disabled := e.digestRule(t, e.alice, nil, "", off)
	e.sql(t, `UPDATE rules SET enabled = false WHERE id = $1`, disabled)
	e.digestRule(t, bob, nil, "", bobs)
	now := time.Now()
	r := e.reminder(t, e.pool, &now)
	check := func(step string, want ...string) {
		t.Helper()
		slices.Sort(want)
		got, err := r.channels(context.Background(), e.alice)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %v %v, want %v", step, got, err, want)
		}
	}
	check("digest rules", digest, both)
	// A digest rule left with a webhook alone reaches nobody: the other rules' channels stand in.
	e.sql(t, `DELETE FROM rule_channels WHERE rule_id = $1 AND channel_id <> $2`, rules[0], hook)
	check("digest rule on a webhook", both, plain)
	e.sql(t, `UPDATE rules SET enabled = false WHERE owner_id = $1`, e.alice)
	check("none")
}

// 023-AC41: a failure on every channel waits an hour, one accepted channel is enough, and nothing goes out past the date.
func TestReminderRetries(t *testing.T) {
	e := newDigestEnv(t)
	e.digestRule(t, e.alice, nil, "", e.tgChannel(t, e.alice))
	e.dated(t, e.alice, "gh", "2027-01-15")
	now := instant(t, "2027-01-15T22:00:00Z")
	r := e.reminder(t, e.pool, &now)
	e.failing.Store(true)
	for _, step := range []struct {
		after time.Duration
		want  int
	}{{0, 1}, {59 * time.Minute, 1}, {time.Minute, 2}, {time.Hour, 2}} {
		now = now.Add(step.after)
		r.pass(context.Background())
		if n := len(e.messages()); n != step.want {
			t.Fatalf("at %s: %d tries, want %d", now, n, step.want)
		}
	}
	if w := e.warned(t); len(w) != 0 {
		t.Fatalf("a failed reminder counts: %v", w)
	}

	// A broken channel next to a good one.
	e.failing.Store(false)
	broken := e.tgChannel(t, e.alice)
	e.sql(t, `UPDATE channels SET config = '[]' WHERE id = $1`, broken)
	e.digestRule(t, e.alice, nil, "", broken)
	e.sql(t, `UPDATE credentials SET expiry_notice_at = NULL`)
	now = instant(t, "2027-01-15T23:30:00Z")
	r.pass(context.Background())
	if n := len(e.messages()); n != 3 || !slices.Equal(e.warned(t), []string{"gh"}) {
		t.Fatalf("%d messages, warned %v", n, e.warned(t))
	}
}

// 023-AC43, 023-AC44: replicas side by side send one message per owner, naming three credentials and covering them all.
func TestReminderTwoReplicas(t *testing.T) {
	e := newDigestEnv(t)
	owners := []string{e.alice}
	for i := range 5 {
		owners = append(owners, e.user(t, fmt.Sprintf("u%d", i)))
	}
	for _, o := range owners {
		e.digestRule(t, o, nil, "", e.tgChannel(t, o))
		for i := range 5 {
			e.dated(t, o, fmt.Sprintf("c%d", i), fmt.Sprintf("2027-01-1%d", 1+i))
		}
	}
	now := instant(t, "2027-01-08T14:30:00Z")
	var wg sync.WaitGroup
	for range 4 {
		r := e.reminder(t, connect(t, e.url), &now)
		wg.Go(func() {
			for range 3 {
				r.pass(context.Background())
			}
		})
	}
	wg.Wait()
	got := e.messages()
	if len(got) != len(owners) {
		t.Fatalf("%d messages for %d owners", len(got), len(owners))
	}
	for _, m := range got {
		if !strings.Contains(m.Text, "Credential c0 expires in 3 days (2027-01-11)\nCredential c1 expires in 4 days (2027-01-12)\nCredential c2 expires in 5 days (2027-01-13)\n+2 more credentials expiring") {
			t.Errorf("%q", m.Text)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM credentials WHERE expiry_warned_at IS NULL`); n != 0 {
		t.Errorf("%d credentials left unannounced", n)
	}
}

// 023-AC42: a secret replaced while its reminder is being sent gets its own.
func TestReminderDuringReplacement(t *testing.T) {
	e := newDigestEnv(t)
	e.digestRule(t, e.alice, nil, "", e.tgChannel(t, e.alice))
	id := e.dated(t, e.alice, "gh", "2027-01-15")
	sent := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if sent++; sent == 1 {
			if _, err := e.pool.Exec(context.Background(), `UPDATE credentials SET secret_nonce = '\x01', expiry_warned_at = NULL, expiry_notice_at = NULL WHERE id = $1`, id); err != nil {
				t.Error(err)
			}
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	e.tg = srv.URL
	now := instant(t, "2027-01-08T14:30:00Z")
	r := e.reminder(t, e.pool, &now)
	r.pass(context.Background())
	if w := e.warned(t); len(w) != 0 {
		t.Fatalf("the old secret's reminder counts for the new one: %v", w)
	}
	r.pass(context.Background())
	if w := e.warned(t); sent != 2 || len(w) != 1 {
		t.Fatalf("%d sent, warned %v", sent, w)
	}
}

// 023-AC41, 023-AC44: a push reminder opens the credentials page under its own tag, and one device of two is enough.
func TestReminderWebPush(t *testing.T) {
	p := newPushEnv(t)
	alice := p.user(t, "alice")
	p.device(t, alice, "ok", false)
	p.device(t, alice, "flaky", false)
	ch := p.channel(t, alice, true)
	p.digestRule(t, alice, nil, "", ch)
	p.dated(t, alice, "gh", "2027-01-15")
	p.dated(t, alice, "gl", "2027-01-16")
	now := instant(t, "2027-01-09T14:30:00Z")
	d := p.deliverer(t)
	r := NewReminder(p.pool, zap.NewNop(), p.box, d.sender, time.Second)
	r.clock = func(context.Context, pgx.Tx) (time.Time, error) { return now, nil }
	p.failing.Store(true)
	r.pass(context.Background())
	now = now.Add(2 * time.Hour)
	r.pass(context.Background())
	got := p.up.Received()
	if len(got) != 1 || len(p.warned(t)) != 2 {
		t.Fatalf("%d pushes, warned %v", len(got), p.warned(t))
	}
	var m notify.PushMessage
	if err := json.Unmarshal([]byte(got[0].Body), &m); err != nil {
		t.Fatal(err)
	}
	want := notify.PushMessage{Title: "Credential expiry", Body: "Credential gh expires in 6 days (2027-01-15)\n+1 more credential expiring",
		URL: "/settings/credentials", Tag: "gedour-expiry-" + ch, Silent: true}
	if m != want {
		t.Fatalf("%+v, want %+v", m, want)
	}
}

// 023-AC41: a Talk channel paused after a 401, or with a delivery being sent, is left alone for that try.
func TestReminderTalkHeld(t *testing.T) {
	for name, tt := range map[string]struct {
		row  string
		want int
	}{
		"free":         {``, 1},
		"paused":       {`status = 'dead', last_error = 'nextcloud talk: HTTP 401', next_attempt_at = now()`, 0},
		"pause over":   {`status = 'dead', last_error = 'nextcloud talk: HTTP 401', next_attempt_at = now() - interval '31 minutes'`, 1},
		"busy":         {`leased_until = now() + interval '1 minute'`, 0},
		"lease passed": {`leased_until = now() - interval '1 minute'`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newDigestEnv(t)
			var hits int
			var text string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var m struct{ Message string }
				_ = json.NewDecoder(r.Body).Decode(&m)
				hits, text = hits+1, m.Message
				w.WriteHeader(http.StatusCreated)
			}))
			t.Cleanup(srv.Close)
			var ch string
			e.scalar(t, &ch, `INSERT INTO channels (owner_id, name, type, config, updated_at) VALUES ($1, 'talk', 'nextcloud_talk', jsonb_build_object('url', $2::text, 'conversation', 'room'), now() - interval '1 day') RETURNING id::text`, e.alice, srv.URL)
			e.digestRule(t, e.alice, nil, "", ch)
			e.dated(t, e.alice, "gh", "2027-01-15")
			if tt.row != "" {
				ev := e.event(t, e.watch(t, e.alice), "release.published", "v1")
				e.sql(t, `INSERT INTO deliveries (event_id, channel_id) VALUES ($1, $2)`, ev, ch)
				e.sql(t, `UPDATE deliveries SET `+tt.row)
			}
			now := instant(t, "2027-01-08T14:30:00Z")
			e.reminder(t, e.pool, &now).pass(context.Background())
			if hits != tt.want || len(e.warned(t)) != tt.want {
				t.Fatalf("%d sent, warned %v", hits, e.warned(t))
			}
			if tt.want == 1 && !strings.HasPrefix(text, "**Credential expiry**\nCredential gh expires in 7 days") {
				t.Errorf("%q", text)
			}
		})
	}
}

// 023-AC37, 023-AC44, 023-AC46: an owner whose turn comes after other sends is checked again: what changed meanwhile stops its reminder.
func TestReminderCheckedAfterWait(t *testing.T) {
	for name, change := range map[string]string{
		"disabled owner": `UPDATE users SET disabled_at = now() WHERE id = $1`,
		"later time":     `UPDATE users SET reminder_at = '23:00' WHERE id = $1`,
		"replaced":       `UPDATE credentials SET secret_nonce = '\x01' WHERE owner_id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newDigestEnv(t)
			started, release := make(chan string, reminderParallel+1), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var m tgMessage
				_ = json.NewDecoder(r.Body).Decode(&m)
				started <- m.Text
				<-release
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(unblock)
			e.tg = srv.URL
			waiting := map[string]string{}
			for i := range reminderParallel + 1 {
				cred := fmt.Sprintf("c%d", i)
				o := e.user(t, "owner-"+cred)
				e.digestRule(t, o, nil, "", e.tgChannel(t, o))
				e.dated(t, o, cred, "2027-01-15")
				waiting[cred] = o
			}
			now := instant(t, "2027-01-08T14:30:00Z")
			r := e.reminder(t, e.pool, &now)
			done := make(chan struct{})
			go func() { r.pass(context.Background()); close(done) }()
			// Every slot is taken: the owner left is the one that waits, whichever it is.
			for range reminderParallel {
				text := <-started
				maps.DeleteFunc(waiting, func(cred, _ string) bool { return strings.Contains(text, "Credential "+cred+" ") })
			}
			if len(waiting) != 1 {
				t.Fatalf("waiting: %v", waiting)
			}
			for _, o := range waiting {
				e.sql(t, change, o)
			}
			unblock()
			<-done
			if len(started) != 0 {
				t.Errorf("sent after the change: %q", <-started)
			}
			warned := e.warned(t)
			for cred := range waiting {
				if len(warned) != reminderParallel || slices.Contains(warned, cred) {
					t.Errorf("warned %v, %s was waiting", warned, cred)
				}
			}
		})
	}
}

// A stop lets a reminder being sent finish within the drain and records it, and cuts one that takes longer.
func TestReminderStop(t *testing.T) {
	for name, tt := range map[string]struct {
		drain  time.Duration
		warned int
	}{"finished": {10 * time.Second, 1}, "cut": {50 * time.Millisecond, 0}} {
		t.Run(name, func(t *testing.T) {
			e := newDigestEnv(t)
			e.digestRule(t, e.alice, nil, "", e.tgChannel(t, e.alice))
			e.dated(t, e.alice, "gh", "2027-01-15")
			started, release := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
				}
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			t.Cleanup(srv.Close)
			e.tg = srv.URL
			now := instant(t, "2027-01-08T14:30:00Z")
			r := e.reminder(t, e.pool, &now)
			r.drain = tt.drain
			ctx, stop := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { r.Run(ctx); close(done) }()
			<-started
			stop()
			if tt.warned == 1 {
				close(release)
			}
			select {
			case <-done:
			case <-time.After(8 * time.Second):
				t.Fatal("Run did not stop")
			}
			if n := len(e.warned(t)); n != tt.warned {
				t.Fatalf("%d warned, want %d", n, tt.warned)
			}
		})
	}
}
