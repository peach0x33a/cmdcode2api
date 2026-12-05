package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// TestWebOAuthCallbackFlow walks the full custom-callback OAuth flow: start
// with a browser-reachable callback URL, deliver the credential through the
// public callback endpoint, and observe the account appear.
func TestWebOAuthCallbackFlow(t *testing.T) {
	srv, pool, _, cfg, _, _ := newAdminTestEnv(t)
	t.Cleanup(func() {
		webOAuthMu.Lock()
		webOAuthFlow = nil
		webOAuthMu.Unlock()
	})

	callback := "http://my-server.example:11434/admin/api/oauth/callback"
	resp, payload := adminRequest(t, srv, "POST", "/admin/api/oauth/start", "admin-pass-123",
		map[string]any{"callback_url": callback})
	if resp.StatusCode != 200 {
		t.Fatalf("start status = %d: %v", resp.StatusCode, payload)
	}
	authURL := payload["auth_url"].(string)
	if !strings.HasPrefix(authURL, studioBaseURL+"/studio/auth/cli") || !strings.Contains(authURL, url.QueryEscape(callback)) {
		t.Fatalf("auth url = %q", authURL)
	}

	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	state := parsed.Query().Get("state")
	if state == "" {
		t.Fatalf("auth url carries no state: %q", authURL)
	}

	// Wrong state is rejected and leaves the flow pending.
	bad := strings.Replace(state, state[:4], "zzzz", 1)
	ccPost := func(state string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", srv.URL+"/admin/api/oauth/callback",
			strings.NewReader(`{"apiKey":"cc-oauth-key","state":"`+state+`","userName":"dev@example.com","keyName":"cli"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}

	if code, _ := ccPost(bad); code != http.StatusBadRequest {
		t.Fatalf("bad state status = %d, want 400", code)
	}

	code, body := ccPost(state)
	if code != 200 || body["success"] != true {
		t.Fatalf("callback = %d %v", code, body)
	}

	_, payload = adminRequest(t, srv, "GET", "/admin/api/oauth/status", "admin-pass-123", nil)
	if payload["state"] != "success" {
		t.Fatalf("status = %v, want success", payload)
	}
	if payload["account_name"] != "dev@example.com" {
		t.Fatalf("account_name = %v (OAuth accounts take the user name)", payload["account_name"])
	}
	if pool.Get(accountID("cc-oauth-key")) == nil {
		t.Fatal("account not in pool")
	}

	saved := loadConfigForTest(t)
	if len(saved.CommandCode.Accounts) != 1 || saved.CommandCode.Accounts[0].APIKey != "cc-oauth-key" {
		t.Fatalf("persisted accounts = %+v", saved.CommandCode.Accounts)
	}
	_ = cfg

	// A flow that is no longer pending rejects further callbacks.
	if code, _ := ccPost(state); code != http.StatusBadRequest {
		t.Fatalf("post-completion callback status = %d, want 400", code)
	}

	// Cancel a pending flow via the API.
	resp, _ = adminRequest(t, srv, "POST", "/admin/api/oauth/start", "admin-pass-123",
		map[string]any{"callback_url": callback})
	if resp.StatusCode != 200 {
		t.Fatalf("second start status = %d", resp.StatusCode)
	}
	resp, _ = adminRequest(t, srv, "POST", "/admin/api/oauth/cancel", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("cancel status = %d", resp.StatusCode)
	}
	_, payload = adminRequest(t, srv, "GET", "/admin/api/oauth/status", "admin-pass-123", nil)
	if payload["state"] != "failed" {
		t.Fatalf("status after cancel = %v, want failed", payload)
	}
}

// The callback endpoint must not be reachable through the admin-auth wrapper
// with an invalid password but must stay public without one (state is the
// proof), which the routing handles by registering a more specific pattern.
func TestWebOAuthCallbackIsStateProtected(t *testing.T) {
	srv, _, _, _, _, _ := newAdminTestEnv(t)
	t.Cleanup(func() {
		webOAuthMu.Lock()
		webOAuthFlow = nil
		webOAuthMu.Unlock()
	})

	// No flow started: callback reports no pending flow, without auth.
	req, _ := http.NewRequest("POST", srv.URL+"/admin/api/oauth/callback",
		strings.NewReader(`{"apiKey":"x","state":"y"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (no pending flow)", resp.StatusCode)
	}
}

// TestParseCallbackURLExtractsRedirectParams covers the redirect-mode payload a
// user copies out of the browser: the credential rides in the query string.
func TestParseCallbackURLExtractsRedirectParams(t *testing.T) {
	cb, err := ParseCallbackURL("http://127.0.0.1:5959/callback?apiKey=user_abc&state=st1&userId=u1&userName=dev%40example.com&keyName=cli")
	if err != nil {
		t.Fatalf("ParseCallbackURL: %v", err)
	}
	if cb.APIKey != "user_abc" || cb.State != "st1" || cb.UserName != "dev@example.com" || cb.KeyName != "cli" {
		t.Fatalf("parsed = %+v", cb)
	}

	// The auth URL is a common paste mistake; the error must name it.
	if _, err := ParseCallbackURL(studioBaseURL + "/studio/auth/cli?callback=http%3A%2F%2Flocalhost%3A5959%2Fcallback&state=st1"); err == nil {
		t.Fatal("pasting the auth URL should be rejected")
	}

	// A denial carries no credential and must surface as a failure.
	if _, err := ParseCallbackURL("http://127.0.0.1:5959/callback?error=access_denied&error_description=Denied&state=st1"); err == nil {
		t.Fatal("denied callback should be rejected")
	}

	// Missing credential fields.
	if _, err := ParseCallbackURL("http://127.0.0.1:5959/callback?state=st1"); err == nil {
		t.Fatal("missing apiKey should be rejected")
	}
	if _, err := ParseCallbackURL("   "); err == nil {
		t.Fatal("blank input should be rejected")
	}
}

// TestWebOAuthCompleteFromPastedLink walks the pasted-link path end to end:
// start a flow, hand the redirect URL to /complete, and observe the account.
func TestWebOAuthCompleteFromPastedLink(t *testing.T) {
	srv, pool, _, _, _, _ := newAdminTestEnv(t)
	t.Cleanup(func() {
		webOAuthMu.Lock()
		webOAuthFlow = nil
		webOAuthMu.Unlock()
	})

	_, payload := adminRequest(t, srv, "POST", "/admin/api/oauth/start", "admin-pass-123", map[string]any{})
	authURL := payload["auth_url"].(string)
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	state := parsed.Query().Get("state")

	redirect := "http://127.0.0.1:5959/callback?apiKey=user_pasted&state=" + url.QueryEscape(state) +
		"&userId=u9&userName=pasted%40example.com&keyName=cli"

	// A forged state must not inject an account.
	resp, body := adminRequest(t, srv, "POST", "/admin/api/oauth/complete", "admin-pass-123",
		map[string]any{"callback_url": "http://127.0.0.1:5959/callback?apiKey=user_bad&state=wrong&userName=x"})
	if resp.StatusCode != 400 {
		t.Fatalf("forged state status = %d: %v", resp.StatusCode, body)
	}
	if pool.Get(accountID("user_bad")) != nil {
		t.Fatal("forged state must not add an account")
	}

	// The real redirect URL completes the flow and adds the account.
	resp, body = adminRequest(t, srv, "POST", "/admin/api/oauth/complete", "admin-pass-123",
		map[string]any{"callback_url": redirect})
	if resp.StatusCode != 200 {
		t.Fatalf("complete status = %d: %v", resp.StatusCode, body)
	}
	if body["state"] != "success" || body["account_name"] != "pasted@example.com" {
		t.Fatalf("complete = %v", body)
	}
	if pool.Get(accountID("user_pasted")) == nil {
		t.Fatal("account not in pool after paste")
	}

	saved := loadConfigForTest(t)
	found := false
	for _, a := range saved.CommandCode.Accounts {
		if a.APIKey == "user_pasted" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pasted account was not persisted: %+v", saved.CommandCode.Accounts)
	}

	// The single-use link cannot be replayed.
	if resp, _ := adminRequest(t, srv, "POST", "/admin/api/oauth/complete", "admin-pass-123",
		map[string]any{"callback_url": redirect}); resp.StatusCode != 400 {
		t.Fatalf("replayed link status = %d, want 400", resp.StatusCode)
	}
}

func TestBuildAuthURLHardening(t *testing.T) {
	t.Chdir(t.TempDir())

	flow, err := StartOAuthFlow(OAuthOptions{})
	if err != nil {
		t.Fatalf("StartOAuthFlow: %v", err)
	}
	t.Cleanup(flow.Cancel)

	wantCallback := fmt.Sprintf("http://127.0.0.1:%d/callback", flow.Port)
	if flow.CallbackURL != wantCallback {
		t.Fatalf("CallbackURL = %q, want %q", flow.CallbackURL, wantCallback)
	}

	parsed, err := url.Parse(flow.AuthURL)
	if err != nil {
		t.Fatalf("parse AuthURL: %v", err)
	}
	q := parsed.Query()
	if q.Get("callback") != wantCallback {
		t.Fatalf("auth url callback = %q, want %q", q.Get("callback"), wantCallback)
	}
	if q.Get("state") != flow.State {
		t.Fatalf("auth url state = %q, want %q", q.Get("state"), flow.State)
	}
	if q.Get("mode") != "redirect" {
		t.Fatalf("auth url mode = %q, want redirect", q.Get("mode"))
	}

	// Verify state with special characters is URL-escaped rather than raw.
	raw := buildAuthURL("http://127.0.0.1:5959/callback", "abc+/=")
	if !strings.Contains(raw, "state=abc%2B%2F%3D") || !strings.Contains(raw, "&mode=redirect") {
		t.Fatalf("buildAuthURL = %q", raw)
	}
}

func TestLocalOAuthCallbackJSONStateBodyLimitAndCleanup(t *testing.T) {
	t.Chdir(t.TempDir())

	flow, err := StartOAuthFlow(OAuthOptions{})
	if err != nil {
		t.Fatalf("StartOAuthFlow: %v", err)
	}
	t.Cleanup(flow.Cancel)

	// Scratch files exist while flow is pending.
	if _, err := os.Stat(".oauth_state"); err != nil {
		t.Fatalf("expected .oauth_state while pending: %v", err)
	}
	if _, err := os.Stat(".oauth_url"); err != nil {
		t.Fatalf("expected .oauth_url while pending: %v", err)
	}

	// Oversized body (> 10 KiB) is rejected with 413.
	oversized := `{"apiKey":"` + strings.Repeat("x", 11*1024) + `","state":"` + flow.State + `"}`
	resp, err := http.Post(flow.CallbackURL, "application/json", strings.NewReader(oversized))
	if err != nil {
		t.Fatalf("post oversized: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", resp.StatusCode)
	}

	// State mismatch returns HTTP 403 before returning 200 and leaves flow pending.
	badPayload := fmt.Sprintf(`{"apiKey":"cc-key","state":"wrong-state-%s"}`, flow.State)
	resp, err = http.Post(flow.CallbackURL, "application/json", strings.NewReader(badPayload))
	if err != nil {
		t.Fatalf("post bad state: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad state status = %d, want 403", resp.StatusCode)
	}
	if flow.StateName() != "pending" {
		t.Fatalf("flow state = %q after 403, want pending", flow.StateName())
	}

	// Valid JSON POST succeeds with 200 {"success":true} and Wait cleans up scratch files.
	waitDone := make(chan oauthCallback, 1)
	waitErr := make(chan error, 1)
	go func() {
		cb, err := flow.Wait(5 * time.Second)
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- cb
	}()

	goodPayload, _ := json.Marshal(map[string]string{
		"apiKey":   "cc-json-key",
		"state":    flow.State,
		"userId":   "u-json",
		"userName": "json@example.com",
		"keyName":  "cli-json",
	})
	resp, err = http.Post(flow.CallbackURL, "application/json", strings.NewReader(string(goodPayload)))
	if err != nil {
		t.Fatalf("post valid json: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid json status = %d, want 200", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode json response: %v", err)
	}
	if body["success"] != true {
		t.Fatalf("response body = %v, want success:true", body)
	}

	select {
	case err := <-waitErr:
		t.Fatalf("flow.Wait failed: %v", err)
	case cb := <-waitDone:
		if cb.APIKey != "cc-json-key" || cb.UserName != "json@example.com" {
			t.Fatalf("callback = %+v", cb)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for flow.Wait")
	}

	if _, err := os.Stat(".oauth_state"); !os.IsNotExist(err) {
		t.Fatalf("expected .oauth_state to be removed, err=%v", err)
	}
	if _, err := os.Stat(".oauth_url"); !os.IsNotExist(err) {
		t.Fatalf("expected .oauth_url to be removed, err=%v", err)
	}
}

func TestLocalOAuthCallbackFormURLEncodedRedirectAndCompletePage(t *testing.T) {
	t.Chdir(t.TempDir())

	flow, err := StartOAuthFlow(OAuthOptions{})
	if err != nil {
		t.Fatalf("StartOAuthFlow: %v", err)
	}
	t.Cleanup(flow.Cancel)

	// State mismatch on form POST returns 403.
	badForm := url.Values{
		"apiKey": {"cc-form-key"},
		"state":  {"tampered-state"},
	}
	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noRedirectClient.PostForm(flow.CallbackURL, badForm)
	if err != nil {
		t.Fatalf("post bad form: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad form state status = %d, want 403", resp.StatusCode)
	}

	// Valid form POST redirects 303 See Other to /callback/complete and serves HTML page.
	waitDone := make(chan oauthCallback, 1)
	waitErr := make(chan error, 1)
	go func() {
		cb, err := flow.Wait(5 * time.Second)
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- cb
	}()

	form := url.Values{
		"apiKey":   {"cc-form-key"},
		"state":    {flow.State},
		"userId":   {"u-form"},
		"userName": {"form@example.com"},
		"keyName":  {"cli-form"},
	}
	resp, err = noRedirectClient.PostForm(flow.CallbackURL, form)
	if err != nil {
		t.Fatalf("post valid form: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("form POST status = %d, want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc != "/callback/complete" {
		t.Fatalf("Location = %q, want /callback/complete", loc)
	}

	completeURL := fmt.Sprintf("http://127.0.0.1:%d%s", flow.Port, loc)
	completeResp, err := http.Get(completeURL)
	if err != nil {
		t.Fatalf("GET /callback/complete: %v", err)
	}
	htmlBytes, _ := io.ReadAll(completeResp.Body)
	completeResp.Body.Close()
	if completeResp.StatusCode != http.StatusOK {
		t.Fatalf("complete status = %d, want 200", completeResp.StatusCode)
	}
	if !strings.Contains(completeResp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("complete Content-Type = %q, want text/html", completeResp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(htmlBytes), "Authorization Complete") {
		t.Fatalf("unexpected complete HTML: %s", string(htmlBytes))
	}

	select {
	case err := <-waitErr:
		t.Fatalf("flow.Wait failed: %v", err)
	case cb := <-waitDone:
		if cb.APIKey != "cc-form-key" || cb.UserID != "u-form" || cb.UserName != "form@example.com" || cb.KeyName != "cli-form" {
			t.Fatalf("callback = %+v", cb)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for flow.Wait")
	}

	if _, err := os.Stat(".oauth_state"); !os.IsNotExist(err) {
		t.Fatalf("expected .oauth_state to be removed, err=%v", err)
	}
	if _, err := os.Stat(".oauth_url"); !os.IsNotExist(err) {
		t.Fatalf("expected .oauth_url to be removed, err=%v", err)
	}
}

func TestLocalOAuthCallbackFormErrorAndCancelCleanup(t *testing.T) {
	t.Run("form error payload cancels flow and cleans up", func(t *testing.T) {
		t.Chdir(t.TempDir())

		flow, err := StartOAuthFlow(OAuthOptions{})
		if err != nil {
			t.Fatalf("StartOAuthFlow: %v", err)
		}
		t.Cleanup(flow.Cancel)

		waitErr := make(chan error, 1)
		go func() {
			_, err := flow.Wait(5 * time.Second)
			waitErr <- err
		}()

		resp, err := http.PostForm(flow.CallbackURL, url.Values{
			"error": {"access_denied"},
			"state": {flow.State},
		})
		if err != nil {
			t.Fatalf("post error form: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		select {
		case err := <-waitErr:
			if err == nil || !strings.Contains(err.Error(), "access_denied") {
				t.Fatalf("Wait err = %v, want access_denied", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for error")
		}

		if _, err := os.Stat(".oauth_state"); !os.IsNotExist(err) {
			t.Fatalf("expected .oauth_state removed, err=%v", err)
		}
		if _, err := os.Stat(".oauth_url"); !os.IsNotExist(err) {
			t.Fatalf("expected .oauth_url removed, err=%v", err)
		}
	})

	t.Run("Cancel cleans up scratch files", func(t *testing.T) {
		t.Chdir(t.TempDir())

		flow, err := StartOAuthFlow(OAuthOptions{})
		if err != nil {
			t.Fatalf("StartOAuthFlow: %v", err)
		}
		if _, err := os.Stat(".oauth_state"); err != nil {
			t.Fatalf("expected .oauth_state before cancel: %v", err)
		}
		flow.Cancel()
		if _, err := os.Stat(".oauth_state"); !os.IsNotExist(err) {
			t.Fatalf("expected .oauth_state removed after cancel, err=%v", err)
		}
		if _, err := os.Stat(".oauth_url"); !os.IsNotExist(err) {
			t.Fatalf("expected .oauth_url removed after cancel, err=%v", err)
		}
	})
}
