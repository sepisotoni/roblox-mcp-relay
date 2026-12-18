package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const testClient = "integration-client-secret"
const testApproval = "integration-approval-secret"

func issueCode(t *testing.T, mux *http.ServeMux, redirect string) (string, string) {
	t.Helper()
	verifier := strings.Repeat("Z", 48)
	s := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {oauthClientID}, "redirect_uri": {redirect}, "state": {"test-st"}, "response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(s[:])}}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil))
	p := regexp.MustCompile("name=\"transaction\" value=\"([a-f0-9]+)\"").FindStringSubmatch(w.Body.String())
	if w.Code != 200 || len(p) != 2 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("authorization GET status %d", w.Code)
	}
	a := url.Values{"transaction": {p[1]}, "decision": {"allow"}, "approval": {testApproval}}
	req := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(a.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(w.Result().Cookies()[0])
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != 303 || loc.Query().Get("state") != "test-st" || loc.Query().Get("code") == "" {
		t.Fatalf("authorization POST status %d", w.Code)
	}
	return loc.Query().Get("code"), verifier
}

func callToken(mux *http.ServeMux, q url.Values, goodAuth bool) (int, map[string]any) {
	req := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(q.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pass := testClient
	if !goodAuth {
		pass = "wrong"
	}
	req.SetBasicAuth(oauthClientID, pass)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	payload := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &payload)
	return w.Code, payload
}
func bearer(o *oauthState, token string) int {
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if o.authorized(w, req) {
		return 200
	}
	return w.Code
}

func TestOAuthHTTPMemory(t *testing.T) { runOAuthHTTP(t, "") }
func TestOAuthHTTPPostgresReconnect(t *testing.T) {
	dsn := os.Getenv("OAUTH_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OAUTH_TEST_DATABASE_URL not set")
	}
	runOAuthHTTP(t, dsn)
}
func runOAuthHTTP(t *testing.T, dsn string) {
	t.Setenv("OAUTH_CLIENT_SECRET", testClient)
	t.Setenv("OAUTH_APPROVAL_SECRET", testApproval)
	t.Setenv("OAUTH_DATABASE_URL", dsn)
	newInstance := func() (*http.ServeMux, *oauthState) {
		mux := http.NewServeMux()
		return mux, configureOAuth(mux, "unrelated-agent", "legacy")
	}
	mux, o := newInstance()
	var issued []string
	defer func() {
		if o.tokenStore != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			for _, v := range issued {
				_, _ = o.tokenStore.db.ExecContext(ctx, "DELETE FROM relay_oauth.tokens WHERE token_hash=$1", tokenHash(v))
			}
			o.tokenStore.db.Close()
		}
	}()
	if code := bearer(o, strings.Repeat("0", 64)); code != 401 {
		t.Fatalf("invented token: %d", code)
	}
	for _, redirect := range []string{oauthRedirect, claudeOAuthRedirect} {
		code, verifier := issueCode(t, mux, redirect)
		q := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirect}}
		if status, _ := callToken(mux, q, false); status != 401 {
			t.Fatalf("unexpected client status %d", status)
		}
		q.Set("code_verifier", strings.Repeat("X", 48))
		if status, _ := callToken(mux, q, true); status != 400 {
			t.Fatalf("wrong PKCE status %d", status)
		}
		q.Set("code_verifier", verifier)
		status, body := callToken(mux, q, true)
		if status != 200 {
			t.Fatalf("code exchange status %d", status)
		}
		a, r := body["access_token"].(string), body["refresh_token"].(string)
		issued = append(issued, a, r)
		if status, _ := callToken(mux, q, true); status != 400 {
			t.Fatalf("code replay status %d", status)
		}
		if bearer(o, r) != 401 || bearer(o, a) != 200 {
			t.Fatal("access and refresh token types not enforced")
		}
		if dsn != "" {
			o.tokenStore.db.Close()
			mux, o = newInstance()
			if bearer(o, a) != 200 {
				t.Fatal("access token lost after reconnect")
			}
		}
		refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {r}}
		type result struct {
			status  int
			payload map[string]any
		}
		results := make(chan result, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); s, b := callToken(mux, refresh, true); results <- result{s, b} }()
		}
		wg.Wait()
		close(results)
		var win int
		for x := range results {
			if x.status == 200 {
				win++
				newAccess := x.payload["access_token"].(string)
				newRefresh := x.payload["refresh_token"].(string)
				issued = append(issued, newAccess, newRefresh)
				if bearer(o, newAccess) != 200 || newRefresh == r {
					t.Fatal("replacement pair invalid")
				}
			} else if x.status != 400 || x.payload["error"] != "invalid_grant" {
				t.Fatalf("refresh loser got %d", x.status)
			}
		}
		if win != 1 {
			t.Fatalf("expected one refresh winner, got %d", win)
		}
		if status, _ := callToken(mux, refresh, true); status != 400 {
			t.Fatalf("spent refresh token status %d", status)
		}
	}
	if o.tokenStore != nil {
		ctx := context.Background()
		past := time.Now().Add(-8 * 24 * time.Hour)
		a, r := randomToken(), randomToken()
		issued = append(issued, a, r)
		if err := o.tokenStore.issue(ctx, "", tokenHash(a), tokenHash(r), past); err != nil {
			t.Fatal("setting expired fixture failed")
		}
		if bearer(o, a) != 401 {
			t.Fatal("expired access accepted")
		}
		if status, _ := callToken(mux, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {r}}, true); status != 400 {
			t.Fatalf("expired refresh status %d", status)
		}
		o.tokenStore.db.Close()
		if bearer(o, strings.Repeat("0", 64)) != 503 {
			t.Fatal("database outage must not report invalid token")
		}
		mux, o = newInstance()
	}
}
