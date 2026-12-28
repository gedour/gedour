package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gedour/gedour/internal/testupstream"
	"github.com/gedour/gedour/pkg/notify/webpush"
)

func digestOf(n int, tag func(i int) string) Digest {
	var dg Digest
	for i := range n {
		w := Watch{ID: fmt.Sprint(i % 3), Name: fmt.Sprintf("org/repo%d", i%3)}
		dg.Deliveries = append(dg.Deliveries, Delivery{ID: int64(i + 1), Watch: w,
			Event: Event{ID: int64(i + 1), Type: "release.published", Payload: map[string]any{"tag": tag(i), "url": fmt.Sprintf("https://x.test/r/%d", i)}}})
	}
	return dg
}

// 012-AC8: past the cap the digest is cut on a whole line and ends with "+N more" and the inbox link; N
// counts exactly the events left out.
func TestDigestCap(t *testing.T) {
	moreRe := regexp.MustCompile(`\+(\d+) more`)
	for _, tt := range []struct {
		name  string
		text  func(Digest, string) string
		limit int
		size  func(string) int
		item  *regexp.Regexp
		link  string
	}{
		{"telegram", TelegramDigest, maxTelegramLen, func(s string) int { return len(s) },
			regexp.MustCompile(`^• <a href="https://x\.test/r/\d+">v\d+-é+ published</a>$`), `<a href="https://g.test/inbox">open the inbox</a>`},
		{"talk", TalkDigest, maxTalkLen, utf8.RuneCountInString,
			regexp.MustCompile(`^- \[v\d+-é+ published\]\(https://x\.test/r/\d+\)$`), `[open the inbox](https://g.test/inbox)`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const n = 400
			// Item lengths sweep the room left at the cut, so the "+N more" line must have been reserved.
			for pad := 200; pad < 260; pad++ {
				text := tt.text(digestOf(n, func(i int) string { return fmt.Sprintf("v%d-%s", i, strings.Repeat("é", pad)) }), "https://g.test/inbox")
				if size := tt.size(text); size > tt.limit {
					t.Fatalf("pad %d: %d over the cap %d", pad, size, tt.limit)
				}
				lines := strings.Split(text, "\n")
				last := lines[len(lines)-1]
				m := moreRe.FindStringSubmatch(last)
				if m == nil || !strings.HasSuffix(last, tt.link) {
					t.Fatalf("pad %d: last line %q", pad, last)
				}
				listed := 0
				for _, l := range lines[1 : len(lines)-1] {
					switch {
					case tt.item.MatchString(l):
						listed++
					case l == "" || strings.Contains(l, "org/repo"):
					default:
						t.Fatalf("pad %d: cut line %q", pad, l)
					}
				}
				if prev := lines[len(lines)-2]; !tt.item.MatchString(prev) {
					t.Fatalf("pad %d: a watch heading without an event before the end: %q", pad, prev)
				}
				if fmt.Sprint(n-listed) != m[1] || listed == 0 {
					t.Fatalf("pad %d: listed %d, %q says %s more", pad, listed, last, m[1])
				}
			}
			short := tt.text(digestOf(3, func(i int) string { return fmt.Sprint("v", i) }), "https://g.test/inbox")
			if strings.Contains(short, "more") {
				t.Errorf("a short digest is cut: %q", short)
			}
		})
	}
	if got := TelegramDigest(digestOf(400, func(i int) string { return strings.Repeat("é", 300) }), ""); !strings.HasSuffix(got, "more in the gedour inbox") {
		t.Errorf("no public URL: %q", got[len(got)-60:])
	}
}

// 012-AC3: events grouped by watch in the order of their oldest event, upstream text escaped, one line each.
func TestDigestFormat(t *testing.T) {
	dg := digestOf(4, func(i int) string { return fmt.Sprintf("v%d<b>\nx", i) })
	want := "<b>4 unread events</b>\n\n<b>org/repo0</b>\n" +
		"• <a href=\"https://x.test/r/0\">v0&lt;b&gt; x published</a>\n• <a href=\"https://x.test/r/3\">v3&lt;b&gt; x published</a>\n\n" +
		"<b>org/repo1</b>\n• <a href=\"https://x.test/r/1\">v1&lt;b&gt; x published</a>\n\n" +
		"<b>org/repo2</b>\n• <a href=\"https://x.test/r/2\">v2&lt;b&gt; x published</a>"
	if got := TelegramDigest(dg, ""); got != want {
		t.Errorf("telegram:\n%s\nwant:\n%s", got, want)
	}
	if got := TalkDigest(dg, ""); !strings.HasPrefix(got, "**4 unread events**\n\n**org/repo0**\n- [v0\\<b\\> x published](https://x.test/r/0)\n") {
		t.Errorf("talk: %q", got)
	}
	m := MailDigest(dg, "https://g.test/inbox")
	if m.Title != "gedour: 4 unread events" || !strings.HasPrefix(m.Detail, "org/repo0\r\n- v0<b> x published: https://x.test/r/0\r\n") ||
		!strings.HasSuffix(m.Detail, "\r\n\r\nInbox: https://g.test/inbox") {
		t.Errorf("mail: %+v", m)
	}
	raw, err := BuildMail(from, []string{"a@x.test"}, m, time.Now())
	if err != nil || !strings.Contains(string(raw), "<br>") {
		t.Errorf("mail html: %v", err)
	}
	if s := sampleDigest(time.Now()); len(s.Deliveries) != 2 || !strings.Contains(TelegramDigest(s, ""), "2 unread events") {
		t.Errorf("sample: %q", TelegramDigest(s, ""))
	}
}

// 012-AC12: the Web Push digest is the count, the watch names in order and the inbox, within one record.
func TestPushDigestPayload(t *testing.T) {
	var m PushMessage
	if err := json.Unmarshal(PushDigestPayload(digestOf(5, func(i int) string { return fmt.Sprint(i) }), "c1", true, ""), &m); err != nil {
		t.Fatal(err)
	}
	if m != (PushMessage{Title: "5 unread events", Body: "org/repo0, org/repo1, org/repo2", URL: "/inbox", Tag: "gedour-digest-c1", Silent: true}) {
		t.Errorf("%+v", m)
	}
	var many Digest
	for i := range 500 {
		many.Deliveries = append(many.Deliveries, Delivery{Watch: Watch{ID: fmt.Sprint(i), Name: strings.Repeat("w", 50)}, Event: Event{Type: "tag.created"}})
	}
	if b := PushDigestPayload(many, "c1", false, ""); len(b) > webpush.MaxPayload || !json.Valid(b) {
		t.Errorf("%d bytes", len(b))
	}
}

// 012-AC8: the mail digest is cut at maxMailEvents events, and at maxMailBytes, ending with "+N more".
func TestMailDigestCap(t *testing.T) {
	short := func(i int) string { return fmt.Sprint("v", i) }
	m := MailDigest(digestOf(maxMailEvents+5, short), "https://g.test/inbox")
	if n := strings.Count(m.Detail, "\r\n- "); n != maxMailEvents || !strings.Contains(m.Detail, "\r\n+5 more: https://g.test/inbox") {
		t.Errorf("%d event lines, tail %q", n, m.Detail[len(m.Detail)-80:])
	}
	if m.Title != fmt.Sprintf("gedour: %d unread events", maxMailEvents+5) {
		t.Errorf("subject %q", m.Title)
	}
	big := MailDigest(digestOf(600, func(i int) string { return fmt.Sprintf("v%d-%s", i, strings.Repeat("x", 1000)) }), "")
	if len(big.Detail) > maxMailBytes || !strings.Contains(big.Detail, "more in the gedour inbox") {
		t.Errorf("%d bytes, over %d or not cut", len(big.Detail), maxMailBytes)
	}
	if all := MailDigest(digestOf(maxMailEvents, short), ""); strings.Contains(all.Detail, "more") {
		t.Error("a digest at the cap is cut")
	}
}

// 012-AC3, 012-AC11: SendDigest sends one Talk message and one mail; a type without a digest form is a permanent refusal.
func TestSendDigest(t *testing.T) {
	up := testupstream.New()
	srv := httptest.NewServer(up)
	defer srv.Close()
	s := newSender(t, "127.0.0.0/8")
	ch := talkChannel(srv.URL, "abcd", true)
	ch.Secret = testupstream.TalkSecret
	dg := sampleDigest(time.Now())
	if err := s.SendDigest(context.Background(), ch, dg); err != nil {
		t.Fatal(err)
	}
	if got := up.Received(); len(got) != 1 || got[0].Endpoint != "talk-abcd" || !strings.Contains(got[0].Body, "2 unread events") || !strings.Contains(got[0].Body, `"silent":true`) {
		t.Fatalf("talk received %+v", got)
	}
	sink := newSink(t, nil, false, false)
	s.Mailer = &Mailer{Addr: sink.ln.Addr().String(), From: from, TLS: TLSNone}
	if err := s.SendDigest(context.Background(), Channel{Type: TypeEmail, Config: []byte(`{"to":["a@x.test"]}`)}, dg); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	data := sink.data
	sink.mu.Unlock()
	if !strings.Contains(data, "Subject: gedour: 2 unread events") {
		t.Errorf("mail: %s", data)
	}
	s.Mailer = nil
	if err := s.SendDigest(context.Background(), Channel{Type: TypeEmail, Config: []byte(`{"to":["a@x.test"]}`)}, dg); err == nil {
		t.Error("mail without SMTP sent")
	}
	if err := s.SendDigest(context.Background(), webhookChannel("https://x.test"), dg); !errors.Is(err, ErrPermanent) {
		t.Errorf("webhook digest: %v, want permanent", err)
	}
	for _, typ := range []string{TypeTelegram, TypeNextcloudTalk, TypeEmail} {
		if err := s.SendDigest(context.Background(), Channel{Type: typ, Config: []byte("[")}, dg); err == nil {
			t.Errorf("%s: bad config sent", typ)
		}
	}
}

// sampleDigest is two events, no real watch behind them.
func sampleDigest(now time.Time) Digest {
	w := Watch{Name: "gedour (sample)"}
	return Digest{Deliveries: []Delivery{
		{Event: Event{Type: "release.published", ObservedAt: now, Payload: map[string]any{"tag": "v1.0.0"}}, Watch: w},
		{Event: Event{Type: "pr.opened", ObservedAt: now, Payload: map[string]any{"number": 1.0, "author": "gedour"}}, Watch: w},
	}}
}

// 017-AC2, 017-AC11: a poll's events read "N new events" on every type (email subject, Web Push title, tagged
// per poll), keep the digest cap and "+N more"; a digest still reads "unread".
func TestGroupPollDigest(t *testing.T) {
	dg := digestOf(2, func(i int) string { return fmt.Sprint("v", i) })
	dg.ID, dg.Poll = 7, true
	if got := TelegramDigest(dg, ""); !strings.HasPrefix(got, "<b>2 new events</b>") {
		t.Errorf("telegram %q", got)
	}
	if got := TalkDigest(dg, ""); !strings.HasPrefix(got, "**2 new events**") {
		t.Errorf("talk %q", got)
	}
	if m := MailDigest(dg, ""); m.Title != "gedour: 2 new events" {
		t.Errorf("mail subject %q", m.Title)
	}
	var m PushMessage
	if err := json.Unmarshal(PushDigestPayload(dg, "ch", false, ""), &m); err != nil {
		t.Fatal(err)
	}
	if m.Title != "2 new events" || m.URL != "/inbox" || m.Tag != "gedour-poll-7" {
		t.Errorf("push %+v", m)
	}
	dg.Poll = false
	if got := TelegramDigest(dg, ""); !strings.HasPrefix(got, "<b>2 unread events</b>") {
		t.Errorf("digest %q", got)
	}

	big := digestOf(400, func(i int) string { return fmt.Sprintf("v%d-%s", i, strings.Repeat("x", 200)) })
	big.Poll = true
	for name, text := range map[string]string{"telegram": TelegramDigest(big, "https://g.test/inbox"), "talk": TalkDigest(big, "https://g.test/inbox")} {
		lines := strings.Split(text, "\n")
		if !strings.HasPrefix(lines[0], "**400 new events**") && !strings.HasPrefix(lines[0], "<b>400 new events</b>") {
			t.Errorf("%s header %q", name, lines[0])
		}
		if last := lines[len(lines)-1]; !strings.HasPrefix(last, "+") || !strings.Contains(last, "more") || !strings.Contains(last, "https://g.test/inbox") {
			t.Errorf("%s last line %q", name, last)
		}
	}
}

// 017-AC2: SendDigest mails one poll with the "new events" subject.
func TestGroupPollMail(t *testing.T) {
	s := newSender(t, "127.0.0.0/8")
	sink := newSink(t, nil, false, false)
	s.Mailer = &Mailer{Addr: sink.ln.Addr().String(), From: from, TLS: TLSNone}
	dg := sampleDigest(time.Now())
	dg.Poll = true
	if err := s.SendDigest(context.Background(), Channel{Type: TypeEmail, Config: []byte(`{"to":["a@x.test"]}`)}, dg); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	data := sink.data
	sink.mu.Unlock()
	if !strings.Contains(data, "Subject: gedour: 2 new events") {
		t.Errorf("mail: %s", data)
	}
}

// 024-AC14, 024-AC16: FoldableItem accepts positive int/int64/float64 numbers on pr/mr/issue/discussion and
// rejects zero, negative, non-integer, string, wrong field, and non-item event types.
func TestFoldableItem(t *testing.T) {
	for _, tt := range []struct {
		name     string
		typ      string
		payload  map[string]any
		wantKind string
		wantNum  int64
		wantOK   bool
	}{
		{"pr float64", "pr.opened", map[string]any{"number": 42.0}, "pr", 42, true},
		{"pr int", "pr.state_changed", map[string]any{"number": 7}, "pr", 7, true},
		{"pr int64", "pr.commented", map[string]any{"number": int64(99)}, "pr", 99, true},
		{"mr iid", "mr.opened", map[string]any{"iid": 12.0}, "mr", 12, true},
		{"issue number", "issue.labels_changed", map[string]any{"number": 3.0}, "issue", 3, true},
		{"discussion number", "discussion.answer_changed", map[string]any{"number": 5.0}, "discussion", 5, true},
		{"mr with number only", "mr.opened", map[string]any{"number": 12.0}, "", 0, false},
		{"pr with iid only", "pr.opened", map[string]any{"iid": 12.0}, "", 0, false},
		{"zero", "pr.opened", map[string]any{"number": 0.0}, "", 0, false},
		{"negative int", "pr.opened", map[string]any{"number": -1}, "", 0, false},
		{"negative int64", "pr.opened", map[string]any{"number": int64(-1)}, "", 0, false},
		{"fractional float", "pr.opened", map[string]any{"number": 1.5}, "", 0, false},
		{"nan", "pr.opened", map[string]any{"number": math.NaN()}, "", 0, false},
		{"inf", "pr.opened", map[string]any{"number": math.Inf(1)}, "", 0, false},
		{"overflow float", "pr.opened", map[string]any{"number": float64(1 << 63)}, "", 0, false},
		{"string number", "pr.opened", map[string]any{"number": "42"}, "", 0, false},
		{"nil payload", "pr.opened", nil, "", 0, false},
		{"release", "release.published", map[string]any{"tag": "v1", "number": 1.0}, "", 0, false},
		{"advisory", "advisory.published", map[string]any{"ghsa_id": "GHSA-1", "number": 1.0}, "", 0, false},
		{"tag", "tag.created", map[string]any{"tag": "v1", "number": 1.0}, "", 0, false},
		{"schedule", "schedule.stale", map[string]any{"number": 1.0}, "", 0, false},
		{"test event", TestEventType, map[string]any{"number": 1.0}, "", 0, false},
		{"missing dot", "pr", map[string]any{"number": 1.0}, "", 0, false},
		{"empty suffix", "pr.", map[string]any{"number": 1.0}, "", 0, false},
	} {
		k, n, ok := FoldableItem(tt.typ, tt.payload)
		if k != tt.wantKind || n != tt.wantNum || ok != tt.wantOK {
			t.Errorf("%s: got (%q, %d, %v), want (%q, %d, %v)", tt.name, k, n, ok, tt.wantKind, tt.wantNum, tt.wantOK)
		}
	}
}

// 024-AC14: 2+ events for the same (watch, item_kind, number) fold into one bullet at the item's oldest
// event position across Telegram, Nextcloud Talk, email, digests and grouped polls, linking to the lead URL.
func TestDigestFoldingChannelsAndOrder(t *testing.T) {
	w := Watch{ID: "w1", Name: "org/repo"}
	wGL := Watch{ID: "w2", Name: "grp/proj"}
	dg := Digest{Deliveries: []Delivery{
		{ID: 1, Watch: w, Event: Event{ID: 1, Type: "pr.opened", Payload: map[string]any{"number": 42.0, "author": "alice", "url": "https://x.test/pr/42"}}},
		{ID: 2, Watch: w, Event: Event{ID: 2, Type: "release.published", Payload: map[string]any{"tag": "v1.0.0", "url": "https://x.test/r/v1"}}},
		{ID: 3, Watch: w, Event: Event{ID: 3, Type: "pr.state_changed", Payload: map[string]any{"number": 42.0, "from": "open", "to": "merged", "url": "https://x.test/pr/42#merged"}}},
		{ID: 4, Watch: wGL, Event: Event{ID: 4, Type: "mr.opened", Payload: map[string]any{"iid": 12.0, "author": "bob", "url": "https://gl.test/mr/12"}}},
		{ID: 5, Watch: wGL, Event: Event{ID: 5, Type: "mr.approval_changed", Payload: map[string]any{"iid": 12.0, "to": map[string]any{"approved": true, "count": 1.0}, "url": "https://gl.test/mr/12"}}},
		{ID: 6, Watch: wGL, Event: Event{ID: 6, Type: "mr.state_changed", Payload: map[string]any{"iid": 12.0, "from": "opened", "to": "merged", "url": "https://gl.test/mr/12#merged"}}},
	}}
	for _, poll := range []bool{false, true} {
		dg.Poll = poll
		count := "6 unread events"
		if poll {
			count = "6 new events"
		}
		wantTG := "<b>" + count + "</b>\n\n<b>org/repo</b>\n" +
			"• <a href=\"https://x.test/pr/42#merged\">PR #42 opened by alice, merged</a>\n" +
			"• <a href=\"https://x.test/r/v1\">v1.0.0 published</a>\n\n" +
			"<b>grp/proj</b>\n" +
			"• <a href=\"https://gl.test/mr/12#merged\">MR !12 opened by bob, approved (1 approval), merged</a>"
		if got := TelegramDigest(dg, ""); got != wantTG {
			t.Errorf("telegram poll=%v:\n%s\nwant:\n%s", poll, got, wantTG)
		}
		wantTalk := "**" + count + "**\n\n**org/repo**\n" +
			"- [PR #42 opened by alice, merged](https://x.test/pr/42#merged)\n" +
			"- [v1.0.0 published](https://x.test/r/v1)\n\n" +
			"**grp/proj**\n" +
			"- [MR !12 opened by bob, approved (1 approval), merged](https://gl.test/mr/12#merged)"
		if got := TalkDigest(dg, ""); got != wantTalk {
			t.Errorf("talk poll=%v:\n%s\nwant:\n%s", poll, got, wantTalk)
		}
		m := MailDigest(dg, "")
		wantMail := "org/repo\r\n" +
			"- PR #42 opened by alice, merged: https://x.test/pr/42#merged\r\n" +
			"- v1.0.0 published: https://x.test/r/v1\r\n" +
			"grp/proj\r\n" +
			"- MR !12 opened by bob, approved (1 approval), merged: https://gl.test/mr/12#merged"
		if m.Title != "gedour: "+count || m.Detail != wantMail {
			t.Errorf("mail poll=%v:\ntitle=%q\ndetail=%q\nwant=%q", poll, m.Title, m.Detail, wantMail)
		}
	}
}

// 024-AC15: folded bullets keep the latest occurrence per facet in chronological order of latest occurrence,
// parenthesize labels, collapse 2+ comments to "N comments", and collapse 2+ reacted events to the sum of payload.added.
func TestDigestFoldingClauses(t *testing.T) {
	w := Watch{ID: "w1", Name: "o/r"}
	del := func(typ string, p map[string]any) Delivery {
		return Delivery{Watch: w, Event: Event{Type: typ, Payload: p}}
	}
	for _, tt := range []struct {
		name string
		ds   []Delivery
		want string
	}{
		{
			name: "pr facet dedup and latest-occurrence order",
			ds: []Delivery{
				del("pr.opened", map[string]any{"number": 7.0, "author": "alice"}),
				del("pr.ci_changed", map[string]any{"number": 7.0, "to": "failure"}),
				del("pr.commented", map[string]any{"number": 7.0, "author": "bob"}),
				del("pr.draft_changed", map[string]any{"number": 7.0, "to": true}),
				del("pr.draft_changed", map[string]any{"number": 7.0, "to": false}),
				del("pr.review_changed", map[string]any{"number": 7.0, "to": "changes_requested"}),
				del("pr.review_changed", map[string]any{"number": 7.0, "to": "approved"}),
				del("pr.ci_changed", map[string]any{"number": 7.0, "to": "success"}),
			},
			want: "PR #7 opened by alice, commented by bob, marked ready for review, review: approved, CI passing",
		},
		{
			name: "pr draft true and raw review/ci plus 2 comments and 2 reactions",
			ds: []Delivery{
				del("pr.draft_changed", map[string]any{"number": 8.0, "to": true}),
				del("pr.review_changed", map[string]any{"number": 8.0, "to": "custom_state"}),
				del("pr.ci_changed", map[string]any{"number": 8.0, "to": "custom_ci"}),
				del("pr.commented", map[string]any{"number": 8.0, "author": "alice"}),
				del("pr.reacted", map[string]any{"number": 8.0, "added": map[string]any{"+1": 1.0, "heart": 2.0}}),
				del("pr.commented", map[string]any{"number": 8.0, "author": "bob"}),
				del("pr.reacted", map[string]any{"number": 8.0, "added": map[string]any{"rocket": 1.0, "eyes": 0.0}}),
				del("pr.state_changed", map[string]any{"number": 8.0, "from": "closed", "to": "open"}),
			},
			want: "PR #8 converted to draft, review: custom_state, CI custom_ci, 2 comments, 4 reactions, reopened",
		},
		{
			name: "mr approval, pipeline, draft and state transitions",
			ds: []Delivery{
				del("mr.opened", map[string]any{"iid": 15.0, "author": "carol"}),
				del("mr.draft_changed", map[string]any{"iid": 15.0, "to": true}),
				del("mr.approval_changed", map[string]any{"iid": 15.0, "to": map[string]any{"approved": false, "count": 0.0}}),
				del("mr.pipeline_changed", map[string]any{"iid": 15.0, "to": "running"}),
				del("mr.pipeline_changed", map[string]any{"iid": 15.0, "to": "success"}),
				del("mr.state_changed", map[string]any{"iid": 15.0, "from": "opened", "to": "locked"}),
			},
			want: "MR !15 opened by carol, converted to draft, not approved (0 approvals), pipeline success, locked",
		},
		{
			name: "issue labels non-empty, 1 reaction, closed with reason",
			ds: []Delivery{
				del("issue.opened", map[string]any{"number": 12.0, "author": "alice"}),
				del("issue.labels_changed", map[string]any{"number": 12.0, "to": []any{"bug"}}),
				del("issue.labels_changed", map[string]any{"number": 12.0, "to": []any{"bug", "triage"}}),
				del("issue.reacted", map[string]any{"number": 12.0, "target": "item", "added": map[string]any{"heart": 2.0, "rocket": 1.0}}),
				del("issue.state_changed", map[string]any{"number": 12.0, "from": "open", "to": "closed", "state_reason": "not_planned"}),
			},
			want: "Issue #12 opened by alice, labels (bug, triage), +2 ❤️ +1 🚀, closed (not planned)",
		},
		{
			name: "issue labels empty and closed without reason, 2 reactions summing to 1",
			ds: []Delivery{
				del("issue.labels_changed", map[string]any{"number": 13.0, "to": []any{}}),
				del("issue.reacted", map[string]any{"number": 13.0, "added": map[string]any{}}),
				del("issue.reacted", map[string]any{"number": 13.0, "added": map[string]any{"+1": 1.0}}),
				del("issue.state_changed", map[string]any{"number": 13.0, "from": "open", "to": "closed", "state_reason": ""}),
			},
			want: "Issue #13 labels (none), 1 reaction, closed",
		},
		{
			name: "discussion reply, answer chosen then removed, state reopened",
			ds: []Delivery{
				del("discussion.opened", map[string]any{"number": 9.0, "author": "alice"}),
				del("discussion.commented", map[string]any{"number": 9.0, "author": "bob", "reply_to": "https://x.test/c/1"}),
				del("discussion.answer_changed", map[string]any{"number": 9.0, "to": "https://x.test/c/1"}),
				del("discussion.answer_changed", map[string]any{"number": 9.0, "to": ""}),
				del("discussion.state_changed", map[string]any{"number": 9.0, "from": "closed", "to": "open"}),
			},
			want: "Discussion #9 opened by alice, reply by bob, answer removed, reopened",
		},
		{
			name: "discussion answer chosen and 2 comments",
			ds: []Delivery{
				del("discussion.commented", map[string]any{"number": 10.0, "author": "alice"}),
				del("discussion.commented", map[string]any{"number": 10.0, "author": "bob", "reply_to": "https://x.test/c/1"}),
				del("discussion.answer_changed", map[string]any{"number": 10.0, "to": "https://x.test/c/1"}),
				del("discussion.state_changed", map[string]any{"number": 10.0, "from": "open", "to": "closed", "state_reason": "resolved"}),
			},
			want: "Discussion #10 2 comments, answer chosen, closed (resolved)",
		},
		{
			name: "unknown future event type does not panic or drop clause",
			ds: []Delivery{
				del("pr.opened", map[string]any{"number": 21.0, "author": "alice"}),
				del("pr.future_event", map[string]any{"number": 21.0}),
			},
			want: "PR #21 opened by alice, pr.future_event",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gs := groups(tt.ds, nil)
			if len(gs) != 1 || len(gs[0].items) != 1 {
				t.Fatalf("groups: %+v", gs)
			}
			if got := gs[0].items[0].msg.Summary; got != tt.want {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
			if gs[0].items[0].count != len(tt.ds) {
				t.Errorf("count %d, want %d", gs[0].items[0].count, len(tt.ds))
			}
		})
	}
}

// 024-AC16: distinct items on the same watch, same number across watches, single-event items, and
// non-numbered events never fold and remain byte-identical to today.
func TestDigestNonFolding(t *testing.T) {
	w1 := Watch{ID: "w1", Name: "org/one"}
	w2 := Watch{ID: "w2", Name: "org/two"}
	ds := []Delivery{
		{ID: 1, Watch: w1, Event: Event{ID: 1, Type: "pr.opened", Payload: map[string]any{"number": 42.0, "author": "alice", "url": "https://x.test/1"}}},
		{ID: 2, Watch: w1, Event: Event{ID: 2, Type: "pr.opened", Payload: map[string]any{"number": 43.0, "author": "bob", "url": "https://x.test/2"}}},
		{ID: 3, Watch: w1, Event: Event{ID: 3, Type: "issue.labels_changed", Payload: map[string]any{"number": 42.0, "to": []any{"bug", "triage"}}}},
		{ID: 4, Watch: w1, Event: Event{ID: 4, Type: "issue.reacted", Payload: map[string]any{"number": 99.0, "added": map[string]any{"heart": 2.0}}}},
		{ID: 5, Watch: w1, Event: Event{ID: 5, Type: "discussion.answer_changed", Payload: map[string]any{"number": 5.0, "to": "https://x.test/a"}}},
		{ID: 6, Watch: w1, Event: Event{ID: 6, Type: "release.published", Payload: map[string]any{"tag": "v1.0.0"}}},
		{ID: 7, Watch: w1, Event: Event{ID: 7, Type: "release.published", Payload: map[string]any{"tag": "v1.0.0"}}},
		{ID: 8, Watch: w1, Event: Event{ID: 8, Type: "advisory.published", Payload: map[string]any{"ghsa_id": "GHSA-1"}}},
		{ID: 9, Watch: w1, Event: Event{ID: 9, Type: "advisory.published", Payload: map[string]any{"ghsa_id": "GHSA-1"}}},
		{ID: 10, Watch: w1, Event: Event{ID: 10, Type: "tag.created", Payload: map[string]any{"tag": "1.0"}}},
		{ID: 11, Watch: w1, Event: Event{ID: 11, Type: "tag.created", Payload: map[string]any{"tag": "1.0"}}},
		{ID: 12, Watch: w1, Event: Event{ID: 12, Type: "schedule.stale", Payload: map[string]any{"path": "ci.yml", "missed": 2.0}}},
		{ID: 13, Watch: w1, Event: Event{ID: 13, Type: "schedule.stale", Payload: map[string]any{"path": "ci.yml", "missed": 3.0}}},
		{ID: 14, Watch: w2, Event: Event{ID: 14, Type: "pr.opened", Payload: map[string]any{"number": 42.0, "author": "carol", "url": "https://x.test/14"}}},
	}
	gs := groups(ds, nil)
	if len(gs) != 2 || len(gs[0].items) != 13 || len(gs[1].items) != 1 {
		t.Fatalf("unexpected folding: %d groups (%d, %d items)", len(gs), len(gs[0].items), len(gs[1].items))
	}
	for i, d := range ds[:13] {
		want := oneLine(Format(d).Summary)
		if got := gs[0].items[i].msg.Summary; got != want {
			t.Errorf("item %d (%s): %q, want %q", i, d.Event.Type, got, want)
		}
	}
	if got := gs[1].items[0].msg.Summary; got != "PR #42 opened by carol" {
		t.Errorf("second watch PR #42: %q", got)
	}
}

// 024-AC17: under byte/char caps and MailDigest's maxMailEvents bullet cap, folded digests stop at maxItems
// bullets without overshooting, count exact omitted underlying deliveries in "+N more", never emit "+0 more",
// and report total underlying deliveries in the header.
func TestDigestFoldingCaps(t *testing.T) {
	foldedDigest := func(items, perItem int, pad string) Digest {
		var dg Digest
		id := int64(1)
		w := Watch{ID: "w1", Name: "org/repo"}
		for n := 1; n <= items; n++ {
			dg.Deliveries = append(dg.Deliveries, Delivery{ID: id, Watch: w, Event: Event{
				ID: id, Type: "pr.opened", Payload: map[string]any{"number": float64(n), "author": "alice" + pad, "url": fmt.Sprintf("https://x.test/pr/%d", n)},
			}})
			id++
			for k := 1; k < perItem; k++ {
				dg.Deliveries = append(dg.Deliveries, Delivery{ID: id, Watch: w, Event: Event{
					ID: id, Type: "pr.commented", Payload: map[string]any{"number": float64(n), "author": "bob", "url": fmt.Sprintf("https://x.test/pr/%d#c%d", n, k)},
				}})
				id++
			}
		}
		return dg
	}

	// MailDigest: 1500 deliveries folded into 750 bullets (< maxMailEvents) -> uncut, no "+N more".
	fit := MailDigest(foldedDigest(750, 2, ""), "https://g.test/inbox")
	if fit.Title != "gedour: 1500 unread events" || strings.Count(fit.Detail, "\r\n- ") != 750 || strings.Contains(fit.Detail, "more") {
		t.Errorf("750 folded bullets: title=%q bullets=%d tail=%q", fit.Title, strings.Count(fit.Detail, "\r\n- "), fit.Detail[max(0, len(fit.Detail)-80):])
	}

	// MailDigest: 2000 deliveries folded into exactly 1000 bullets -> uncut, never "+0 more".
	exact := MailDigest(foldedDigest(maxMailEvents, 2, ""), "https://g.test/inbox")
	if exact.Title != fmt.Sprintf("gedour: %d unread events", maxMailEvents*2) ||
		strings.Count(exact.Detail, "\r\n- ") != maxMailEvents || strings.Contains(exact.Detail, "more") {
		t.Errorf("exact 1000 folded bullets: title=%q bullets=%d tail=%q", exact.Title, strings.Count(exact.Detail, "\r\n- "), exact.Detail[max(0, len(exact.Detail)-80):])
	}

	// MailDigest: 1005 folded bullets of 2 deliveries each (2010 total) -> 1000 bullets, "+10 more".
	over := MailDigest(foldedDigest(maxMailEvents+5, 2, ""), "https://g.test/inbox")
	if over.Title != fmt.Sprintf("gedour: %d unread events", (maxMailEvents+5)*2) {
		t.Errorf("over subject: %q", over.Title)
	}
	if n := strings.Count(over.Detail, "\r\n- "); n != maxMailEvents {
		t.Errorf("over bullets: %d, want %d", n, maxMailEvents)
	}
	if !strings.Contains(over.Detail, "\r\n+10 more: https://g.test/inbox") {
		t.Errorf("over tail: %q", over.Detail[max(0, len(over.Detail)-100):])
	}

	// Telegram & Talk byte/char caps with 3-delivery folded bullets: "+N more" counts exact omitted deliveries.
	moreRe := regexp.MustCompile(`\+(\d+) more`)
	for _, tt := range []struct {
		name  string
		text  func(Digest, string) string
		limit int
		size  func(string) int
		pref  string
		items int
		pad   string
	}{
		{"telegram", TelegramDigest, maxTelegramLen, func(s string) int { return len(s) }, "• ", 80, strings.Repeat("a", 80)},
		{"talk", TalkDigest, maxTalkLen, utf8.RuneCountInString, "- ", 200, strings.Repeat("é", 150)},
	} {
		dg := foldedDigest(tt.items, 3, tt.pad)
		got := tt.text(dg, "https://g.test/inbox")
		if sz := tt.size(got); sz > tt.limit {
			t.Fatalf("%s: %d over limit %d", tt.name, sz, tt.limit)
		}
		lines := strings.Split(got, "\n")
		if !strings.Contains(lines[0], fmt.Sprintf("%d unread events", tt.items*3)) {
			t.Errorf("%s header: %q", tt.name, lines[0])
		}
		bullets := 0
		for _, l := range lines {
			if strings.HasPrefix(l, tt.pref) {
				bullets++
			}
		}
		m := moreRe.FindStringSubmatch(lines[len(lines)-1])
		if m == nil || bullets == 0 || bullets >= tt.items {
			t.Fatalf("%s: bullets=%d last=%q", tt.name, bullets, lines[len(lines)-1])
		}
		wantOmitted := fmt.Sprint((tt.items - bullets) * 3)
		if m[1] != wantOmitted {
			t.Errorf("%s: +%s more, want +%s more (bullets=%d of %d, 3 deliveries each)", tt.name, m[1], wantOmitted, bullets, tt.items)
		}
	}
}
