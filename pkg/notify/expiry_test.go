package notify

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// 023-AC27, 023-AC29: the wording by day, singular included; the name on one line and cut to 60 characters.
func TestExpiryLines(t *testing.T) {
	for _, tt := range []struct {
		x    Expiry
		want string
	}{
		{Expiry{"gh", "2027-01-05", 5}, "Credential gh expires in 5 days (2027-01-05)"},
		{Expiry{"gh", "2027-01-05", 1}, "Credential gh expires in 1 day (2027-01-05)"},
		{Expiry{"gh", "2027-01-05", 0}, "Credential gh expires today (2027-01-05)"},
		{Expiry{"gh", "2027-01-05", -1}, "Credential gh expired on 2027-01-05"},
		{Expiry{"a\nb", "2027-01-05", 2}, "Credential a b expires in 2 days (2027-01-05)"},
		{Expiry{strings.Repeat("é", 60), "2027-01-05", 2}, "Credential " + strings.Repeat("é", 60) + " expires in 2 days (2027-01-05)"},
		{Expiry{strings.Repeat("é", 61), "2027-01-05", 2}, "Credential " + strings.Repeat("é", 59) + "… expires in 2 days (2027-01-05)"},
	} {
		if got := tt.x.line(); got != tt.want {
			t.Errorf("%q, want %q", got, tt.want)
		}
	}
	xs := expiries(5)
	for n, last := range map[int]string{0: "", 1: "Credential c0", 3: "Credential c2", 4: "+1 more credential expiring", 5: "+2 more credentials expiring"} {
		got := expiryLines(xs[:n], maxExpiryLines)
		if len(got) != min(n, 4) || n > 0 && !strings.HasPrefix(got[len(got)-1], last) {
			t.Errorf("%d: %q", n, got)
		}
	}
}

func expiries(n int) []Expiry {
	var xs []Expiry
	for i := range n {
		xs = append(xs, Expiry{Name: fmt.Sprintf("c%d", i), Date: "2027-01-05", Days: i + 1})
	}
	return xs
}

func expiryDigest(events int, xs ...Expiry) Digest {
	dg := Digest{Expiring: xs}
	for i := range events {
		d := ev("release.published", map[string]any{"tag": fmt.Sprintf("v%d", i)})
		d.Watch = Watch{ID: "w", Name: "org/app"}
		dg.Deliveries = append(dg.Deliveries, d)
	}
	return dg
}

// 023-AC27, 023-AC29, 023-AC30: the lines stand under the header, escaped for the channel, and a digest without any reads as before.
func TestDigestExpiryLines(t *testing.T) {
	x := Expiry{Name: "a<b>_*", Date: "2027-01-05", Days: 5}
	dg, plain := expiryDigest(1, x), expiryDigest(1)
	for name, tt := range map[string]struct{ got, want, bare string }{
		"telegram": {TelegramDigest(dg, ""), "<b>1 unread event</b>\nCredential a&lt;b&gt;_* expires in 5 days (2027-01-05)\n\n<b>org/app</b>", TelegramDigest(plain, "")},
		"talk":     {TalkDigest(dg, ""), "**1 unread event**\nCredential " + talkEscaper.Replace(x.Name) + " expires in 5 days", TalkDigest(plain, "")},
		"mail":     {MailDigest(dg, "").Detail, "Credential a<b>_* expires in 5 days (2027-01-05)\r\n\r\norg/app\r\n- ", MailDigest(plain, "").Detail},
	} {
		if !strings.HasPrefix(tt.got, tt.want) {
			t.Errorf("%s: %q", name, tt.got)
		}
		if strings.Contains(tt.bare, "redential") {
			t.Errorf("%s without any: %q", name, tt.bare)
		}
	}
	if s := MailDigest(dg, "").Title; s != "gedour: 1 unread event" {
		t.Errorf("subject %q", s)
	}
}

// 023-AC30: a cut digest keeps every expiry line and stays under the cap, even when no event fits.
func TestDigestExpiryCut(t *testing.T) {
	long := Expiry{Name: strings.Repeat("\"", 100), Date: "2027-01-05", Days: 5}
	dg := expiryDigest(400, long, long, long, long)
	msg := TelegramDigest(dg, "https://gedour.test/inbox")
	if len(msg) > maxTelegramLen || strings.Count(msg, "Credential ") != 3 || !strings.Contains(msg, "+1 more credential expiring\n") || !strings.Contains(msg, "more: <a") || !strings.Contains(msg, "v0") {
		t.Errorf("%d bytes: %q", len(msg), msg)
	}
	st := digestStyle{header: func(s string) string { return s }, group: func(w string) string { return w }, notice: func(l string) string { return l },
		item: func(m Message) string { return m.Summary }, more: func(n int) string { return fmt.Sprintf("+%d more", n) }, sep: "\n", limit: 70, size: utf8.RuneCountInString}
	if got, want := st.render(expiryDigest(2, Expiry{"gh", "2027-01-05", 5})), "2 unread events\nCredential gh expires in 5 days (2027-01-05)\n+2 more"; got != want {
		t.Errorf("no event fits: %q", got)
	}
}

// 023-AC30: a push names one credential, counts the others, then lists the watches.
func TestPushDigestExpiry(t *testing.T) {
	body := func(dg Digest) string {
		var m PushMessage
		if err := json.Unmarshal(PushDigestPayload(dg, "ch", false, ""), &m); err != nil {
			t.Fatal(err)
		}
		return m.Body
	}
	for n, want := range map[int]string{
		0: "org/app",
		1: "Credential c0 expires in 1 day (2027-01-05)\norg/app",
		3: "Credential c0 expires in 1 day (2027-01-05)\n+2 more credentials expiring\norg/app",
	} {
		if got := body(expiryDigest(2, expiries(n)...)); got != want {
			t.Errorf("%d: %q", n, got)
		}
	}
}
