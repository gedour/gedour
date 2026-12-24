package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"strings"
)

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
	expiryTitle    = "Credential expiry"
	credentialsUI  = "/settings/credentials"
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

func (s *Sender) credentialsURL() string {
	if s.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.PublicURL, "/") + credentialsUI
}

// expiryText is a reminder in one markup: the title, the lines, then link when set.
func expiryText(xs []Expiry, title func(string) string, escape func(string) string, link string) string {
	parts := []string{title(expiryTitle)}
	for _, l := range expiryLines(xs, maxExpiryLines) {
		parts = append(parts, escape(l))
	}
	if link != "" {
		parts = append(parts, "", link)
	}
	return strings.Join(parts, "\n")
}

// SendExpiry sends a reminder that xs expire, with no event in it, through a channel that takes digests; Web Push goes
// through PushExpiryPayload. A link to the credentials page stands where a digest has its inbox link (023-AC44).
func (s *Sender) SendExpiry(ctx context.Context, ch Channel, xs []Expiry) error {
	page := s.credentialsURL()
	switch ch.Type {
	case TypeTelegram:
		var c TelegramConfig
		if err := json.Unmarshal(ch.Config, &c); err != nil {
			return fmt.Errorf("telegram config: %w", err)
		}
		link := ""
		if page != "" && linkOn(c.GedourLink) {
			link = "<a href=\"" + html.EscapeString(page) + "\">Open the credentials</a>"
		}
		return s.telegram(ctx, c, ch.Secret, expiryText(xs, func(t string) string { return "<b>" + t + "</b>" }, html.EscapeString, link), false)
	case TypeNextcloudTalk:
		var c NextcloudTalkConfig
		if err := json.Unmarshal(ch.Config, &c); err != nil {
			return fmt.Errorf("nextcloud talk config: %w", err)
		}
		link := ""
		if page != "" && linkOn(c.GedourLink) {
			link = "[Open the credentials](" + talkLink(page) + ")"
		}
		return s.talk(ctx, c, ch.Secret, 0, expiryText(xs, func(t string) string { return "**" + t + "**" }, func(l string) string { return talkEscaper.Replace(l) }, link))
	case TypeEmail:
		var c EmailConfig
		if err := json.Unmarshal(ch.Config, &c); err != nil {
			return fmt.Errorf("email config: %w", err)
		}
		if s.Mailer == nil {
			return errors.New("email: no SMTP server configured")
		}
		body := strings.Join(expiryLines(xs, maxExpiryLines), "\r\n")
		if page != "" {
			body += "\r\n\r\nCredentials: " + page
		}
		return s.Mailer.Send(ctx, c.To, Message{Title: "gedour: " + expiryTitle, Detail: body}, s.now())
	}
	return Permanent(fmt.Errorf("expiry reminder on channel type %q", ch.Type))
}

// PushExpiryPayload is the Web Push reminder of a channel; its own tag never replaces a digest's notification.
func PushExpiryPayload(xs []Expiry, channelID string, silent bool) []byte {
	return fitPush(PushMessage{Title: expiryTitle, Body: strings.Join(expiryLines(xs, 1), "\n"), URL: credentialsUI, Tag: "gedour-expiry-" + channelID, Silent: silent})
}
