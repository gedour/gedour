package route

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gedour/gedour/pkg/notify"
)

// credential stores a credential of owner expiring in days (nil: no date), used by a watch unless unused.
func (e *env) credential(t *testing.T, owner, name string, days *int, unused bool) string {
	t.Helper()
	var id string
	e.scalar(t, &id, `INSERT INTO credentials (id, owner_id, name, kind, secret_ciphertext, secret_nonce, key_version, expires_on)
		VALUES (gen_random_uuid(), $1, $2, 'github_token', '\x00', gen_random_uuid()::text::bytea, 1, (now() AT TIME ZONE 'UTC')::date + $3::int) RETURNING id::text`, owner, name, days)
	if !unused {
		w := e.watch(t, owner)
		e.sql(t, `UPDATE watches SET credential_id = $2 WHERE id = $1`, w, id)
	}
	return id
}

func (e *env) sql(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// warned lists the names of the credentials a message warned of.
func (e *env) warned(t *testing.T) []string {
	t.Helper()
	var names []string
	e.scalar(t, &names, `SELECT COALESCE(array_agg(name ORDER BY name), '{}') FROM credentials WHERE expiry_warned_at IS NOT NULL`)
	return names
}

func day(n int) string { return time.Now().UTC().AddDate(0, 0, n).Format(time.DateOnly) }

// 023-AC27, 023-AC28, 023-AC29, 023-AC38: a digest starts with the owner's credentials in their warning period or expired, the
// soonest first and the expired ones last, and once accepted counts as a warning for all of them, "+N more" included.
func TestDigestExpiringCredentials(t *testing.T) {
	e := newDigestEnv(t)
	bob := e.user(t, "bob")
	ch := e.tgChannel(t, e.alice)
	e.digestRule(t, e.alice, nil, "", ch)
	for name, days := range map[string]int{"last month": -30, "yesterday": -1, "today": 0, "edge": 14, "b soon": 3, "A soon": 3, "short": 3, "long": 20, "beyond": 15} {
		e.credential(t, e.alice, name, &days, false)
	}
	three := 3
	e.credential(t, e.alice, "unused", &three, true)
	e.credential(t, e.alice, "undated", nil, false)
	e.credential(t, bob, "bob's", &three, false)
	e.sql(t, `UPDATE credentials SET expiry_warn_days = 2 WHERE name = 'short'`)
	e.sql(t, `UPDATE credentials SET expiry_warn_days = 20 WHERE name = 'long'`)
	e.event(t, e.namedWatch(t, "org/app"), "release.published", "v1")
	routeAll(t, e.router())
	d := e.deliverer(t, e.pool)

	e.failing.Store(true)
	e.round(t, d)
	if w := e.warned(t); len(w) != 0 {
		t.Fatalf("a failed digest counts as a warning: %v", w)
	}
	e.failing.Store(false)
	e.round(t, d)
	want := "<b>1 unread event</b>\nCredential today expires today (" + day(0) + ")\nCredential A soon expires in 3 days (" + day(3) + ")\nCredential b soon expires in 3 days (" + day(3) +
		")\n+4 more credentials expiring\n\n<b>org/app</b>\n"
	if got := e.messages(); len(got) != 2 || !strings.HasPrefix(got[1].Text, want) {
		t.Fatalf("%+v\nwant %q", got, want)
	}
	if w := e.warned(t); !slices.Equal(w, []string{"A soon", "b soon", "edge", "last month", "long", "today", "yesterday"}) {
		t.Fatalf("warned: %v", w)
	}

	// The order of all seven, past the three lines a message shows.
	xs, err := expiringOf(context.Background(), e.pool, e.alice)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, x := range xs {
		names = append(names, x.Name)
	}
	if !slices.Equal(names, []string{"today", "A soon", "b soon", "edge", "long", "yesterday", "last month"}) {
		t.Fatalf("order: %v", names)
	}
}

// 023-AC31: no digest goes out for an expiry alone, and an immediate message has no expiry line and warns of nothing.
func TestExpiryLineOnlyInDigests(t *testing.T) {
	e := newDigestEnv(t)
	one := 1
	e.credential(t, e.alice, "gh", &one, false)
	ch := e.tgChannel(t, e.alice)
	rule := e.digestRule(t, e.alice, nil, "", ch)
	w := e.namedWatch(t, "org/app")
	read := e.event(t, w, "release.published", "v1")
	routeAll(t, e.router())
	e.inbox(t, read, "read_at = now()")
	d := e.deliverer(t, e.pool)
	e.round(t, d)
	if got := e.messages(); len(got) != 0 {
		t.Fatalf("an empty digest went out: %+v", got)
	}
	e.sql(t, `UPDATE rules SET delivery = 'immediate', digest_at = NULL, digest_days = NULL, digest_tz = NULL WHERE id = $1`, rule)
	e.event(t, w, "release.published", "v2")
	routeAll(t, e.router())
	e.round(t, d)
	// Two events of one poll: a grouped message, rendered as a digest is.
	at := time.Now().UTC()
	for _, tag := range []string{"v3", "v4"} {
		e.sql(t, `UPDATE events SET observed_at = $2 WHERE id = $1`, e.event(t, w, "release.published", tag), at)
	}
	routeAll(t, e.router())
	e.round(t, d)
	got := e.messages()
	if len(got) != 2 || !strings.Contains(got[1].Text, "2 new events") {
		t.Fatalf("want a single message, then a grouped one: %+v", got)
	}
	for _, m := range got {
		if strings.Contains(m.Text, "expire") {
			t.Errorf("expiry line in %q", m.Text)
		}
	}
	if w := e.warned(t); len(w) != 0 {
		t.Fatalf("warned: %v", w)
	}
}

// 023-AC32: when the credentials cannot be read, the digest goes out without the lines.
func TestDigestWithoutCredentials(t *testing.T) {
	e := newDigestEnv(t)
	e.digestRule(t, e.alice, nil, "", e.tgChannel(t, e.alice))
	ev := e.event(t, e.namedWatch(t, "org/app"), "release.published", "v1")
	routeAll(t, e.router())
	e.sql(t, `ALTER TABLE credentials RENAME COLUMN expires_on TO gone`)
	e.round(t, e.deliverer(t, e.pool))
	if got := e.messages(); len(got) != 1 || !strings.HasPrefix(got[0].Text, "<b>1 unread event</b>\n\n<b>org/app</b>") || e.of(t, ev).status != "sent" {
		t.Fatalf("%+v", got)
	}
}

// 023-AC30, 023-AC38: a push names one credential; it counts once a device took it, and a retry with no device left does not.
func TestDigestExpiryWebPush(t *testing.T) {
	p := newPushEnv(t)
	alice := p.user(t, "alice")
	p.device(t, alice, "ok", false)
	flaky := p.device(t, alice, "flaky", false)
	ch := p.channel(t, alice, true)
	w := p.watch(t, alice)
	p.digestRule(t, alice, &w, "", ch)
	p.event(t, w, "release.published", "v1")
	routeAll(t, p.router())
	d := p.deliverer(t)
	p.makeDue(t)
	p.once(t, d)
	// Every device has it, but the outcome was never stored: the retry sends nothing.
	five := 5
	p.credential(t, alice, "first", &five, false)
	p.sql(t, `UPDATE deliveries SET status = 'pending', sent_at = NULL`)
	p.makeDue(t)
	p.once(t, d)
	if w := p.warned(t); len(w) != 0 || len(p.up.Received()) != 2 {
		t.Fatalf("a push nobody got warned of %v", w)
	}
	// One of two devices takes the next digest.
	p.credential(t, alice, "second", &five, false)
	p.event(t, w, "release.published", "v2")
	routeAll(t, p.router())
	p.failing.Store(true)
	p.makeDue(t)
	p.once(t, d)
	if w := p.warned(t); !slices.Equal(w, []string{"first", "second"}) {
		t.Fatalf("warned: %v (%s failing)", w, flaky)
	}
	got := p.up.Received()
	var m notify.PushMessage
	if err := json.Unmarshal([]byte(got[len(got)-1].Body), &m); err != nil {
		t.Fatal(err)
	}
	if want := "Credential first expires in 5 days (" + day(5) + ")\n+1 more credential expiring\ncli/cli"; m.Body != want {
		t.Fatalf("%q, want %q", m.Body, want)
	}
}

// 023-AC42: a message sent while the secret, the date or the owner changed does not count for the new one.
func TestRecordWarnedChangedMeanwhile(t *testing.T) {
	e := newDigestEnv(t)
	bob := e.user(t, "bob")
	five := 5
	for name, change := range map[string]string{
		"kept":   `UPDATE credentials SET note = 'x', expiry_warn_days = 30, updated_at = now() WHERE id = $1`,
		"nonce":  `UPDATE credentials SET secret_nonce = '\x01' WHERE id = $1`,
		"date":   `UPDATE credentials SET expires_on = expires_on + 1 WHERE id = $1`,
		"undone": `UPDATE credentials SET expires_on = NULL WHERE id = $1`,
		"owner":  `UPDATE credentials SET owner_id = '` + bob + `' WHERE id = $1`,
	} {
		id := e.credential(t, e.alice, name, &five, false)
		xs, err := expiringOf(context.Background(), e.pool, e.alice)
		if err != nil {
			t.Fatal(err)
		}
		xs = slices.DeleteFunc(xs, func(x expiring) bool { return x.id != id })
		e.sql(t, change, id)
		if err := recordWarned(context.Background(), e.pool, xs); err != nil || len(xs) != 1 {
			t.Fatal(err, xs)
		}
	}
	if w := e.warned(t); !slices.Equal(w, []string{"kept"}) {
		t.Fatalf("warned: %v", w)
	}
	// The next digests repeat the line; the mark stays that of the first.
	e.sql(t, `UPDATE credentials SET expiry_warned_at = 'epoch' WHERE name = 'kept'`)
	xs, err := expiringOf(context.Background(), e.pool, e.alice)
	if err != nil {
		t.Fatal(err)
	}
	if err := recordWarned(context.Background(), e.pool, xs); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM credentials WHERE name = 'kept' AND expiry_warned_at = 'epoch'`); n != 1 {
		t.Fatal("a later digest moved the first warning's time")
	}
}

// 023-AC26: days are counted in UTC, in a database session whose own date is another one.
func TestExpiryDaysInUTC(t *testing.T) {
	e := newDigestEnv(t)
	zero := 0
	e.credential(t, e.alice, "gh", &zero, false)
	zone := "Etc/GMT+12" // 12 h behind: yesterday until noon UTC
	if time.Now().UTC().Hour() >= 12 {
		zone = "Pacific/Kiritimati" // 14 h ahead: tomorrow from 10:00 UTC
	}
	cfg := e.pool.Config()
	cfg.ConnConfig.RuntimeParams["timezone"] = zone
	pool := connectConfig(t, cfg)
	var off bool
	if err := pool.QueryRow(context.Background(), `SELECT current_date <> (now() AT TIME ZONE 'UTC')::date`).Scan(&off); err != nil || !off {
		t.Fatalf("the session shares UTC's date: %v", err)
	}
	xs, err := expiringOf(context.Background(), pool, e.alice)
	if err != nil || len(xs) != 1 || xs[0].Days != 0 || xs[0].Date != day(0) {
		t.Fatalf("%+v %v", xs, err)
	}
}

func connectConfig(t *testing.T, cfg *pgxpool.Config) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
