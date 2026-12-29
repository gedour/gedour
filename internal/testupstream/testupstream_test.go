package testupstream

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gedour/gedour/pkg/notify/webpush"
)

func post(t *testing.T, url string) int {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(`{"x":1}`))
	req.Header.Set("X-Gedour-Signature", "sha256=00")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// The fake channel endpoints record what they get, in order, bounded; "fail*" hooks answer 500.
func TestReceivers(t *testing.T) {
	up := New()
	srv := httptest.NewServer(up)
	defer srv.Close()
	for _, tt := range []struct {
		path string
		code int
	}{{"/tg/bot1:abc/sendMessage", 200}, {"/_hooks/ok", 200}, {"/_hooks/fail-1", 500}} {
		if got := post(t, srv.URL+tt.path); got != tt.code {
			t.Errorf("%s: %d", tt.path, got)
		}
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/_received", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got []Received
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Endpoint != "telegram" || got[1].Endpoint != "ok" || got[2].Header["X-Gedour-Signature"] != "sha256=00" || got[2].Body != `{"x":1}` {
		t.Fatalf("received: %+v", got)
	}
	for range maxReceived {
		post(t, srv.URL+"/_hooks/more")
	}
	if all := up.Received(); len(all) != maxReceived || all[0].Endpoint != "more" {
		t.Fatalf("kept %d, oldest %q", len(all), all[0].Endpoint)
	}
}

// 003-AC2: the fake Talk server accepts only a valid signature, and forces 404 and 429 by token.
func TestTalk(t *testing.T) {
	up := New()
	srv := httptest.NewServer(up)
	defer srv.Close()
	const random = "0123456789abcdef0123456789abcdef"
	sign := func(secret, msg string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(random + msg))
		return hex.EncodeToString(mac.Sum(nil))
	}
	good := sign(TalkSecret, "hi")
	for _, tt := range []struct {
		name, token, ocs, random, signature, message string
		code                                         int
	}{
		{"valid", "room", "true", random, good, "hi", 201},
		{"wrong secret", "room", "true", random, sign("other", "hi"), "hi", 401},
		{"signature of another message", "room", "true", random, good, "other", 401},
		{"no OCS header", "room", "", random, good, "hi", 412},
		{"short random", "room", "true", "short", good, "hi", 400},
		{"no signature", "room", "true", random, "", "hi", 400},
		{"empty message", "room", "true", random, sign(TalkSecret, " "), " ", 400},
		{"too long", "room", "true", random, sign(TalkSecret, strings.Repeat("a", 32001)), strings.Repeat("a", 32001), 413},
		{"forced 404", "force404x", "true", random, good, "hi", 404},
		{"forced 429", "force429x", "true", random, good, "hi", 429},
	} {
		body, _ := json.Marshal(map[string]string{"message": tt.message})
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/ocs/v2.php/apps/spreed/api/v1/bot/"+tt.token+"/message", strings.NewReader(string(body)))
		req.Header.Set("OCS-APIRequest", tt.ocs)
		req.Header.Set("X-Nextcloud-Talk-Bot-Random", tt.random)
		req.Header.Set("X-Nextcloud-Talk-Bot-Signature", tt.signature)
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // test server
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tt.code {
			t.Errorf("%s: %d, want %d", tt.name, resp.StatusCode, tt.code)
		}
	}
	got := up.Received()
	if got[0].Endpoint != "talk-room" || got[1].Endpoint != "talk-room-rejected" || got[len(got)-1].Endpoint != "talk-force429x-rejected" {
		t.Fatalf("received: %+v", got)
	}
}

// 011-AC4: the fake pages the discussions list like GitHub, so the e2e run takes the probe-then-page path.
func TestDiscussionsPaging(t *testing.T) {
	srv := httptest.NewServer(New())
	defer srv.Close()
	get := func(q string) (string, []map[string]any) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/repos/cli/cli/discussions?"+q, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var items []map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
			t.Fatal(err)
		}
		return resp.Header.Get("Link"), items
	}
	if link, items := get("per_page=1"); !strings.Contains(link, `per_page=1&page=2>; rel="last"`) || len(items) != 1 || items[0]["number"] != 9507.0 {
		t.Fatalf("probe: %q %v", link, items)
	}
	if link, items := get("per_page=100&page=1"); link != "" || len(items) != 2 {
		t.Fatalf("page: %q %d", link, len(items))
	}
}

// 010-AC6: the fake push service records a payload it decrypts under a VAPID token that verifies, and
// refuses the rest like a push service.
func TestPush(t *testing.T) {
	up := New()
	srv := httptest.NewServer(up)
	defer srv.Close()
	k, _ := webpush.GenerateKey()
	other, _ := webpush.GenerateKey()
	auth := func(key *webpush.Key, endpoint string) string {
		h, err := key.Authorization(endpoint, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	body, err := webpush.Encrypt([]byte("hello"), PushSubscription(""))
	if err != nil {
		t.Fatal(err)
	}
	_, servedKey, _ := webpush.ParseAuthorization(auth(k, srv.URL))
	otherToken, _, _ := webpush.ParseAuthorization(auth(other, srv.URL))
	for _, tt := range []struct {
		name, id, authz, encoding string
		body                      []byte
		code                      int
	}{
		{"valid", "dev", auth(k, srv.URL), "aes128gcm", body, 201},
		{"gone", "gone-1", auth(k, srv.URL), "aes128gcm", body, 410},
		{"fail", "fail-1", auth(k, srv.URL), "aes128gcm", body, 500},
		{"other origin", "dev", auth(k, "https://elsewhere.example"), "aes128gcm", body, 403},
		{"token of another key", "dev", "vapid t=" + otherToken + ", k=" + servedKey, "aes128gcm", body, 403},
		{"no vapid", "dev", "Bearer x", "aes128gcm", body, 403},
		{"other encoding", "dev", auth(k, srv.URL), "aesgcm", body, 400},
		{"not decryptable", "dev", auth(k, srv.URL), "aes128gcm", []byte("garbage"), 400},
	} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/push/"+tt.id, bytes.NewReader(tt.body))
		req.Header.Set("Authorization", tt.authz)
		req.Header.Set("Content-Encoding", tt.encoding)
		req.Header.Set("TTL", "60")
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // test server
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tt.code {
			t.Errorf("%s: %d, want %d", tt.name, resp.StatusCode, tt.code)
		}
	}
	got := up.Received()
	if got[0].Endpoint != "push-dev" || got[0].Body != "hello" || got[1].Endpoint != "push-gone-1-rejected" || got[len(got)-1].Body != "" {
		t.Fatalf("received: %+v", got)
	}
	// hang* never answers: the sender's deadline ends the request, and nothing is recorded.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/push/hang-1", bytes.NewReader(body))
	if resp, err := http.DefaultClient.Do(req); !errors.Is(err, context.DeadlineExceeded) { //nolint:gosec // test server
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("hang: %v", err)
	}
	if n := len(up.Received()); n != len(got) {
		t.Fatalf("hang recorded: %d entries, want %d", n, len(got))
	}
}

// 019-AC14: a workflow re-enable answers 204 like GitHub and is recorded with its headers; another method is not one.
func TestWorkflowEnable(t *testing.T) {
	up := New()
	srv := httptest.NewServer(up)
	defer srv.Close()
	for _, tt := range []struct {
		method string
		code   int
	}{{http.MethodPut, http.StatusNoContent}, {http.MethodPost, http.StatusMethodNotAllowed}, {http.MethodGet, http.StatusMethodNotAllowed}} {
		req, _ := http.NewRequestWithContext(context.Background(), tt.method, srv.URL+"/repos/acme/widgets/actions/workflows/1001/enable", nil)
		req.Header.Set("Authorization", "Bearer x")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tt.code {
			t.Errorf("%s: %d", tt.method, resp.StatusCode)
		}
	}
	if got := up.Received(); len(got) != 1 || got[0].Endpoint != "enable-1001" || got[0].Header["Authorization"] != "Bearer x" {
		t.Fatalf("received: %+v", got)
	}
	// Listed active from then on, a state set by hand too, until the fixture set changes.
	up.SetWorkflowState("1002", "disabled_manually")
	if got := listedStates(t, srv.URL); got != "1001 active,1002 disabled_manually,1003 active,1004 active,1005 active" {
		t.Fatalf("states %s", got)
	}
	up.SetFixture("a")
	if got := listedStates(t, srv.URL); got != "1001 disabled_inactivity,1002 active,1003 active,1004 active,1005 active" {
		t.Fatalf("states after SetFixture %s", got)
	}
}

func listedStates(t *testing.T, base string) string {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/repos/acme/widgets/actions/workflows", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Workflows []struct {
			ID    int    `json:"id"`
			State string `json:"state"`
		} `json:"workflows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, w := range body.Workflows {
		out = append(out, fmt.Sprintf("%d %s", w.ID, w.State))
	}
	return strings.Join(out, ",")
}

// 023-AC1: a token marked as refused gets the forge's 401 on every route, any other goes through.
func TestRefusedToken(t *testing.T) {
	up := New()
	for token, want := range map[string]int{RefusedToken + "-x": http.StatusUnauthorized, "ghp_x": http.StatusOK, "": http.StatusOK} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/repos/golang/go/releases", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		up.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%q: %d %s", token, rec.Code, rec.Body)
		}
	}
}

// 024-AC25: MergePull marks a fixture PR as merged until the next SetFixture.
func TestMergePullOverride(t *testing.T) {
	up := New()
	srv := httptest.NewServer(up)
	defer srv.Close()
	up.SetFixture("b")
	if code := post(t, srv.URL+"/_pulls/bad/merge"); code != http.StatusBadRequest {
		t.Fatalf("bad number: %d", code)
	}
	if code := post(t, srv.URL+"/_pulls/9514/merge"); code != http.StatusNoContent {
		t.Fatalf("merge 9514: %d", code)
	}
	getState := func() (string, *string) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/repos/cli/cli/pulls", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var list []struct {
			Number   int     `json:"number"`
			State    string  `json:"state"`
			MergedAt *string `json:"merged_at"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
			t.Fatal(err)
		}
		for _, p := range list {
			if p.Number == 9514 {
				return p.State, p.MergedAt
			}
		}
		return "", nil
	}
	if st, mergedAt := getState(); st != "closed" || mergedAt == nil {
		t.Fatalf("after merge: state=%q merged_at=%v", st, mergedAt)
	}
	up.SetFixture("b")
	if st, mergedAt := getState(); st != "open" || mergedAt != nil {
		t.Fatalf("after SetFixture reset: state=%q merged_at=%v", st, mergedAt)
	}
}
