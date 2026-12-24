package server

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/gedour/gedour/internal/testupstream"
	"github.com/gedour/gedour/pkg/filter"
	"github.com/gedour/gedour/pkg/notify"
	"github.com/gedour/gedour/pkg/route"
	"github.com/gedour/gedour/pkg/testpg"
	"github.com/gedour/gedour/pkg/wake"
)

type channelJSON struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Type          string         `json:"type"`
	Config        map[string]any `json:"config"`
	Last4         string         `json:"last4"`
	SigningSecret string         `json:"signing_secret"`
	LastStatus    *string        `json:"last_delivery_status"`
}

type ruleJSON struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	WatchIDs []string `json:"watch_ids"`
	Watches  []struct {
		ID   string  `json:"id"`
		Name *string `json:"name"`
	} `json:"watches"`
	WatchID    *string  `json:"watch_id"`
	WatchName  *string  `json:"watch_name"`
	Filter     string   `json:"filter"`
	Enabled    bool     `json:"enabled"`
	Priority   string   `json:"priority"`
	ChannelIDs []string `json:"channel_ids"`
}

func (a *devApp) problemOf(t *testing.T, u apiUser, method, path string, body any, code int) problem {
	t.Helper()
	var p problem
	a.mustCall(t, u, method, path, body, code, &p)
	return p
}

const botToken = "123456789:AAEhBOweik6ad9r_QXMENQjcrGbqCr4K-ra"

// 003-AC1: a Talk channel is validated on save, signs with a secret the API and audit log never show,
// can be edited, tested and deleted. 003-AC5: silent only exists on Telegram and Talk configs.
func TestTalkChannels(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	secret := strings.Repeat("s3cret-talk-", 4)
	cfg := func(url, conv string) map[string]any { return map[string]any{"url": url, "conversation": conv} }
	talk := func(c map[string]any, sec string) map[string]any {
		return map[string]any{"name": "Room", "type": "nextcloud_talk", "config": c, "secret": sec}
	}
	for _, tt := range []struct {
		body map[string]any
		locs []string
	}{
		{talk(cfg("http://cloud.example", "abcd"), secret), []string{"body.config.url"}},
		{talk(cfg("https://u:p@cloud.example", "abcd"), secret), []string{"body.config.url"}}, //nolint:gosec // the refused shape itself
		{talk(cfg("/relative", "abcd"), secret), []string{"body.config.url"}},
		{talk(cfg("https://cloud.example/?x=1", "abcd"), secret), []string{"body.config.url"}},
		{talk(cfg("https://cloud.example/#f", "abcd"), secret), []string{"body.config.url"}},
		{talk(cfg("https://10.9.2.3", "abcd"), secret), []string{"body.config.url"}},
		{talk(cfg("https://cloud.example", "abc"), secret), []string{"body.config.conversation"}},
		{talk(cfg("https://cloud.example", "../../users"), secret), []string{"body.config.conversation"}},
		{talk(cfg("https://cloud.example", "ABCD"), secret), []string{"body.config.conversation"}},
		{talk(cfg("https://cloud.example", strings.Repeat("a", 31)), secret), []string{"body.config.conversation"}},
		{talk(cfg("https://cloud.example", "abcd"), ""), []string{"body.secret"}},
		{talk(cfg("https://cloud.example", "abcd"), strings.Repeat("s", 39)), []string{"body.secret"}},
		{talk(cfg("https://cloud.example", "abcd"), strings.Repeat("s", 129)), []string{"body.secret"}},
		{talk(cfg("https://cloud.example", "abcd"), secret+" "), []string{"body.secret"}},
		{talk(cfg("https://cloud.example", "abcd"), " "+secret), []string{"body.secret"}},
		{talk(cfg("https://cloud.example", "abcd"), secret+"\n"), []string{"body.secret"}},
		{talk(cfg("https://cloud.example", "abcd"), "\t"+secret), []string{"body.secret"}},
		{talk(map[string]any{"url": "https://cloud.example", "conversation": "abcd", "silent": "yes"}, secret), []string{"body.config"}},
		{talk(map[string]any{"url": "https://cloud.example", "conversation": "abcd", "extra": 1}, secret), []string{"body.config"}},
		// 003-AC5: no silent field on the other types.
		{map[string]any{"name": "w", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/x", "silent": true}}, []string{"body.config"}},
	} {
		p := a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", tt.body, http.StatusBadRequest)
		if got := p.locations(); !slices.Equal(got, tt.locs) {
			t.Errorf("%v: locations %v, want %v", tt.body, got, tt.locs)
		}
	}
	// One field error, one message: the form places it once.
	_, refused := a.call(t, alice, http.MethodPost, "/api/v1/channels", talk(cfg("https://cloud.example", "BAD"), secret))
	if n := strings.Count(string(refused), "the conversation token"); n != 1 {
		t.Fatalf("conversation error %d times: %s", n, refused)
	}
	for _, n := range []int{40, 128} {
		var c channelJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": fmt.Sprintf("bounds %d", n), "type": "nextcloud_talk", "config": cfg("https://cloud.example", "abcd"), "secret": strings.Repeat("s", n)}, http.StatusCreated, &c)
	}

	var mu sync.Mutex
	var random, sig string
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		random, sig = r.Header.Get(notify.TalkRandomHeader), r.Header.Get(notify.TalkSignatureHeader)
		_ = json.NewDecoder(r.Body).Decode(&sent)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	var ch channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", talk(map[string]any{"url": srv.URL + "/ ", "conversation": " abcd1234 ", "silent": true}, secret), http.StatusCreated, &ch)
	if ch.Config["url"] != srv.URL || ch.Config["conversation"] != "abcd1234" || ch.Config["silent"] != true || ch.SigningSecret != "" {
		t.Fatalf("normalized config: %+v", ch)
	}

	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels/"+ch.ID+"/test", nil, http.StatusOK, &res)
	mu.Lock()
	if !res.OK || sent["silent"] != true || sig != notify.TalkSignature(secret, random, fmt.Sprint(sent["message"])) {
		t.Fatalf("test send: %+v %v", res, sent)
	}
	mu.Unlock()

	// A patch replaces the whole config: silent left out reads as false.
	var upd channelJSON
	a.mustCall(t, alice, http.MethodPatch, "/api/v1/channels/"+ch.ID, map[string]any{"name": "Room 2", "config": cfg(srv.URL, "efgh5678")}, http.StatusOK, &upd)
	if upd.Name != "Room 2" || upd.Config["silent"] != false || upd.Config["conversation"] != "efgh5678" {
		t.Fatalf("update: %+v", upd)
	}
	a.problemOf(t, alice, http.MethodPatch, "/api/v1/channels/"+ch.ID, map[string]any{"secret": "short"}, http.StatusBadRequest)

	// A patch without a secret keeps it: the next send still signs with the original.
	a.exec(t, `ALTER TABLE audit_log DISABLE TRIGGER audit_log_append_only`)
	a.exec(t, `UPDATE audit_log SET at = at - interval '1 minute' WHERE action = 'channel.tested'`)
	a.exec(t, `ALTER TABLE audit_log ENABLE TRIGGER audit_log_append_only`)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels/"+ch.ID+"/test", nil, http.StatusOK, &res)
	mu.Lock()
	if !res.OK || sig != notify.TalkSignature(secret, random, fmt.Sprint(sent["message"])) {
		t.Fatalf("send after a patch without secret: %+v", res)
	}
	mu.Unlock()

	_, got := a.call(t, alice, http.MethodGet, "/api/v1/channels/"+ch.ID, nil)
	_, list := a.call(t, alice, http.MethodGet, "/api/v1/channels", nil)
	a.mustCall(t, alice, http.MethodDelete, "/api/v1/channels/"+ch.ID, nil, http.StatusNoContent, nil)
	var auditText string
	if err := a.pool.QueryRow(t.Context(), `SELECT string_agg(coalesce(before::text, '') || coalesce(after::text, ''), ' ') FROM audit_log WHERE target_type = 'channel'`).Scan(&auditText); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{"get": string(got), "list": string(list), "audit": auditText} {
		if strings.Contains(s, secret) {
			t.Errorf("%s carries the secret: %s", name, s)
		}
	}
	if !strings.Contains(auditText, "nextcloud_talk") || a.countRows(t, `SELECT count(*) FROM audit_log WHERE action = 'channel.deleted' AND target_id = $1`, ch.ID) != 1 {
		t.Fatalf("not audited: %s", auditText)
	}
}

// 003-AC4: the silent flag of a Telegram channel; a config stored before it reads as false.
func TestTelegramSilentConfig(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var tg channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Quiet", "type": "telegram", "config": map[string]any{"chat_id": "-1", "silent": true}, "secret": botToken}, http.StatusCreated, &tg)
	if tg.Config["silent"] != true {
		t.Fatalf("silent: %+v", tg.Config)
	}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Loud", "type": "telegram", "config": map[string]any{"chat_id": "-2"}, "secret": botToken}, http.StatusCreated, &tg)
	if tg.Config["silent"] != false {
		t.Fatalf("default: %+v", tg.Config)
	}
	a.exec(t, `UPDATE channels SET config = '{"chat_id":"-3"}' WHERE id = '`+tg.ID+`'`)
	var old channelJSON
	a.mustCall(t, alice, http.MethodGet, "/api/v1/channels/"+tg.ID, nil, http.StatusOK, &old)
	if v, set := old.Config["silent"]; set {
		t.Fatalf("an existing channel must stay unchanged: %v", v)
	}
	a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Bad", "type": "telegram", "config": map[string]any{"chat_id": "-4", "silent": 1}, "secret": botToken}, http.StatusBadRequest)
}

// 017-AC15: gedour_link is a boolean on Telegram, Talk and email, kept as sent and absent when not given; a
// non-boolean, or the key on another type, is a 400. 017-AC12: "Send test" ends with the gedour link.
func TestGedourLinkConfig(t *testing.T) {
	a, _, _ := newPushApp(t)
	alice := a.signIn(t, "alice")
	a.sender.Mailer = &notify.Mailer{Addr: "127.0.0.1:1", From: &mail.Address{Address: "g@x.test"}, TLS: notify.TLSNone}
	ok := map[string]map[string]any{
		"telegram":       {"name": "T", "type": "telegram", "config": map[string]any{"chat_id": "-1"}, "secret": botToken},
		"nextcloud_talk": {"name": "N", "type": "nextcloud_talk", "config": map[string]any{"url": "https://cloud.example", "conversation": "abcd"}, "secret": strings.Repeat("s", 40)},
		"email":          {"name": "E", "type": "email", "config": map[string]any{"to": []string{"a@x.test"}}},
	}
	for typ, body := range ok {
		var ch channelJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", body, http.StatusCreated, &ch)
		if v, set := ch.Config["gedour_link"]; set {
			t.Errorf("%s: gedour_link %v stored when absent", typ, v)
		}
		cfg := maps.Clone(body["config"].(map[string]any))
		cfg["gedour_link"] = false
		a.mustCall(t, alice, http.MethodPatch, "/api/v1/channels/"+ch.ID, map[string]any{"config": cfg}, http.StatusOK, &ch)
		if ch.Config["gedour_link"] != false {
			t.Errorf("%s: %+v, want gedour_link false", typ, ch.Config)
		}
		for _, bad := range []any{"yes", 1, []any{true}} {
			cfg["gedour_link"] = bad
			p := a.problemOf(t, alice, http.MethodPatch, "/api/v1/channels/"+ch.ID, map[string]any{"config": cfg}, http.StatusBadRequest)
			if fmt.Sprint(p.locations()) != "[body.config]" {
				t.Errorf("%s gedour_link %v: %v", typ, bad, p.locations())
			}
		}
	}
	for _, body := range []map[string]any{
		{"name": "w", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/x", "gedour_link": true}},
		{"name": "s", "type": "script", "config": map[string]any{"script_id": "00000000-0000-0000-0000-000000000000", "gedour_link": true}},
		{"name": "p", "type": "web_push", "config": map[string]any{"devices": "all", "gedour_link": false}},
	} {
		p := a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", body, http.StatusBadRequest)
		if fmt.Sprint(p.locations()) != "[body.config]" {
			t.Errorf("%s: %v", body["type"], p.locations())
		}
	}

	up := testupstream.New()
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	a.sender.TelegramURL, a.sender.PublicURL = srv.URL+"/tg", "https://gedour.test"
	var ch channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "T2", "type": "telegram", "config": map[string]any{"chat_id": "-2"}, "secret": botToken}, http.StatusCreated, &ch)
	var res struct {
		OK bool `json:"ok"`
	}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels/"+ch.ID+"/test", nil, http.StatusOK, &res)
	if got := up.Received(); !res.OK || len(got) != 1 || !strings.Contains(got[0].Body, "https://gedour.test/inbox") || strings.Contains(got[0].Body, "inbox?event=") || !strings.Contains(got[0].Body, "Open in gedour") {
		t.Fatalf("test send: %+v %+v", res, got)
	}
}

// 021-AC5, 021-AC19: read_on_open is a boolean on Telegram, Talk, email and Web Push: null reads as absent, true
// reads back true; a non-boolean, or the key on webhook or script, is a 400.
func TestReadOnOpenConfig(t *testing.T) {
	a, _, _ := newPushApp(t)
	alice := a.signIn(t, "alice")
	a.sender.Mailer = &notify.Mailer{Addr: "127.0.0.1:1", From: &mail.Address{Address: "g@x.test"}, TLS: notify.TLSNone}
	ok := map[string]map[string]any{
		"telegram":       {"name": "T", "type": "telegram", "config": map[string]any{"chat_id": "-1"}, "secret": botToken},
		"nextcloud_talk": {"name": "N", "type": "nextcloud_talk", "config": map[string]any{"url": "https://cloud.example", "conversation": "abcd"}, "secret": strings.Repeat("s", 40)},
		"email":          {"name": "E", "type": "email", "config": map[string]any{"to": []string{"a@x.test"}}},
		"web_push":       {"name": "P", "type": "web_push", "config": map[string]any{"devices": "all"}},
	}
	for typ, body := range ok {
		cfg := maps.Clone(body["config"].(map[string]any))
		cfg["read_on_open"] = nil
		body = maps.Clone(body)
		body["config"] = cfg
		var ch channelJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", body, http.StatusCreated, &ch)
		if v, set := ch.Config["read_on_open"]; set {
			t.Errorf("%s: null stored as %v", typ, v)
		}
		cfg["read_on_open"] = true
		a.mustCall(t, alice, http.MethodPatch, "/api/v1/channels/"+ch.ID, map[string]any{"config": cfg}, http.StatusOK, &ch)
		var got channelJSON
		a.mustCall(t, alice, http.MethodGet, "/api/v1/channels/"+ch.ID, nil, http.StatusOK, &got)
		if got.Config["read_on_open"] != true {
			t.Errorf("%s: %+v, want read_on_open true", typ, got.Config)
		}
		for _, bad := range []any{"true", 1, []any{true}, map[string]any{}} {
			cfg["read_on_open"] = bad
			p := a.problemOf(t, alice, http.MethodPatch, "/api/v1/channels/"+ch.ID, map[string]any{"config": cfg}, http.StatusBadRequest)
			if fmt.Sprint(p.locations()) != "[body.config]" {
				t.Errorf("%s read_on_open %v: %v", typ, bad, p.locations())
			}
		}
	}
	for _, body := range []map[string]any{
		{"name": "w", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/x", "read_on_open": true}},
		{"name": "s", "type": "script", "config": map[string]any{"script_id": "00000000-0000-0000-0000-000000000000", "read_on_open": false}},
	} {
		p := a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", body, http.StatusBadRequest)
		if fmt.Sprint(p.locations()) != "[body.config]" {
			t.Errorf("%s: %v", body["type"], p.locations())
		}
	}
}

// 001-AC15/001-AC16: channels per type, validated on save, secrets write-only, private to their owner.
func TestChannels(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")

	var types struct {
		Items []struct {
			Type      string `json:"type"`
			Available bool   `json:"available"`
			Hint      string `json:"hint"`
		} `json:"items"`
	}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/channel-types", nil, http.StatusOK, &types)
	if len(types.Items) != 6 || types.Items[5].Type != "web_push" || types.Items[5].Available || types.Items[1].Type != "nextcloud_talk" || !types.Items[1].Available || types.Items[4].Type != "script" || !types.Items[4].Available || types.Items[2].Type != "email" || types.Items[2].Available || !strings.Contains(types.Items[2].Hint, "GEDOUR_SMTP_ADDR") {
		t.Fatalf("channel types without SMTP: %+v", types)
	}
	p := a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "mail", "type": "email", "config": map[string]any{"to": []string{"a@x.test"}}}, http.StatusBadRequest)
	if !slices.Contains(p.locations(), "body.type") {
		t.Fatalf("email without SMTP: %+v", p)
	}

	// Validation: every field error at once.
	for _, tt := range []struct {
		body map[string]any
		locs []string
	}{
		{map[string]any{"name": " ", "type": "telegram", "config": map[string]any{"chat_id": "nope"}, "secret": "bad/token"},
			[]string{"body.config.chat_id", "body.name", "body.secret"}},
		{map[string]any{"name": "t", "type": "telegram", "config": map[string]any{"chat_id": "1", "extra": 1}, "secret": botToken}, []string{"body.config"}},
		{map[string]any{"name": "w", "type": "webhook", "config": map[string]any{"url": "http://hooks.example/x"}}, []string{"body.config.url"}},
		{map[string]any{"name": "w", "type": "webhook", "config": map[string]any{"url": "https://u:p@hooks.example/x"}}, []string{"body.config.url"}}, //nolint:gosec // the refused shape itself
		{map[string]any{"name": "w", "type": "webhook", "config": map[string]any{"url": "/relative"}}, []string{"body.config.url"}},
		{map[string]any{"name": "w", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/x"}, "secret": "short"}, []string{"body.secret"}},
	} {
		p := a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", tt.body, http.StatusBadRequest)
		if got := p.locations(); !slices.Equal(got, tt.locs) {
			t.Errorf("%v: locations %v, want %v", tt.body, got, tt.locs)
		}
	}
	// 001-AC16: a literal private, loopback or link-local target is refused on save unless allowlisted
	// (the test guard allows 127.0.0.0/8).
	for _, u := range []string{"https://10.9.2.3/hook", "https://169.254.169.254/latest", "https://[::1]/hook", "https://192.168.1.1/"} {
		p := a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "w", "type": "webhook", "config": map[string]any{"url": u}}, http.StatusBadRequest)
		if len(p.Errors) != 1 || !strings.Contains(p.Errors[0].Message, "GEDOUR_ALLOW_PRIVATE_NETS") {
			t.Errorf("%s: %+v", u, p)
		}
	}

	var tg channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Phone", "type": "telegram", "config": map[string]any{"chat_id": " -1001234 "}, "secret": botToken}, http.StatusCreated, &tg)
	if tg.Config["chat_id"] != "-1001234" || tg.Last4 != "K-ra" || tg.SigningSecret != "" {
		t.Fatalf("telegram: %+v", tg)
	}
	var hook channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Hook", "type": "webhook", "config": map[string]any{"url": "http://127.0.0.1:9/x"}}, http.StatusCreated, &hook)
	if len(hook.SigningSecret) < 40 || hook.Last4 != hook.SigningSecret[len(hook.SigningSecret)-4:] {
		t.Fatalf("webhook signing secret: %+v", hook)
	}
	// The signing secret is shown once: never in a read, a list, an update or the audit log.
	_, raw := a.call(t, alice, http.MethodGet, "/api/v1/channels/"+hook.ID, nil)
	_, list := a.call(t, alice, http.MethodGet, "/api/v1/channels", nil)
	_, upd := a.call(t, alice, http.MethodPatch, "/api/v1/channels/"+hook.ID, map[string]any{"name": "Hook 2"})
	var auditText string
	if err := a.pool.QueryRow(t.Context(), `SELECT string_agg(coalesce(before::text, '') || coalesce(after::text, ''), ' ') FROM audit_log WHERE target_type = 'channel'`).Scan(&auditText); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{"get": string(raw), "list": string(list), "update": string(upd), "audit": auditText} {
		if strings.Contains(s, hook.SigningSecret) || strings.Contains(s, botToken) || strings.Contains(s, "signing_secret") {
			t.Errorf("%s carries a secret: %s", name, s)
		}
	}
	if !strings.Contains(auditText, "Hook 2") {
		t.Fatalf("update not audited: %s", auditText)
	}
	var stored []byte
	if err := a.pool.QueryRow(t.Context(), `SELECT secret_ciphertext FROM channels WHERE id = $1`, hook.ID).Scan(&stored); err != nil || strings.Contains(string(stored), hook.SigningSecret) {
		t.Fatalf("secret stored in clear: %v", err)
	}

	// Email once SMTP is configured: recipients normalized, deduplicated, at most 10.
	a.sender.Mailer = &notify.Mailer{Addr: "127.0.0.1:1", From: &mail.Address{Address: "g@x.test"}, TLS: notify.TLSNone}
	var em channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Mail", "type": "email",
		"config": map[string]any{"to": []string{"Ops <ops@x.test>", "ops@x.test", "dev@x.test"}}}, http.StatusCreated, &em)
	if fmt.Sprint(em.Config["to"]) != "[ops@x.test dev@x.test]" {
		t.Fatalf("recipients: %v", em.Config["to"])
	}
	many := make([]string, 11)
	for i := range many {
		many[i] = fmt.Sprintf("u%d@x.test", i)
	}
	for _, to := range [][]string{many, {}, {"not an address"}, {`"a b"@x.test`}, {"a@"}} {
		a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "M2", "type": "email", "config": map[string]any{"to": to}}, http.StatusBadRequest)
	}
	a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "M3", "type": "email", "config": map[string]any{"to": []string{"a@x.test"}}, "secret": "x"}, http.StatusBadRequest)
	a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Mail", "type": "email", "config": map[string]any{"to": []string{"a@x.test"}}}, http.StatusConflict)

	// Update: config replaced and validated against the channel's type, secret rotated.
	var tg2 channelJSON
	a.mustCall(t, alice, http.MethodPatch, "/api/v1/channels/"+tg.ID, map[string]any{"config": map[string]any{"chat_id": "@gedour_ops"}, "secret": "987:AAAAAAAAAAAAAAAAAAAAAAAAzzzz"}, http.StatusOK, &tg2)
	if tg2.Config["chat_id"] != "@gedour_ops" || tg2.Last4 != "zzzz" {
		t.Fatalf("telegram update: %+v", tg2)
	}
	a.problemOf(t, alice, http.MethodPatch, "/api/v1/channels/"+tg.ID, map[string]any{"config": map[string]any{"url": "https://x"}}, http.StatusBadRequest)
	a.problemOf(t, alice, http.MethodPatch, "/api/v1/channels/"+tg.ID, map[string]any{"secret": ""}, http.StatusBadRequest)
	a.problemOf(t, alice, http.MethodPatch, "/api/v1/channels/"+tg.ID, map[string]any{"name": "Mail"}, http.StatusConflict)

	// Private: bob sees none of them and gets 404 on every route.
	var bobList struct{ Items []channelJSON }
	a.mustCall(t, bob, http.MethodGet, "/api/v1/channels", nil, http.StatusOK, &bobList)
	if len(bobList.Items) != 0 {
		t.Fatal("bob sees alice's channels")
	}
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/channels/" + hook.ID}, {http.MethodPatch, "/api/v1/channels/" + hook.ID},
		{http.MethodDelete, "/api/v1/channels/" + hook.ID}, {http.MethodPost, "/api/v1/channels/" + hook.ID + "/test"},
	} {
		if code, _ := a.call(t, bob, r.method, r.path, map[string]any{}); code != http.StatusNotFound {
			t.Errorf("bob %s %s: %d", r.method, r.path, code)
		}
	}

	// A channel a rule uses cannot go; the 409 names the rule.
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "Releases", "channel_ids": []string{hook.ID}}, http.StatusCreated, nil)
	p = a.problemOf(t, alice, http.MethodDelete, "/api/v1/channels/"+hook.ID, nil, http.StatusConflict)
	if len(p.Errors) != 1 || p.Errors[0].Value != "Releases" {
		t.Fatalf("delete in use: %+v", p)
	}
	a.mustCall(t, alice, http.MethodDelete, "/api/v1/channels/"+tg.ID, nil, http.StatusNoContent, nil)
	a.mustCall(t, alice, http.MethodGet, "/api/v1/channels/"+tg.ID, nil, http.StatusNotFound, nil)
	if n := a.countRows(t, `SELECT count(*) FROM audit_log WHERE target_type = 'channel' AND action = 'channel.deleted'`); n != 1 {
		t.Fatalf("delete audited %d times", n)
	}
}

// 001-AC16: "Send test" signs like a real delivery, reports the receiver's failure, and is rate-limited.
func TestChannelTest(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var mu sync.Mutex
	var body []byte
	var sig string
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, _ = io.ReadAll(r.Body)
		sig = r.Header.Get(notify.SignatureHeader)
		if fail {
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()
	var hook channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Hook", "type": "webhook", "config": map[string]any{"url": srv.URL}}, http.StatusCreated, &hook)

	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels/"+hook.ID+"/test", nil, http.StatusOK, &res)
	mu.Lock()
	if !res.OK || !hmac.Equal([]byte(sig), []byte(notify.Sign(hook.SigningSecret, body))) || !strings.Contains(string(body), notify.TestEventType) {
		t.Fatalf("test send: %+v sig=%s body=%s", res, sig, body)
	}
	fail = true
	mu.Unlock()
	code, raw := a.call(t, alice, http.MethodPost, "/api/v1/channels/"+hook.ID+"/test", nil)
	if code != http.StatusTooManyRequests || !strings.Contains(string(raw), "retry in") {
		t.Fatalf("second test within 10 s: %d %s", code, raw)
	}
	a.exec(t, `ALTER TABLE audit_log DISABLE TRIGGER audit_log_append_only`)
	a.exec(t, `UPDATE audit_log SET at = at - interval '1 minute' WHERE action = 'channel.tested'`)
	a.exec(t, `ALTER TABLE audit_log ENABLE TRIGGER audit_log_append_only`)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels/"+hook.ID+"/test", nil, http.StatusOK, &res)
	// The limit is per user: another channel of the same user waits too.
	var other channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Other", "type": "webhook", "config": map[string]any{"url": srv.URL}}, http.StatusCreated, &other)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels/"+other.ID+"/test", nil, http.StatusTooManyRequests, nil)
	if res.OK || !strings.Contains(res.Error, "HTTP 418") {
		t.Fatalf("failing receiver: %+v", res)
	}
	if n := a.countRows(t, `SELECT count(*) FROM audit_log WHERE action = 'channel.tested' AND target_id = $1`, hook.ID); n != 2 {
		t.Fatalf("tests audited %d times, want 2", n)
	}
}

// 001-AC13: filters compile on save (400 with the position), scope and channels are checked against the
// owner's access.
func TestRules(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	var mine, bobs watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &mine)
	a.mustCall(t, bob, http.MethodPost, "/api/v1/watches", sampleWatches[1], http.StatusCreated, &bobs)
	var hook, bobHook channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Hook", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/a"}}, http.StatusCreated, &hook)
	a.mustCall(t, bob, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Hook", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/b"}}, http.StatusCreated, &bobHook)

	p := a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "r", "filter": "event.type ==\n  && watch.nme"}, http.StatusBadRequest)
	if len(p.Errors) != 1 || p.Errors[0].Location != "body.filter" || !strings.Contains(p.Errors[0].Message, "(line 2, column 3)") ||
		fmt.Sprint(p.Errors[0].Value) != "map[column:3 line:2]" {
		t.Fatalf("filter error: %+v", p)
	}
	p = a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "r", "filter": `event.nope == 1`}, http.StatusBadRequest)
	if !strings.Contains(p.Errors[0].Message, "event has no field nope (line 1, column 7)") {
		t.Fatalf("type error: %+v", p)
	}
	for _, body := range []map[string]any{
		{"name": "r", "watch_id": bobs.ID},
		{"name": "r", "watch_id": "nope"},
		{"name": "r", "channel_ids": []string{bobHook.ID}},
		{"name": "r", "channel_ids": []string{"nope"}},
	} {
		a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", body, http.StatusBadRequest)
	}
	// 009-AC8: another user's watch is refused exactly like an unknown one.
	const unknown = "00000000-0000-4000-8000-000000000000"
	others, missing := a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "r", "watch_id": bobs.ID}, http.StatusBadRequest),
		a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "r", "watch_id": unknown}, http.StatusBadRequest)
	if others.Detail != missing.Detail || len(others.Errors) != 1 || len(missing.Errors) != 1 ||
		others.Errors[0].Location != missing.Errors[0].Location || others.Errors[0].Message != missing.Errors[0].Message {
		t.Fatalf("another user's watch %+v, unknown watch %+v", others, missing)
	}

	var r ruleJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "Releases", "watch_id": mine.ID,
		"filter": ` event.type == "release.published" `, "channel_ids": []string{hook.ID, hook.ID}}, http.StatusCreated, &r)
	if r.Filter != `event.type == "release.published"` || !r.Enabled || len(r.ChannelIDs) != 1 || r.WatchName == nil || *r.WatchName != mine.Name {
		t.Fatalf("created: %+v", r)
	}
	a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "Releases"}, http.StatusConflict)
	var upd ruleJSON
	a.mustCall(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"watch_id": "", "enabled": false, "channel_ids": []string{}}, http.StatusOK, &upd)
	if upd.WatchID != nil || upd.Enabled || len(upd.ChannelIDs) != 0 || upd.Filter != r.Filter {
		t.Fatalf("updated: %+v", upd)
	}
	a.problemOf(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"filter": "("}, http.StatusBadRequest)
	a.problemOf(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"watch_id": bobs.ID}, http.StatusBadRequest)
	a.problemOf(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"name": " "}, http.StatusBadRequest)

	var list struct{ Items []ruleJSON }
	a.mustCall(t, bob, http.MethodGet, "/api/v1/rules", nil, http.StatusOK, &list)
	if len(list.Items) != 0 {
		t.Fatal("bob lists alice's rules")
	}
	for _, m := range []string{http.MethodGet, http.MethodPatch, http.MethodDelete} {
		if code, _ := a.call(t, bob, m, "/api/v1/rules/"+r.ID, map[string]any{}); code != http.StatusNotFound {
			t.Errorf("bob %s rule: %d", m, code)
		}
	}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/rules/"+r.ID, nil, http.StatusOK, nil)
	a.mustCall(t, alice, http.MethodDelete, "/api/v1/rules/"+r.ID, nil, http.StatusNoContent, nil)
	var actions []string
	rows, _ := a.pool.Query(t.Context(), `SELECT action FROM audit_log WHERE target_type = 'rule' ORDER BY id`)
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		actions = append(actions, s)
	}
	if strings.Join(actions, ",") != "rule.created,rule.updated,rule.deleted" {
		t.Fatalf("rule audit: %v", actions)
	}
	// Rules, channels and deliveries are visible in the owner's audit view only.
	var page auditPage
	a.mustCall(t, bob, http.MethodGet, "/api/v1/audit?target_type=rule", nil, http.StatusOK, &page)
	if len(page.Items) != 0 {
		t.Fatal("bob sees alice's rule audit")
	}
}

type previewJSON struct {
	Items []struct {
		Event struct {
			ID      int64          `json:"id"`
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		} `json:"event"`
		Watch   struct{ ID, Name string } `json:"watch"`
		Matched bool                      `json:"matched"`
		Error   string                    `json:"error"`
	} `json:"items"`
}

// 004-AC5, 004-AC9, 004-AC10: the rule API takes filters on the new fields and a pattern at the budget edge, refuses one
// past the budget with its cost; each selects only the events it should, a mark past 4 KiB included. The audit
// log never holds the notes.
func TestRulesOnReleaseNotes(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var w watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &w)
	long := strings.Repeat("filler ", 60<<10/7) + "BREAKING CHANGE: past 4 KiB"
	for _, e := range []struct{ tag, body, cves string }{
		{"v1", "Fixes CVE-2026-1234.", `["CVE-2026-1234"]`},
		{"v2", long, `[]`},
		{"v3", "", `[]`},
	} {
		a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published',
			jsonb_build_object('tag', $2::text, 'body', $3::text, 'cves', $4::jsonb), $2)`, w.ID, e.tag, e.body, e.cves)
	}
	pattern := strings.Repeat("[ab]?", 29) + "z"
	if filter.Reference().Cost.Budget != 4_000_000 {
		t.Fatal("budget")
	}
	for _, tt := range []struct {
		filter string
		want   []string
	}{
		{`"CVE-2026-1234" in event.payload.cves`, []string{"v1"}},
		{`event.payload.body matches "CVE-[0-9]{4}-[0-9]+"`, []string{"v1"}},
		{`len(event.payload.cves) == 0 && event.payload.body == ""`, []string{"v3"}},
		{`event.payload.body matches "(?i)breaking.change"`, []string{"v2"}},
		{`event.payload.body matches "` + pattern + `"`, nil},
	} {
		var r ruleJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": tt.filter[:20], "filter": tt.filter, "watch_id": w.ID}, http.StatusCreated, &r)
		var pv previewJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"filter": tt.filter, "watch_id": w.ID}, http.StatusOK, &pv)
		var got []string
		for i := len(pv.Items) - 1; i >= 0; i-- {
			it := pv.Items[i]
			// Evaluated on the notes, the matches above show it; never returned, they are 20 events of 64 KiB.
			if _, has := it.Event.Payload["body"]; has || it.Event.Payload["cves"] == nil {
				t.Fatalf("preview payload %.100v", it.Event.Payload)
			}
			if it.Matched {
				got = append(got, fmt.Sprint(it.Event.Payload["tag"]))
			} else if it.Error != "" {
				t.Fatalf("%s: %s", tt.filter, it.Error)
			}
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s matched %v, want %v", tt.filter, got, tt.want)
		}
		a.mustCall(t, alice, http.MethodDelete, "/api/v1/rules/"+r.ID, nil, http.StatusNoContent, nil)
	}
	over := `event.payload.body matches "` + strings.Repeat("[ab]?", 30) + `z"`
	cost, err := filter.Cost(over)
	if err != nil {
		t.Fatal(err)
	}
	p := a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "over", "filter": over}, http.StatusBadRequest)
	if !strings.Contains(p.Errors[0].Message, fmt.Sprintf("costs %d units", cost)) {
		t.Fatalf("refusal: %+v", p)
	}
	if n := a.countRows(t, `SELECT count(*) FROM audit_log WHERE after::text LIKE '%filler%' OR before::text LIKE '%filler%'`); n != 0 {
		t.Fatalf("%d audit rows hold the notes", n)
	}

	// The lists that never show the notes leave them out and keep the ids; the inbox keeps both, for its panel.
	type listed struct {
		Items []struct {
			Payload map[string]any `json:"payload"`
			Event   struct {
				Payload map[string]any `json:"payload"`
			} `json:"event"`
		} `json:"items"`
	}
	var hook channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Hook", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/a"}}, http.StatusCreated, &hook)
	var first int64
	if err := a.pool.QueryRow(context.Background(), `SELECT id FROM events WHERE payload->>'tag' = 'v1'`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	ruleID := testpg.InsertRule(t, a.pool, testpg.Rule{Owner: alice.id, Name: "all", Watches: []string{w.ID}})
	a.exec(t, `INSERT INTO deliveries (event_id, rule_id, channel_id) VALUES ($1, $2, $3)`, first, ruleID, hook.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id) SELECT owner_id, $1 FROM watches WHERE id = $2`, first, w.ID)
	check := func(path string, wantBody bool, payload func(l listed) map[string]any) {
		t.Helper()
		var l listed
		a.mustCall(t, alice, http.MethodGet, path, nil, http.StatusOK, &l)
		if len(l.Items) == 0 {
			t.Fatalf("%s: empty", path)
		}
		p := payload(l)
		if _, has := p["body"]; has != wantBody {
			t.Errorf("%s: body present = %v", path, has)
		}
		if p["tag"] == nil || p["cves"] == nil {
			t.Errorf("%s: payload %.100v", path, p)
		}
	}
	event := func(l listed) map[string]any { return l.Items[len(l.Items)-1].Event.Payload }
	check("/api/v1/watches/"+w.ID+"/events", false, func(l listed) map[string]any { return l.Items[0].Payload })
	check("/api/v1/deliveries?channel_id="+hook.ID, false, event)
	check("/api/v1/inbox?state=all", true, event)
}

// 004-AC4: previewing a filter on the notes fields shows no error row on an event without them, and the API returns
// that event's payload as stored.
func TestPreviewOnEventsWithoutNotes(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var w watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &w)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'pr.state_changed', '{"to":"merged"}', 'pr')`, w.ID)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published', '{"tag":"v1","body":"Notes for X.","cves":["x"]}', 'v1')`, w.ID)
	isPR := func(typ string) bool { return typ == "pr.state_changed" }
	for _, tt := range []struct {
		filter string
		onPR   bool
	}{
		{`len(event.payload.cves) > 0`, false},
		{`any(event.payload.cves, {# == "x"})`, false},
		{`lower(event.payload.body) contains "x"`, false},
		{`len(event.payload.cves) == 0`, true},
	} {
		var pv previewJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"filter": tt.filter}, http.StatusOK, &pv)
		if len(pv.Items) != 2 {
			t.Fatalf("%s: %d items", tt.filter, len(pv.Items))
		}
		for _, it := range pv.Items {
			if it.Error != "" {
				t.Errorf("%s on %s: %s", tt.filter, it.Event.Type, it.Error)
			}
			if it.Matched != (isPR(it.Event.Type) == tt.onPR) {
				t.Errorf("%s on %s: matched %v", tt.filter, it.Event.Type, it.Matched)
			}
			if isPR(it.Event.Type) && (len(it.Event.Payload) != 1 || it.Event.Payload["to"] != "merged") {
				t.Errorf("%s: preview returned %v", tt.filter, it.Event.Payload)
			}
		}
	}
	var page struct {
		Items []struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		} `json:"items"`
	}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/watches/"+w.ID+"/events", nil, http.StatusOK, &page)
	if len(page.Items) != 2 {
		t.Fatalf("events: %+v", page.Items)
	}
	for _, it := range page.Items {
		if isPR(it.Type) && len(it.Payload) != 1 {
			t.Errorf("events returned %v", it.Payload)
		}
	}
}

// 022-AC9: the rule API takes the advisory filters, and the preview evaluates them with no error row on a release
// or a PR event, which carry no cvss_score.
func TestRulesOnAdvisories(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var w watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &w)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'advisory.published',
		'{"ghsa_id":"GHSA-a","tag":"advisory","severity":"critical","cvss_score":9.8,"cves":["CVE-2026-1234"],"body":"",
		"vulnerabilities":[{"package":"p","ecosystem":"npm","vulnerable":"< 1","patched":"1"}]}', 'a')`, w.ID)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published',
		'{"tag":"v1","body":"Fixes CVE-2026-1234.","cves":["CVE-2026-1234"]}', 'v1')`, w.ID)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'pr.state_changed', '{"tag":"pr","to":"merged"}', 'pr')`, w.ID)
	for _, tt := range []struct {
		filter string
		want   []string
	}{
		{`event.payload.severity == "critical"`, []string{"advisory"}},
		{`"CVE-2026-1234" in event.payload.cves`, []string{"advisory", "v1"}},
		{`event.payload.cvss_score >= 9`, []string{"advisory"}},
		{`event.payload.cvss_score >= 9 || "CVE-2026-1234" in event.payload.cves`, []string{"advisory", "v1"}},
		// The README's list example: the type check first.
		{`event.type == "advisory.published" && any(event.payload.vulnerabilities, {#.ecosystem == "npm"})`, []string{"advisory"}},
	} {
		var r ruleJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": tt.filter, "filter": tt.filter, "watch_id": w.ID}, http.StatusCreated, &r)
		var pv previewJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"filter": tt.filter, "watch_id": w.ID}, http.StatusOK, &pv)
		var got []string
		for _, it := range pv.Items {
			if it.Error != "" {
				t.Fatalf("%s on %s: %s", tt.filter, it.Event.Type, it.Error)
			}
			if it.Matched {
				got = append(got, fmt.Sprint(it.Event.Payload["tag"]))
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s matched %v, want %v", tt.filter, got, tt.want)
		}
	}
}

// 001-AC13, 009-AC8: the preview evaluates the last 20 events of the caller's own watches, never others'.
func TestRulePreview(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	var mine, bobs watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &mine)
	a.mustCall(t, bob, http.MethodPost, "/api/v1/watches", sampleWatches[1], http.StatusCreated, &bobs)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) SELECT $1, CASE WHEN g % 2 = 0 THEN 'tag.created' ELSE 'release.published' END,
		jsonb_build_object('tag', 'v' || g), g::text FROM generate_series(1, 25) g`, mine.ID)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'pr.state_changed', '{"to":"merged"}', 'x')`, bobs.ID)

	var pv previewJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"filter": `event.type == "tag.created"`}, http.StatusOK, &pv)
	if len(pv.Items) != 20 || pv.Items[0].Event.Type != "release.published" || pv.Items[0].Matched || !pv.Items[1].Matched {
		t.Fatalf("preview: %+v", pv.Items[:2])
	}
	for _, it := range pv.Items {
		if it.Watch.ID != mine.ID {
			t.Fatal("another user's event leaked into the preview")
		}
	}
	pv = previewJSON{}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"watch_id": bobs.ID, "filter": ""}, http.StatusOK, &pv)
	if len(pv.Items) != 0 {
		t.Fatal("preview scoped to another user's watch returned events")
	}
	pv = previewJSON{}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"watch_id": mine.ID, "filter": `event.payload.tag > 3`}, http.StatusOK, &pv)
	if len(pv.Items) != 20 || pv.Items[0].Matched || pv.Items[0].Error == "" {
		t.Fatalf("eval errors: %+v", pv.Items[0])
	}
	p := a.problemOf(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"filter": "event.type =="}, http.StatusBadRequest)
	if p.Errors[0].Location != "body.filter" {
		t.Fatalf("compile error: %+v", p)
	}
	a.problemOf(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"filter": "", "watch_id": "x"}, http.StatusBadRequest)
}

type inboxJSON struct {
	Items []struct {
		ID       int64   `json:"id"`
		ReadAt   *string `json:"read_at"`
		Priority string  `json:"priority"`
		Event    struct {
			Type string `json:"type"`
		} `json:"event"`
		Watch struct{ Name string } `json:"watch"`
	} `json:"items"`
	NextCursor string `json:"next_cursor"`
}

func (a *devApp) inboxIDs(t *testing.T, u apiUser, state string) []int64 {
	t.Helper()
	var page inboxJSON
	a.mustCall(t, u, http.MethodGet, "/api/v1/inbox?state="+state, nil, http.StatusOK, &page)
	var ids []int64
	for _, it := range page.Items {
		ids = append(ids, it.ID)
	}
	return ids
}

// 001-AC20: inbox items are listed by state, bulk read/unread/archived, counted, and only one's own.
func TestInboxAPI(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	var w watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &w)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) SELECT $1, 'release.published', '{}', g::text FROM generate_series(1, 4) g`, w.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id) SELECT $1, id FROM events ORDER BY id`, alice.id)
	var bobs watchJSON
	a.mustCall(t, bob, http.MethodPost, "/api/v1/watches", sampleWatches[1], http.StatusCreated, &bobs)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published', '{}', 'b')`, bobs.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id) SELECT $1, id FROM events WHERE watch_id = $2`, bob.id, bobs.ID)

	all := a.inboxIDs(t, alice, "all")
	if len(all) != 4 || all[0] < all[3] {
		t.Fatalf("all, newest first: %v", all)
	}
	bobItems := a.inboxIDs(t, bob, "all")
	type bulk struct{ Updated, Unread int }
	var res bulk
	// Bob's item among the ids is ignored: alice changes only hers.
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/read", map[string]any{"ids": append(all[:2:2], bobItems...)}, http.StatusOK, &res)
	if res.Updated != 2 || res.Unread != 2 {
		t.Fatalf("read: %+v", res)
	}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/read", map[string]any{"ids": all[:2]}, http.StatusOK, &res)
	if res.Updated != 0 {
		t.Fatal("re-reading counts as a change")
	}
	if got := a.inboxIDs(t, bob, "unread"); len(got) != 1 {
		t.Fatal("alice's bulk read touched bob's item")
	}
	if got := a.inboxIDs(t, alice, "unread"); !slices.Equal(got, all[2:]) {
		t.Fatalf("unread: %v", got)
	}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/unread", map[string]any{"ids": all[:1]}, http.StatusOK, &res)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/archive", map[string]any{"ids": all[:1]}, http.StatusOK, &res)
	if res.Updated != 1 || res.Unread != 2 {
		t.Fatalf("archive: %+v", res)
	}
	if got := a.inboxIDs(t, alice, "archived"); !slices.Equal(got, all[:1]) {
		t.Fatalf("archived: %v", got)
	}
	if got := a.inboxIDs(t, alice, "all"); len(got) != 3 {
		t.Fatalf("all hides archived: %v", got)
	}
	var count struct{ Unread, Read int }
	a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox/count", nil, http.StatusOK, &count)
	// all[1] is read; all[0], read then archived, counts in neither.
	if count.Unread != 2 || count.Read != 1 {
		t.Fatalf("count %+v", count)
	}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/unarchive", map[string]any{"ids": all[:1]}, http.StatusOK, &res)
	if res.Unread != 3 {
		t.Fatalf("unarchive: %+v", res)
	}
	// Unread takes an item out of the archive, read (all[1]) or not (all[0]).
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/archive", map[string]any{"ids": all[:2]}, http.StatusOK, &res)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/unread", map[string]any{"ids": all[:2]}, http.StatusOK, &res)
	if res.Updated != 2 || res.Unread != 4 {
		t.Fatalf("unread archived: %+v", res)
	}
	if got := a.inboxIDs(t, alice, "archived"); len(got) != 0 {
		t.Fatalf("unread left archived: %v", got)
	}

	var page inboxJSON
	a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox?limit=3", nil, http.StatusOK, &page)
	if len(page.Items) != 3 || page.NextCursor == "" || page.Items[0].Watch.Name != w.Name {
		t.Fatalf("page 1: %+v", page)
	}
	cursor := page.NextCursor
	page = inboxJSON{}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox?limit=3&cursor="+cursor, nil, http.StatusOK, &page)
	if len(page.Items) != 1 || page.NextCursor != "" {
		t.Fatalf("page 2: %+v", page)
	}
	for _, q := range []string{"state=new", "cursor=x", "limit=0"} {
		a.problemOf(t, alice, http.MethodGet, "/api/v1/inbox?"+q, nil, http.StatusBadRequest)
	}
	a.problemOf(t, alice, http.MethodPost, "/api/v1/inbox/read", map[string]any{"ids": []int64{}}, http.StatusBadRequest)
	a.problemOf(t, alice, http.MethodPost, "/api/v1/inbox/read", map[string]any{"ids": nil}, http.StatusBadRequest)
}

// 005-AC1: priority through the API, default normal, unknown values refused; a row without one reads normal.
// 005-AC8: a change shows in the audit log.
func TestRulePriority(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var r ruleJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "omitted"}, http.StatusCreated, &r)
	if r.Priority != "normal" {
		t.Fatalf("omitted: %q", r.Priority)
	}
	var high ruleJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "high", "priority": "high"}, http.StatusCreated, &high)
	if high.Priority != "high" {
		t.Fatalf("created high: %q", high.Priority)
	}
	for _, bad := range []any{"urgent", "HIGH", "", 1} {
		a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "bad", "priority": bad}, http.StatusBadRequest)
		a.problemOf(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"priority": bad}, http.StatusBadRequest)
	}
	a.exec(t, `INSERT INTO rules (owner_id, name, all_watches) VALUES ($1, 'stored', true)`, alice.id)
	var list struct{ Items []ruleJSON }
	a.mustCall(t, alice, http.MethodGet, "/api/v1/rules", nil, http.StatusOK, &list)
	want := map[string]string{"high": "high", "omitted": "normal", "stored": "normal"}
	if len(list.Items) != len(want) {
		t.Fatalf("list: %+v", list.Items)
	}
	for _, it := range list.Items {
		if it.Priority != want[it.Name] {
			t.Fatalf("list, %s: %q", it.Name, it.Priority)
		}
	}

	var upd ruleJSON
	a.mustCall(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"priority": "high"}, http.StatusOK, &upd)
	if upd.Priority != "high" {
		t.Fatalf("patched: %q", upd.Priority)
	}
	const changed = `SELECT count(*) FROM audit_log WHERE action = 'rule.updated' AND target_id = $1 AND before->>'priority' = $2 AND after->>'priority' = $3`
	if n := a.countRows(t, changed, r.ID, "normal", "high"); n != 1 {
		t.Fatalf("audit of normal to high: %d rows", n)
	}
	// A patch that does not name the priority keeps it.
	a.mustCall(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"enabled": false}, http.StatusOK, &upd)
	if upd.Priority != "high" {
		t.Fatalf("patched without priority: %q", upd.Priority)
	}
	a.mustCall(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"priority": "normal"}, http.StatusOK, &upd)
	if n := a.countRows(t, changed, r.ID, "high", "normal"); n != 1 {
		t.Fatalf("audit of high to normal: %d rows", n)
	}
	if n := a.countRows(t, `SELECT count(*) FROM audit_log WHERE action = 'rule.created' AND target_id = $1 AND after->>'priority' = 'high'`, high.ID); n != 1 {
		t.Fatalf("audit of a created high rule: %d rows", n)
	}
}

// 005-AC6: a PATCH of a rule's priority, both ways, leaves stored items as they are and applies to the next event.
func TestRulePriorityEditKeepsItems(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var w watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &w)
	var r ruleJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "all", "watch_id": w.ID, "priority": "high"}, http.StatusCreated, &r)
	router := route.NewRouter(a.pool, zap.NewNop(), route.NewMetrics(prometheus.NewRegistry()), wake.NewLoop("router", time.Second, nil, nil))
	nextEvent := func(key string) {
		t.Helper()
		a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published', '{}', $2)`, w.ID, key)
		if n, err := router.RouteOnce(context.Background()); err != nil || n != 1 {
			t.Fatalf("route: %d, %v", n, err)
		}
	}
	levels := func(step string, want ...string) {
		t.Helper()
		var page inboxJSON
		a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox", nil, http.StatusOK, &page)
		got := []string{}
		for _, it := range page.Items {
			got = append(got, it.Priority)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: levels newest first %v, want %v", step, got, want)
		}
	}
	patch := func(priority string) {
		t.Helper()
		a.mustCall(t, alice, http.MethodPatch, "/api/v1/rules/"+r.ID, map[string]any{"priority": priority}, http.StatusOK, nil)
	}

	nextEvent("1")
	levels("seeded", "high")
	patch("normal")
	levels("after high to normal", "high")
	nextEvent("2")
	levels("next event under normal", "normal", "high")
	patch("high")
	levels("after normal to high", "normal", "high")
	nextEvent("3")
	levels("next event under high", "high", "normal", "high")
}

// 005-AC5: the filter lists one level, with state and cursor pagination, newest first; items carry their level.
func TestInboxPriorityFilter(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	var w, bobs watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &w)
	a.mustCall(t, bob, http.MethodPost, "/api/v1/watches", sampleWatches[1], http.StatusCreated, &bobs)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) SELECT $1, 'release.published', '{}', g::text FROM generate_series(1, 6) g`, w.ID)
	// Oldest to newest: high, normal, high, normal, high, high.
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id, priority)
		SELECT $1, id, CASE WHEN row_number() OVER (ORDER BY id) IN (2, 4) THEN 'normal' ELSE 'high' END FROM events ORDER BY id`, alice.id)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published', '{}', 'b')`, bobs.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id, priority) SELECT $1, id, 'high' FROM events WHERE watch_id = $2`, bob.id, bobs.ID)

	all := a.inboxIDs(t, alice, "all")
	if len(all) != 6 {
		t.Fatalf("all: %v", all)
	}
	wantHigh := []int64{all[0], all[1], all[3], all[5]}
	wantNormal := []int64{all[2], all[4]}
	get := func(q string) inboxJSON {
		t.Helper()
		var page inboxJSON
		a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox?"+q, nil, http.StatusOK, &page)
		return page
	}
	ids := func(page inboxJSON, level string) []int64 {
		t.Helper()
		out := []int64{}
		for _, it := range page.Items {
			if it.Priority != level {
				t.Fatalf("item %d: priority %q, want %q", it.ID, it.Priority, level)
			}
			out = append(out, it.ID)
		}
		return out
	}
	if got := ids(get("priority=high"), "high"); !slices.Equal(got, wantHigh) {
		t.Fatalf("high: %v, want %v", got, wantHigh)
	}
	if got := ids(get("priority=normal"), "normal"); !slices.Equal(got, wantNormal) {
		t.Fatalf("normal: %v, want %v", got, wantNormal)
	}

	// Pages stay within the filter, none short and none past the last high item.
	var paged []int64
	for cursor, n := "", 0; ; n++ {
		page := get("priority=high&limit=3&cursor=" + cursor)
		paged = append(paged, ids(page, "high")...)
		if page.NextCursor == "" {
			if n != 1 {
				t.Fatalf("%d extra pages", n)
			}
			break
		}
		if len(page.Items) != 3 {
			t.Fatalf("short page: %+v", page)
		}
		cursor = page.NextCursor
	}
	if !slices.Equal(paged, wantHigh) {
		t.Fatalf("paged: %v, want %v", paged, wantHigh)
	}
	if page := get("priority=high&limit=4"); page.NextCursor != "" {
		t.Fatalf("the normal items behind the last high one made a next page: %+v", page)
	}

	// With the state filter.
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/read", map[string]any{"ids": []int64{wantHigh[0], wantNormal[0]}}, http.StatusOK, nil)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/archive", map[string]any{"ids": []int64{wantHigh[3], wantNormal[1]}}, http.StatusOK, nil)
	if got := ids(get("state=unread&priority=high"), "high"); !slices.Equal(got, wantHigh[1:3]) {
		t.Fatalf("unread high: %v", got)
	}
	if got := ids(get("state=archived&priority=high"), "high"); !slices.Equal(got, wantHigh[3:]) {
		t.Fatalf("archived high: %v", got)
	}
	if got := ids(get("state=all&priority=high"), "high"); !slices.Equal(got, wantHigh[:3]) {
		t.Fatalf("all high: %v", got)
	}
	if got := ids(get("state=unread&priority=high&limit=1"), "high"); !slices.Equal(got, wantHigh[1:2]) {
		t.Fatalf("unread high, first page: %v", got)
	}
	a.problemOf(t, alice, http.MethodGet, "/api/v1/inbox?priority=urgent", nil, http.StatusBadRequest)
}

// 020-AC1: the watch filter lists one watch's items, newest first, with state, priority and the cursor applied.
func TestInboxWatchFilter(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var wa, wb watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &wa)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[1], http.StatusCreated, &wb)
	// Events 1 to 8 alternate A (odd) and B (even); only event 3 is normal.
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key)
		SELECT CASE WHEN g % 2 = 1 THEN $1::uuid ELSE $2::uuid END, 'release.published', '{}', g::text FROM generate_series(1, 8) g`, wa.ID, wb.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id, priority)
		SELECT $1, id, CASE WHEN row_number() OVER (ORDER BY id) = 3 THEN 'normal' ELSE 'high' END FROM events ORDER BY id`, alice.id)
	all := a.inboxIDs(t, alice, "all")
	if len(all) != 8 {
		t.Fatalf("all: %v", all)
	}
	ev := func(gs ...int) []int64 {
		out := []int64{}
		for _, g := range gs {
			out = append(out, all[8-g])
		}
		return out
	}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/read", map[string]any{"ids": ev(1)}, http.StatusOK, nil)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/archive", map[string]any{"ids": ev(3, 4)}, http.StatusOK, nil)
	get := func(q string) inboxJSON {
		t.Helper()
		var page inboxJSON
		a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox?"+q, nil, http.StatusOK, &page)
		return page
	}
	ids := func(page inboxJSON) []int64 {
		out := []int64{}
		for _, it := range page.Items {
			out = append(out, it.ID)
		}
		return out
	}
	for _, tt := range []struct {
		q    string
		want []int64
		next bool
	}{
		{"watch=" + wa.ID, ev(7, 5, 1), false},
		{"watch=" + wb.ID, ev(8, 6, 2), false},
		{"watch=" + wa.ID + "&state=unread", ev(7, 5), false},
		{"watch=" + wa.ID + "&state=archived", ev(3), false},
		{"watch=" + wb.ID + "&state=archived", ev(4), false},
		{"watch=" + wa.ID + "&state=archived&priority=high", ev(), false},
		{"watch=" + wa.ID + "&priority=high", ev(7, 5, 1), false},
		{"watch=" + wa.ID + "&state=unread&priority=high", ev(7, 5), false},
		{"watch=" + wa.ID + "&state=unread&priority=high&limit=1", ev(7), true},
		// Every spelling huma's uuid format accepts names the same watch.
		{"watch=" + strings.ToUpper(wa.ID), ev(7, 5, 1), false},
		{"watch=" + url.QueryEscape("{"+wa.ID+"}"), ev(7, 5, 1), false},
		{"watch=" + strings.ReplaceAll(wa.ID, "-", ""), ev(7, 5, 1), false},
		{"watch=urn:uuid:" + wa.ID, ev(7, 5, 1), false},
	} {
		page := get(tt.q)
		if got := ids(page); !slices.Equal(got, tt.want) || (page.NextCursor != "") != tt.next {
			t.Errorf("%s: %v next %q, want %v next %v", tt.q, got, page.NextCursor, tt.want, tt.next)
		}
	}
	// The second page stays within the filter: B's items between A's do not make a third.
	first := get("watch=" + wa.ID + "&state=unread&priority=high&limit=1")
	second := get("watch=" + wa.ID + "&state=unread&priority=high&limit=1&cursor=" + first.NextCursor)
	if got := ids(second); !slices.Equal(got, ev(5)) || second.NextCursor != "" {
		t.Fatalf("page 2: %v next %q", got, second.NextCursor)
	}
}

// 020-AC2: another user's watch, or an unknown one, gives an empty list. 020-AC3: a non-UUID is refused on query.watch.
func TestInboxWatchFilterRefusals(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	var mine, bobs watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &mine)
	a.mustCall(t, bob, http.MethodPost, "/api/v1/watches", sampleWatches[1], http.StatusCreated, &bobs)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published', '{}', 'a'), ($2, 'release.published', '{}', 'b')`, mine.ID, bobs.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id) SELECT w.owner_id, e.id FROM events e JOIN watches w ON w.id = e.watch_id`)
	// Alice also holds an item of bob's watch, as after a transfer: only the readable-watch clause hides it.
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id) SELECT $1, id FROM events WHERE watch_id = $2`, alice.id, bobs.ID)
	var page struct{ Items []any }
	a.mustCall(t, bob, http.MethodGet, "/api/v1/inbox?watch="+bobs.ID, nil, http.StatusOK, &page)
	if len(page.Items) != 1 {
		t.Fatalf("bob's own filter: %v", page.Items)
	}
	for _, id := range []string{bobs.ID, "00000000-0000-4000-8000-000000000000"} {
		page.Items = nil
		a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox?watch="+id, nil, http.StatusOK, &page)
		if page.Items == nil || len(page.Items) != 0 {
			t.Errorf("watch=%s: %v, want []", id, page.Items)
		}
	}
	for _, bad := range []string{"x", "1234", mine.ID + "0"} {
		p := a.problemOf(t, alice, http.MethodGet, "/api/v1/inbox?watch="+bad, nil, http.StatusBadRequest)
		if !slices.Contains(p.locations(), "query.watch") {
			t.Errorf("watch=%s: %+v", bad, p)
		}
	}
}

// 020-AC11: one call reads every unread item of a watch, past one page, and other tabs get the new count.
// 020-AC12: other watches, archived items and first reads are left as they were.
func TestInboxWatchRead(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var wa, wb watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &wa)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[1], http.StatusCreated, &wb)
	// A: 120 unread, one read in 2001, one archived unread; B: 3 unread.
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) SELECT $1, 'release.published', '{}', 'a'||g FROM generate_series(1, 122) g`, wa.ID)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) SELECT $1, 'release.published', '{}', 'b'||g FROM generate_series(1, 3) g`, wb.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id, read_at, archived_at)
		SELECT $1, id, CASE WHEN dedup_key = 'a121' THEN timestamptz '2001-01-01Z' END, CASE WHEN dedup_key = 'a122' THEN now() END FROM events`, alice.id)
	snapshot := func(cond string, args ...any) string {
		t.Helper()
		var s string
		if err := a.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(concat_ws(',', i.id, i.read_at, i.archived_at), ';' ORDER BY i.id), '')
			FROM inbox_items i JOIN events e ON e.id = i.event_id WHERE `+cond, args...).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	keep := `e.watch_id = $1 OR e.dedup_key IN ('a121', 'a122')`
	before := snapshot(keep, wb.ID)

	_, events := openStream(t, a.replica(t, time.Hour, false), alice)
	if ev := next(t, events, "inbox", 2*time.Second); ev.data != `{"unread":123}` {
		t.Fatalf("initial count: %+v", ev)
	}
	type bulk struct{ Updated, Unread int }
	var res bulk
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/watches/"+wa.ID+"/read", nil, http.StatusOK, &res)
	if res != (bulk{120, 3}) {
		t.Fatalf("read A: %+v", res)
	}
	if ev := next(t, events, "inbox", 2*time.Second); ev.data != `{"unread":3}` {
		t.Fatalf("other tab: %+v", ev)
	}
	if n := a.countRows(t, `SELECT count(*) FROM inbox_items i JOIN events e ON e.id = i.event_id WHERE e.watch_id = $1 AND i.read_at IS NULL AND i.archived_at IS NULL`, wa.ID); n != 0 {
		t.Fatalf("%d of A's items still unread", n)
	}
	if got := snapshot(keep, wb.ID); got != before {
		t.Fatalf("B, the first read or the archived item changed:\n%s\nwas\n%s", got, before)
	}
	all := snapshot("true")
	a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/watches/"+wa.ID+"/read", nil, http.StatusOK, &res)
	if res != (bulk{0, 3}) || snapshot("true") != all {
		t.Fatalf("second call: %+v", res)
	}
	// Every spelling huma's uuid format accepts reaches the same watch, never Postgres as a 500.
	for i, id := range []string{"urn:uuid:" + wa.ID, strings.ToUpper(wa.ID), "{" + wa.ID + "}"} {
		a.exec(t, `WITH e AS (INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published', '{}', $2) RETURNING id)
			INSERT INTO inbox_items (user_id, event_id) SELECT $3, id FROM e`, wa.ID, "s"+strconv.Itoa(i), alice.id)
		a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/watches/"+url.PathEscape(id)+"/read", nil, http.StatusOK, &res)
		if res != (bulk{1, 3}) {
			t.Errorf("%s: %+v", id, res)
		}
	}
}

// 020-AC12: another user's watch, a watch transferred away and an unknown one change nothing; a non-UUID is refused.
func TestInboxWatchReadRefusals(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	var mine, bobs watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &mine)
	a.mustCall(t, bob, http.MethodPost, "/api/v1/watches", sampleWatches[1], http.StatusCreated, &bobs)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published', '{}', 'a'), ($2, 'release.published', '{}', 'b')`, mine.ID, bobs.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id) SELECT w.owner_id, e.id FROM events e JOIN watches w ON w.id = e.watch_id`)
	// Alice also holds an item of bob's watch, as after a transfer: only the readable-watch clause guards it.
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id) SELECT $1, id FROM events WHERE watch_id = $2`, alice.id, bobs.ID)
	unread := func() int { return a.countRows(t, `SELECT count(*) FROM inbox_items WHERE read_at IS NULL`) }
	type bulk struct{ Updated, Unread int }
	for _, id := range []string{bobs.ID, "00000000-0000-4000-8000-000000000000"} {
		var res bulk
		a.mustCall(t, alice, http.MethodPost, "/api/v1/inbox/watches/"+id+"/read", nil, http.StatusOK, &res)
		if res != (bulk{0, 1}) || unread() != 3 {
			t.Errorf("%s: %+v, %d unread", id, res, unread())
		}
	}
	for _, bad := range []string{"x", "1234", mine.ID + "0"} {
		p := a.problemOf(t, alice, http.MethodPost, "/api/v1/inbox/watches/"+bad+"/read", nil, http.StatusBadRequest)
		if !slices.Contains(p.locations(), "path.id") {
			t.Errorf("%s: %+v", bad, p)
		}
	}
	if unread() != 3 {
		t.Fatal("a refused call changed an item")
	}
}

type deliveriesJSON struct {
	Items []struct {
		ID        int64   `json:"id"`
		Status    string  `json:"status"`
		Attempts  int     `json:"attempts"`
		LastError *string `json:"last_error"`
		Channel   struct{ ID, Name string }
		Rule      *struct{ Name string } `json:"rule"`
	} `json:"items"`
	NextCursor string `json:"next_cursor"`
}

// 001-AC15: the delivery list shows status, attempts and last error; failed and dead ones can be retried.
func TestDeliveriesAPI(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	var w watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &w)
	var hook, other channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Hook", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/a"}}, http.StatusCreated, &hook)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Other", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/b"}}, http.StatusCreated, &other)
	var r ruleJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "All", "channel_ids": []string{hook.ID}}, http.StatusCreated, &r)
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) SELECT $1, 'release.published', '{}', g::text FROM generate_series(1, 3) g`, w.ID)
	a.exec(t, `INSERT INTO deliveries (event_id, rule_id, channel_id, status, attempts, last_error)
		SELECT e.id, $1, $2, (ARRAY['sent', 'failed', 'dead'])[row_number() OVER (ORDER BY e.id)], 2, 'HTTP 502' FROM events e`, r.ID, hook.ID)
	a.exec(t, `INSERT INTO deliveries (event_id, channel_id, status) SELECT min(id), $1, 'pending' FROM events`, other.ID)

	var page deliveriesJSON
	a.mustCall(t, alice, http.MethodGet, "/api/v1/deliveries?channel_id="+hook.ID, nil, http.StatusOK, &page)
	if len(page.Items) != 3 || page.Items[0].Status != "dead" || page.Items[0].Attempts != 2 || *page.Items[0].LastError != "HTTP 502" ||
		page.Items[0].Rule == nil || page.Items[0].Rule.Name != "All" || page.Items[0].Channel.Name != "Hook" {
		t.Fatalf("list: %+v", page)
	}
	page = deliveriesJSON{}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/deliveries?status=pending", nil, http.StatusOK, &page)
	if len(page.Items) != 1 || page.Items[0].Channel.ID != other.ID || page.Items[0].Rule != nil {
		t.Fatalf("status filter: %+v", page)
	}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/deliveries?limit=2", nil, http.StatusOK, &page)
	cursor := page.NextCursor
	page = deliveriesJSON{}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/deliveries?limit=2&cursor="+cursor, nil, http.StatusOK, &page)
	if len(page.Items) != 2 || page.NextCursor != "" {
		t.Fatalf("page 2: %+v", page)
	}
	a.problemOf(t, alice, http.MethodGet, "/api/v1/deliveries?cursor=-1", nil, http.StatusBadRequest)

	byStatus := map[string]int64{}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/deliveries", nil, http.StatusOK, &page)
	for _, d := range page.Items {
		byStatus[d.Status] = d.ID
	}
	var bobPage deliveriesJSON
	a.mustCall(t, bob, http.MethodGet, "/api/v1/deliveries", nil, http.StatusOK, &bobPage)
	if len(bobPage.Items) != 0 {
		t.Fatal("bob sees alice's deliveries")
	}
	a.mustCall(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/deliveries/%d/retry", byStatus["dead"]), nil, http.StatusNotFound, nil)
	for _, s := range []string{"sent", "pending"} {
		a.mustCall(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/deliveries/%d/retry", byStatus[s]), nil, http.StatusConflict, nil)
	}
	for _, s := range []string{"dead", "failed"} {
		var d struct {
			Status   string `json:"status"`
			Attempts int    `json:"attempts"`
		}
		a.mustCall(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/deliveries/%d/retry", byStatus[s]), nil, http.StatusOK, &d)
		if d.Status != "pending" || d.Attempts != 2 {
			t.Fatalf("retry %s: %+v", s, d)
		}
	}
	if n := a.countRows(t, `SELECT count(*) FROM audit_log WHERE action = 'delivery.retried' AND after->>'status' = 'pending' AND before->>'channel_id' = $1`, hook.ID); n != 2 {
		t.Fatalf("retries audited %d times", n)
	}
	var page2 auditPage
	a.mustCall(t, alice, http.MethodGet, "/api/v1/audit?target_type=delivery", nil, http.StatusOK, &page2)
	if len(page2.Items) != 2 {
		t.Fatalf("alice's audit view: %d delivery entries", len(page2.Items))
	}
}

// A preview per pause in typing is fine; a loop of them is refused per user.
func TestRulePreviewRateLimit(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	codes := map[int]int{}
	for range 8 {
		code, _ := a.call(t, alice, http.MethodPost, "/api/v1/rules/preview", map[string]any{"filter": ""})
		codes[code]++
	}
	if codes[http.StatusOK] < 5 || codes[http.StatusTooManyRequests] == 0 {
		t.Fatalf("8 previews in a burst: %v", codes)
	}
	a.mustCall(t, bob, http.MethodPost, "/api/v1/rules/preview", map[string]any{"filter": ""}, http.StatusOK, nil)
}

// 009-AC8: inbox items, deliveries and a rule's watch name show only while the caller owns the watch: a
// transfer hides what it brought.
func TestTransferHides(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	var w watchJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/watches", sampleWatches[0], http.StatusCreated, &w)
	var hook channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "Hook", "type": "webhook", "config": map[string]any{"url": "https://hooks.example/a"}}, http.StatusCreated, &hook)
	var r ruleJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "Mine", "watch_id": w.ID, "channel_ids": []string{hook.ID}}, http.StatusCreated, &r)
	if r.WatchName == nil || *r.WatchName != w.Name {
		t.Fatalf("rule: %+v", r)
	}
	a.exec(t, `INSERT INTO events (watch_id, type, payload, dedup_key) VALUES ($1, 'release.published', '{}', 'k')`, w.ID)
	a.exec(t, `INSERT INTO inbox_items (user_id, event_id) SELECT $1, id FROM events`, alice.id)
	a.exec(t, `INSERT INTO deliveries (event_id, rule_id, channel_id) SELECT id, $1, $2 FROM events`, r.ID, hook.ID)
	visible := func() (int, int, int) {
		var inbox inboxJSON
		var deliveries deliveriesJSON
		var count struct{ Unread int }
		a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox", nil, http.StatusOK, &inbox)
		a.mustCall(t, alice, http.MethodGet, "/api/v1/deliveries", nil, http.StatusOK, &deliveries)
		a.mustCall(t, alice, http.MethodGet, "/api/v1/inbox/count", nil, http.StatusOK, &count)
		return len(inbox.Items), len(deliveries.Items), count.Unread
	}
	if i, d, c := visible(); i != 1 || d != 1 || c != 1 {
		t.Fatalf("owned: inbox %d, deliveries %d, unread %d", i, d, c)
	}
	a.exec(t, `UPDATE watches SET owner_id = $2 WHERE id = $1`, w.ID, bob.id)
	if i, d, c := visible(); i != 0 || d != 0 || c != 0 {
		t.Fatalf("transferred: inbox %d, deliveries %d, unread %d", i, d, c)
	}
	a.mustCall(t, alice, http.MethodGet, "/api/v1/rules/"+r.ID, nil, http.StatusOK, &r)
	if r.WatchID == nil || r.WatchName != nil {
		t.Fatalf("rule after the transfer: %+v", r)
	}
}

// One user holds at most 50 channels and 100 rules; the next create is a 409, others are unaffected.
func TestPerUserCaps(t *testing.T) {
	a := newDevApp(t)
	alice, bob := a.signIn(t, "alice"), a.signIn(t, "bob")
	a.exec(t, `INSERT INTO channels (owner_id, name, type, config) SELECT $1, 'c' || g, 'webhook', '{"url":"https://h.example/"}' FROM generate_series(1, 49) g`, alice.id)
	a.exec(t, `INSERT INTO rules (owner_id, name, all_watches) SELECT $1, 'r' || g, true FROM generate_series(1, 99) g`, alice.id)
	hook := map[string]any{"name": "last", "type": "webhook", "config": map[string]any{"url": "https://h.example/"}}
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", hook, http.StatusCreated, nil)
	a.mustCall(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "last"}, http.StatusCreated, nil)
	hook["name"] = "one too many"
	if p := a.problemOf(t, alice, http.MethodPost, "/api/v1/channels", hook, http.StatusConflict); !strings.Contains(p.Detail, "50 channels") {
		t.Fatalf("channel cap: %+v", p)
	}
	if p := a.problemOf(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": "one too many"}, http.StatusConflict); !strings.Contains(p.Detail, "100 rules") {
		t.Fatalf("rule cap: %+v", p)
	}
	a.mustCall(t, bob, http.MethodPost, "/api/v1/channels", hook, http.StatusCreated, nil)
	a.mustCall(t, bob, http.MethodPost, "/api/v1/rules", map[string]any{"name": "mine"}, http.StatusCreated, nil)
}

// Two tests at once on two channels of one user: the user lock lets exactly one through.
func TestChannelTestConcurrent(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	var ids [2]string
	for i := range ids {
		var c channelJSON
		a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": fmt.Sprint("h", i), "type": "webhook", "config": map[string]any{"url": srv.URL}}, http.StatusCreated, &c)
		ids[i] = c.ID
	}
	for round := range 5 {
		a.exec(t, `ALTER TABLE audit_log DISABLE TRIGGER audit_log_append_only`)
		a.exec(t, `DELETE FROM audit_log WHERE action = 'channel.tested'`)
		a.exec(t, `ALTER TABLE audit_log ENABLE TRIGGER audit_log_append_only`)
		codes := make([]int, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, id := range ids {
			wg.Go(func() {
				<-start
				codes[i], _ = a.call(t, alice, http.MethodPost, "/api/v1/channels/"+id+"/test", nil)
			})
		}
		close(start)
		wg.Wait()
		slices.Sort(codes)
		if codes[0] != http.StatusOK || codes[1] != http.StatusTooManyRequests {
			t.Fatalf("round %d: %v, want one 200 and one 429", round, codes)
		}
	}
}

// The rule editor reads the allowlist from the server, the same one Compile enforces.
func TestFilterReference(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	var got filter.Ref
	a.mustCall(t, alice, http.MethodGet, "/api/v1/filters/reference", nil, http.StatusOK, &got)
	if !reflect.DeepEqual(got, filter.Reference()) {
		t.Fatalf("reference: %+v", got)
	}
}

// Channel tests and rule creates of one user run side by side: one lock order (user row first), so no
// deadlock and no 500, only 200, 201 or 429.
func TestChannelTestVersusRuleCreate(t *testing.T) {
	a := newDevApp(t)
	alice := a.signIn(t, "alice")
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	var hook channelJSON
	a.mustCall(t, alice, http.MethodPost, "/api/v1/channels", map[string]any{"name": "h", "type": "webhook", "config": map[string]any{"url": srv.URL}}, http.StatusCreated, &hook)
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			var code int
			if i%2 == 0 {
				code, _ = a.call(t, alice, http.MethodPost, "/api/v1/channels/"+hook.ID+"/test", nil)
			} else {
				code, _ = a.call(t, alice, http.MethodPost, "/api/v1/rules", map[string]any{"name": fmt.Sprint("r", i), "channel_ids": []string{hook.ID}})
			}
			mu.Lock()
			codes[code]++
			mu.Unlock()
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("requests hung: a lock cycle")
	}
	if codes[http.StatusCreated] != 10 || codes[http.StatusOK]+codes[http.StatusTooManyRequests] != 10 || codes[http.StatusOK] < 1 {
		t.Fatalf("codes: %v", codes)
	}
}
