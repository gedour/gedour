package notify

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Digest is one scheduled message listing several deliveries of a channel, oldest first.
type Digest struct {
	// ID is the lead delivery, Talk's reference; 0 for a test.
	ID         int64
	Deliveries []Delivery
	// Poll marks the events of one poll sent at once (017): counted as new, not unread.
	Poll bool
	// Link ends a Telegram or Talk message with one inbox link (017 gedour_link); a cut one's "+N more" is that link.
	Link bool
	// Expiring are the owner's credentials to warn of, most pressing first (023).
	Expiring []Expiry
	// upstream rewrites each event's upstream URL (021 read_on_open), set by SendDigest; nil: as is.
	upstream func(Delivery, string) string
}

// Expiry is a credential close to its expiry date, or past it.
type Expiry struct {
	Name string
	// Date is YYYY-MM-DD; Days counts from today to it, in UTC.
	Date string
	Days int
}

const (
	maxExpiryLines = 3
	maxExpiryName  = 60
)

func (x Expiry) line() string {
	name := []rune(oneLine(x.Name))
	if len(name) > maxExpiryName {
		name = append(name[:maxExpiryName-1], '…')
	}
	when := "expires in " + plural(x.Days, "day") + " (" + x.Date + ")"
	switch {
	case x.Days < 0:
		when = "expired on " + x.Date
	case x.Days == 0:
		when = "expires today (" + x.Date + ")"
	}
	return "Credential " + string(name) + " " + when
}

// expiryLines are the first limit credentials, one line each, then how many more there are.
func expiryLines(xs []Expiry, limit int) []string {
	var out []string
	for _, x := range xs[:min(limit, len(xs))] {
		out = append(out, x.line())
	}
	if n := len(xs) - limit; n > 0 {
		out = append(out, "+"+plural(n, "more credential")+" expiring")
	}
	return out
}

type digestGroup struct {
	watch string
	msgs  []Message
}

// groups splits ds by watch, each watch where its oldest event stands.
func groups(ds []Delivery, upstream func(Delivery, string) string) []digestGroup {
	var out []digestGroup
	at := map[string]int{}
	for _, d := range ds {
		key := d.Watch.ID + "\x00" + d.Watch.Name
		i, ok := at[key]
		if !ok {
			i = len(out)
			at[key] = i
			out = append(out, digestGroup{watch: oneLine(d.Watch.Name)})
		}
		m := Format(d)
		m.Summary = oneLine(m.Summary)
		if upstream != nil {
			m.URL = upstream(d, m.URL)
		}
		out[i].msgs = append(out[i].msgs, m)
	}
	return out
}

// digestStyle renders a digest in one channel's markup.
type digestStyle struct {
	header, group func(string) string
	notice        func(string) string // an expiry line, under the header
	noticeEnd     string              // closes the last one
	item          func(Message) string
	more          func(n int) string
	sep           string
	limit         int // 0: no cap
	size          func(string) int
	maxItems      int    // 0: no cap
	footer        string // last line of an uncut message; empty: none
}

func (dg Digest) count() string {
	if dg.Poll {
		return plural(len(dg.Deliveries), "new event")
	}
	return plural(len(dg.Deliveries), "unread event")
}

// render lists ds by watch, under the credentials to warn of, which no cap cuts. Over the cap it stops before the first line that does not fit and ends
// with "+N more", never leaving a watch heading without an event under it.
func (st digestStyle) render(dg Digest) string {
	ds := dg.Deliveries
	gs := groups(ds, dg.upstream)
	parts := []string{st.header(dg.count())}
	for _, l := range expiryLines(dg.Expiring, maxExpiryLines) {
		parts = append(parts, st.notice(l))
	}
	top := len(parts)
	if top > 1 {
		parts[top-1] += st.noticeEnd
	}
	for _, g := range gs {
		parts = append(parts, st.group(g.watch))
		for _, m := range g.msgs {
			parts = append(parts, st.item(m))
		}
	}
	if st.footer != "" {
		parts = append(parts, st.footer)
	}
	full := strings.Join(parts, st.sep)
	if (st.limit == 0 || st.size(full) <= st.limit) && (st.maxItems == 0 || len(ds) <= st.maxItems) {
		return full
	}
	parts = parts[:top]
	used := st.size(strings.Join(parts, st.sep))
	reserve := st.size(st.sep + st.more(len(ds)))
	listed := 0
outer:
	for _, g := range gs {
		for i, m := range g.msgs {
			add := []string{st.item(m)}
			if i == 0 {
				add = []string{st.group(g.watch), add[0]}
			}
			n := 0
			for _, a := range add {
				n += st.size(st.sep + a)
			}
			if (st.limit > 0 && used+n+reserve > st.limit) || (st.maxItems > 0 && listed == st.maxItems) {
				break outer
			}
			parts, used, listed = append(parts, add...), used+n, listed+1
		}
	}
	return strings.Join(append(parts, st.more(len(ds)-listed)), st.sep)
}

func (s *Sender) inboxURL() string {
	if s.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.PublicURL, "/") + "/inbox"
}

// TelegramDigest is the HTML-mode digest; cut to Telegram's limit, counted in bytes as TelegramText does.
func TelegramDigest(dg Digest, inbox string) string {
	var footer string
	if dg.Link && inbox != "" {
		footer = "\n<a href=\"" + html.EscapeString(inbox) + "\">Open the inbox</a>"
	}
	return digestStyle{
		header: func(s string) string { return "<b>" + html.EscapeString(s) + "</b>" },
		group:  func(w string) string { return "\n<b>" + html.EscapeString(w) + "</b>" },
		notice: html.EscapeString,
		item: func(m Message) string {
			if m.URL == "" {
				return "• " + html.EscapeString(m.Summary)
			}
			return "• <a href=\"" + html.EscapeString(m.URL) + "\">" + html.EscapeString(m.Summary) + "</a>"
		},
		more: func(n int) string {
			if inbox == "" {
				return fmt.Sprintf("+%d more in the gedour inbox", n)
			}
			return fmt.Sprintf("+%d more: <a href=\"%s\">open the inbox</a>", n, html.EscapeString(inbox))
		},
		sep: "\n", limit: maxTelegramLen, size: func(s string) int { return len(s) }, footer: footer,
	}.render(dg)
}

// TalkDigest is the Markdown digest, cut to maxTalkLen characters.
func TalkDigest(dg Digest, inbox string) string {
	var footer string
	if dg.Link && inbox != "" {
		footer = "\n[Open the inbox](" + talkLink(inbox) + ")"
	}
	return digestStyle{
		header: func(s string) string { return "**" + talkEscaper.Replace(s) + "**" },
		group:  func(w string) string { return "\n**" + talkEscaper.Replace(w) + "**" },
		notice: func(l string) string { return talkEscaper.Replace(l) },
		item: func(m Message) string {
			text := talkEscaper.Replace(m.Summary)
			if u := talkLink(m.URL); u != "" && utf8.RuneCountInString(u) <= maxTalkLink {
				return "- [" + text + "](" + u + ")"
			}
			return "- " + text
		},
		more: func(n int) string {
			if inbox == "" {
				return fmt.Sprintf("+%d more in the gedour inbox", n)
			}
			return fmt.Sprintf("+%d more: [open the inbox](%s)", n, talkLink(inbox))
		},
		sep: "\n", limit: maxTalkLen, size: utf8.RuneCountInString, footer: footer,
	}.render(dg)
}

// Mail digest caps: a client renders a long mail, but not an unbounded one.
const (
	maxMailEvents = 1000
	maxMailBytes  = 256 << 10
)

// MailDigest is the digest mail: the count in the subject, one line per event in the body. Its Inbox line is
// the gedour link, so it ignores Link.
func MailDigest(dg Digest, inbox string) Message {
	body := digestStyle{
		header: func(string) string { return "" },
		group:  func(w string) string { return w },
		notice: func(l string) string { return l }, noticeEnd: "\r\n",
		item: func(m Message) string {
			if m.URL == "" {
				return "- " + m.Summary
			}
			return "- " + m.Summary + ": " + m.URL
		},
		more: func(n int) string {
			if inbox == "" {
				return fmt.Sprintf("+%d more in the gedour inbox", n)
			}
			return fmt.Sprintf("+%d more: %s", n, inbox)
		},
		sep: "\r\n", limit: maxMailBytes, size: func(s string) int { return len(s) }, maxItems: maxMailEvents,
	}.render(dg)
	if inbox != "" {
		body += "\r\n\r\nInbox: " + inbox
	}
	return Message{Title: "gedour: " + dg.count(), Detail: strings.TrimPrefix(body, "\r\n")}
}

// SendDigest sends dg through ch as one message; the channel's silent setting applies.
func (s *Sender) SendDigest(ctx context.Context, ch Channel, dg Digest) error {
	switch ch.Type {
	case TypeTelegram:
		var c TelegramConfig
		if err := json.Unmarshal(ch.Config, &c); err != nil {
			return fmt.Errorf("telegram config: %w", err)
		}
		dg.Link = linkOn(c.GedourLink)
		dg.upstream = s.digestUpstream(c.ReadOnOpen, ch.OwnerID)
		return s.telegram(ctx, c, ch.Secret, TelegramDigest(dg, s.inboxURL()), false)
	case TypeNextcloudTalk:
		var c NextcloudTalkConfig
		if err := json.Unmarshal(ch.Config, &c); err != nil {
			return fmt.Errorf("nextcloud talk config: %w", err)
		}
		dg.Link = linkOn(c.GedourLink)
		dg.upstream = s.digestUpstream(c.ReadOnOpen, ch.OwnerID)
		return s.talk(ctx, c, ch.Secret, dg.ID, TalkDigest(dg, s.inboxURL()))
	case TypeEmail:
		var c EmailConfig
		if err := json.Unmarshal(ch.Config, &c); err != nil {
			return fmt.Errorf("email config: %w", err)
		}
		if s.Mailer == nil {
			return errors.New("email: no SMTP server configured")
		}
		dg.upstream = s.digestUpstream(c.ReadOnOpen, ch.OwnerID)
		return s.Mailer.Send(ctx, c.To, MailDigest(dg, s.inboxURL()), s.now())
	}
	return Permanent(fmt.Errorf("digest on channel type %q", ch.Type))
}

func (s *Sender) digestUpstream(on *bool, owner string) func(Delivery, string) string {
	return func(d Delivery, u string) string { return s.upstream(readOnOpen(on), owner, d.Event.ID, u) }
}

// PushDigestPayload is the Web Push digest of a channel: the count as title, the first watch names as body, after the credential closest to its expiry,
// opening the inbox, or open (PushOpen) when set; the tag per channel lets one channel's digest replace its
// last without hiding another's.
// A poll's tag is its lead delivery's: it never replaces an earlier poll's notification still unseen.
func PushDigestPayload(dg Digest, channelID string, silent bool, open string) []byte {
	var names []string
	for _, g := range groups(dg.Deliveries, nil) {
		names = append(names, g.watch)
	}
	tag := "gedour-digest-" + channelID
	if dg.Poll {
		tag = "gedour-poll-" + strconv.FormatInt(dg.ID, 10)
	}
	return fitPush(PushMessage{Title: dg.count(), Body: strings.Join(append(expiryLines(dg.Expiring, 1), strings.Join(names, ", ")), "\n"), URL: cmp.Or(open, "/inbox"), Tag: tag, Silent: silent})
}
