package app

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	oauthPortStart            = 5959
	oauthPortRange            = 10
	studioBaseURL             = "https://commandcode.ai"
	oauthTimeout              = 10 * time.Minute
	maxOAuthCallbackBodyBytes = 10 * 1024
)

type oauthCallback struct {
	APIKey   string `json:"apiKey"`
	State    string `json:"state"`
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
	KeyName  string `json:"keyName"`
	Error    string `json:"error,omitempty"`
}

type OAuthOptions struct {
	CallbackURL string
	// NoLocalListener skips the 127.0.0.1 callback server. Use when the
	// callback is delivered through another endpoint (e.g. the WebUI's own
	// /admin/api/oauth/callback), which then must call flow.deliver.
	NoLocalListener bool
}

// OAuthFlow is a running OAuth authorization. The CLI blocks on Wait; the
// WebUI polls State until it leaves "pending". All methods are safe for
// concurrent use.
type OAuthFlow struct {
	AuthURL     string
	CallbackURL string
	Port        int
	State       string

	server         *http.Server // nil in NoLocalListener mode
	noListener     bool
	resultCh       chan oauthCallback
	errCh          chan error
	done           chan struct{}
	closeOnce      sync.Once
	completeCh     chan struct{}
	completeOnce   sync.Once
	cancelCh       chan struct{}
	cancelOnce     sync.Once
	redirectIssued atomic.Bool
	canceled       atomic.Bool

	mu       sync.Mutex
	accepted bool
	result   *oauthCallback
	err      error
}

// generateState 生成随机 state token 防 CSRF
func generateState() (string, error) {
	state, err := randomHex(32)
	if err != nil {
		return "", fmt.Errorf("generate oauth state: %w", err)
	}
	return base64.URLEncoding.EncodeToString([]byte(state)), nil
}

// StartOAuthFlow starts the OAuth flow and returns a handle for awaiting the
// authorization result. Unless NoLocalListener is set, it also starts the
// 127.0.0.1 callback server; the caller must eventually Wait or Cancel the
// flow so the listener is released.
func StartOAuthFlow(opts OAuthOptions) (*OAuthFlow, error) {
	if opts.CallbackURL != "" {
		if err := validateCallbackURL(opts.CallbackURL); err != nil {
			return nil, err
		}
	}

	if opts.NoLocalListener {
		return newOAuthFlow(opts, nil)
	}

	listenHost := "127.0.0.1"
	listenPort := oauthPortStart

	listener, err := net.Listen("tcp", fmt.Sprintf("%s:%d", listenHost, listenPort))
	if err != nil {
		// 尝试下一个端口
		for port := oauthPortStart + 1; port < oauthPortStart+oauthPortRange; port++ {
			listener, err = net.Listen("tcp", fmt.Sprintf("%s:%d", listenHost, port))
			if err == nil {
				listenPort = port
				break
			}
		}
		if err != nil {
			return nil, fmt.Errorf("start callback server: %w", err)
		}
	}

	flow, err := newOAuthFlow(opts, nil)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	flow.Port = listener.Addr().(*net.TCPAddr).Port
	flow.CallbackURL = opts.CallbackURL
	if flow.CallbackURL == "" {
		flow.CallbackURL = fmt.Sprintf("http://127.0.0.1:%d/callback", flow.Port)
	}
	flow.AuthURL = buildAuthURL(flow.CallbackURL, flow.State)

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", handleLocalOAuthCallback(flow))
	mux.HandleFunc("/callback/complete", handleLocalOAuthComplete(flow))

	server := &http.Server{Handler: mux}
	server.SetKeepAlivesEnabled(false)
	flow.server = server

	if err := flow.writeScratchFiles(); err != nil {
		_ = listener.Close()
		flow.finish(err)
		return nil, err
	}
	go func() {
		_ = server.Serve(listener) // server 被关闭是正常的
	}()
	return flow, nil
}

// newOAuthFlow builds the flow shared state. The listener server is optional
// (NoLocalListener mode delivers via flow.deliver instead).
func newOAuthFlow(opts OAuthOptions, server *http.Server) (*OAuthFlow, error) {
	state, err := generateState()
	if err != nil {
		return nil, err
	}
	flow := &OAuthFlow{
		State:      state,
		server:     server,
		resultCh:   make(chan oauthCallback, 1),
		errCh:      make(chan error, 1),
		done:       make(chan struct{}),
		completeCh: make(chan struct{}),
		cancelCh:   make(chan struct{}),
		noListener: opts.NoLocalListener,
	}
	if opts.CallbackURL != "" {
		flow.CallbackURL = opts.CallbackURL
		flow.AuthURL = buildAuthURL(opts.CallbackURL, state)
		if writeErr := flow.writeScratchFiles(); writeErr != nil {
			cleanupOAuthScratchFiles()
			return nil, writeErr
		}
	}
	return flow, nil
}

func buildAuthURL(callbackURL, state string) string {
	return fmt.Sprintf("%s/studio/auth/cli?callback=%s&state=%s&mode=redirect",
		studioBaseURL, url.QueryEscape(callbackURL), url.QueryEscape(state))
}

func handleLocalOAuthCallback(flow *OAuthFlow) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// CORS
		w.Header().Set("Access-Control-Allow-Origin", "https://commandcode.ai")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if r.Method != http.MethodPost {
			writeOAuthCallbackJSON(w, http.StatusMethodNotAllowed, map[string]any{
				"success": false,
				"error":   "method not allowed",
			})
			return
		}

		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxOAuthCallbackBodyBytes+1))
		if err != nil {
			writeOAuthCallbackJSON(w, http.StatusBadRequest, map[string]any{
				"success": false,
				"error":   "failed to read request body",
			})
			return
		}
		if len(bodyBytes) > maxOAuthCallbackBodyBytes {
			writeOAuthCallbackJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
				"success": false,
				"error":   "request body too large",
			})
			return
		}

		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		isForm := mediaType == "application/x-www-form-urlencoded"

		var cb oauthCallback
		if isForm {
			vals, err := url.ParseQuery(string(bodyBytes))
			if err != nil {
				writeOAuthCallbackJSON(w, http.StatusBadRequest, map[string]any{
					"success": false,
					"error":   "invalid form payload",
				})
				return
			}
			cb = oauthCallback{
				APIKey:   vals.Get("apiKey"),
				State:    vals.Get("state"),
				UserID:   vals.Get("userId"),
				UserName: vals.Get("userName"),
				KeyName:  vals.Get("keyName"),
				Error:    vals.Get("error"),
			}
		} else {
			if err := json.Unmarshal(bodyBytes, &cb); err != nil {
				writeOAuthCallbackJSON(w, http.StatusBadRequest, map[string]any{
					"success": false,
					"error":   "invalid JSON",
				})
				return
			}
		}

		if cb.Error == "" {
			cb.Error = r.URL.Query().Get("error")
		}
		if cb.Error != "" {
			if cb.State == "" {
				cb.State = r.URL.Query().Get("state")
			}
			if cb.State != "" && subtle.ConstantTimeCompare([]byte(cb.State), []byte(flow.State)) != 1 {
				writeOAuthCallbackJSON(w, http.StatusForbidden, map[string]any{
					"success": false,
					"error":   "state token mismatch",
				})
				return
			}
			if !flow.claimCallback() {
				writeOAuthCallbackJSON(w, http.StatusBadRequest, map[string]any{
					"success": false,
					"error":   "OAuth flow is no longer pending",
				})
				return
			}
			if isForm {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>Authorization Canceled</title></head><body><h1>Authorization Canceled</h1><p>You may close this window.</p></body></html>")
			} else {
				writeOAuthCallbackJSON(w, http.StatusOK, map[string]any{"success": true})
			}
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case flow.errCh <- fmt.Errorf("authorization canceled: %s", cb.Error):
			default:
			}
			return
		}

		if cb.State == "" {
			writeOAuthCallbackJSON(w, http.StatusBadRequest, map[string]any{
				"success": false,
				"error":   "api_key and state are required",
			})
			return
		}
		if subtle.ConstantTimeCompare([]byte(cb.State), []byte(flow.State)) != 1 {
			writeOAuthCallbackJSON(w, http.StatusForbidden, map[string]any{
				"success": false,
				"error":   "state token mismatch",
			})
			return
		}
		if cb.APIKey == "" {
			writeOAuthCallbackJSON(w, http.StatusBadRequest, map[string]any{
				"success": false,
				"error":   "api_key and state are required",
			})
			return
		}
		if !flow.claimCallback() {
			writeOAuthCallbackJSON(w, http.StatusBadRequest, map[string]any{
				"success": false,
				"error":   "OAuth flow is no longer pending",
			})
			return
		}

		if isForm {
			flow.redirectIssued.Store(true)
			http.Redirect(w, r, "/callback/complete", http.StatusSeeOther)
		} else {
			writeOAuthCallbackJSON(w, http.StatusOK, map[string]any{"success": true})
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}

		select {
		case flow.resultCh <- cb:
		default:
		}
	}
}

func handleLocalOAuthComplete(flow *OAuthFlow) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>Command Code OAuth Complete</title></head><body><h1>Authorization Complete</h1><p>You may close this window and return to the terminal.</p></body></html>")
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		flow.markCompletePageServed()
	}
}

func writeOAuthCallbackJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// writeScratchFiles persists the URL/state for background CLI runs.
func (f *OAuthFlow) writeScratchFiles() error {
	if err := os.WriteFile(".oauth_state", []byte(f.State), 0600); err != nil {
		return fmt.Errorf("write oauth state: %w", err)
	}
	if f.AuthURL == "" {
		return nil
	}
	if err := os.WriteFile(".oauth_url", []byte(f.AuthURL), 0600); err != nil {
		return fmt.Errorf("write oauth url: %w", err)
	}
	return nil
}

// deliver accepts a callback payload from an external transport (the WebUI
// callback endpoint). It mirrors the state check the local server relies on.
func (f *OAuthFlow) deliver(cb oauthCallback) error {
	select {
	case <-f.done:
		return fmt.Errorf("OAuth flow is no longer pending")
	default:
	}
	if cb.State != f.State {
		return fmt.Errorf("state token mismatch (possible tampering)")
	}
	f.mu.Lock()
	f.result = &cb
	f.mu.Unlock()
	f.finish(nil)
	select {
	case f.resultCh <- cb:
	default:
	}
	return nil
}

// Wait blocks until the flow succeeds, fails, or times out.
func (f *OAuthFlow) Wait(timeout time.Duration) (oauthCallback, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case cb := <-f.resultCh:
		if cb.State != f.State {
			err := fmt.Errorf("state token mismatch (possible tampering)")
			f.finish(err)
			return oauthCallback{}, err
		}
		f.mu.Lock()
		f.result = &cb
		f.mu.Unlock()
		f.finish(nil)
		return cb, nil
	case err := <-f.errCh:
		f.finish(err)
		return oauthCallback{}, err
	case <-timer.C:
		err := fmt.Errorf("OAuth timed out after %s", timeout)
		f.finish(err)
		return oauthCallback{}, err
	}
}

// Cancel aborts a pending flow. It is safe to call at any time.
func (f *OAuthFlow) Cancel() {
	f.canceled.Store(true)
	f.cancelOnce.Do(func() {
		close(f.cancelCh)
	})
	select {
	case f.errCh <- fmt.Errorf("OAuth flow canceled"):
	default:
	}
	f.finish(nil)
}

func (f *OAuthFlow) claimCallback() bool {
	select {
	case <-f.done:
		return false
	default:
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.accepted {
		return false
	}
	f.accepted = true
	return true
}

func (f *OAuthFlow) markCompletePageServed() {
	f.completeOnce.Do(func() {
		close(f.completeCh)
	})
}

// finish marks the flow complete exactly once and releases the listener.
func (f *OAuthFlow) finish(err error) {
	if err != nil {
		f.mu.Lock()
		if f.err == nil {
			f.err = err
		}
		f.mu.Unlock()
	}
	f.closeOnce.Do(func() {
		close(f.done)
		cleanupOAuthScratchFiles()
		if f.server != nil {
			if f.redirectIssued.Load() && err == nil && !f.canceled.Load() {
				go func() {
					select {
					case <-f.completeCh:
					case <-f.cancelCh:
					case <-time.After(2 * time.Second):
					}
					f.shutdownServer()
				}()
			} else {
				f.shutdownServer()
			}
		}
	})
}

func (f *OAuthFlow) shutdownServer() {
	if f.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := f.server.Shutdown(ctx); err != nil {
		_ = f.server.Close()
	}
}

func cleanupOAuthScratchFiles() {
	_ = os.Remove(".oauth_state")
	_ = os.Remove(".oauth_url")
}

// State returns "pending", "success", or "failed" without blocking.
func (f *OAuthFlow) StateName() string {
	select {
	case <-f.done:
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.err != nil {
			return "failed"
		}
		return "success"
	default:
		return "pending"
	}
}

// Result returns the callback payload once the state is "success".
func (f *OAuthFlow) Result() (oauthCallback, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.result == nil {
		return oauthCallback{}, false
	}
	return *f.result, true
}

// Err returns the failure reason once the state is "failed".
func (f *OAuthFlow) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// displayName picks the human label for an OAuth-authorized account: the
// logged-in user's account name first, then the key's name.
func (cb oauthCallback) displayName() string {
	if name := strings.TrimSpace(cb.UserName); name != "" {
		return name
	}
	return strings.TrimSpace(cb.KeyName)
}

// runOAuth runs the CLI flow: start, print instructions, wait.
func runOAuth(opts OAuthOptions) (oauthCallback, error) {
	flow, err := StartOAuthFlow(opts)
	if err != nil {
		return oauthCallback{}, err
	}

	log.Printf("waiting for Command Code OAuth callback on http://127.0.0.1:%d/callback", flow.Port)

	fmt.Printf(`Command Code OAuth

Open this URL in your browser:
  %s

Callback URL:
  %s

If this is running on a remote server, make sure that callback URL reaches:
  http://127.0.0.1:%d/callback

Waiting for authorization, timeout: %s

`, flow.AuthURL, flow.CallbackURL, flow.Port, oauthTimeout)

	cb, err := flow.Wait(oauthTimeout)
	if err != nil {
		return oauthCallback{}, err
	}
	log.Printf("✓ OAuth success: user %s, key %s", cb.UserName, cb.KeyName)
	return cb, nil
}

// ParseCallbackURL reads a callback payload out of the URL the browser was
// redirected to. Command Code's redirect mode delivers the credential as
// query parameters (?apiKey=…&state=…&userId=…&userName=…&keyName=…), which is
// what a user copies out of the address bar when their browser cannot reach
// the server's 127.0.0.1 listener. The payload is extracted locally: the
// gateway never fetches the pasted URL, so an attacker-supplied link cannot
// turn this into a request forgery, and the state check below still applies.
//
// Messages are English sources so i18n.Message can localize them; this
// function has no request context of its own.
func ParseCallbackURL(rawURL string) (oauthCallback, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return oauthCallback{}, fmt.Errorf("callback link is required")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return oauthCallback{}, fmt.Errorf("parse callback link: %w", err)
	}
	q := parsed.Query()

	// The auth URL is the page that leads to the callback; pasting it by
	// mistake is common, so name the problem precisely.
	if q.Get("callback") != "" && q.Get("apiKey") == "" {
		return oauthCallback{}, fmt.Errorf("that is the authorization link, not the callback link: finish authorizing in the browser, then copy the link from the address bar")
	}
	if errMsg := q.Get("error"); errMsg != "" {
		desc := q.Get("error_description")
		if desc == "" {
			desc = errMsg
		}
		return oauthCallback{}, fmt.Errorf("authorization denied: %s", desc)
	}

	cb := oauthCallback{
		APIKey:   q.Get("apiKey"),
		State:    q.Get("state"),
		UserID:   q.Get("userId"),
		UserName: q.Get("userName"),
		KeyName:  q.Get("keyName"),
	}
	if cb.APIKey == "" || cb.State == "" {
		return oauthCallback{}, fmt.Errorf("the link is missing apiKey / state: copy the full link from the address bar after the redirect")
	}
	return cb, nil
}

func validateCallbackURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse oauth callback url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("oauth callback url must use http or https")
	}
	if parsed.Hostname() == "" {
		return fmt.Errorf("oauth callback url must include a host")
	}
	if !strings.HasSuffix(parsed.Path, "/callback") {
		return fmt.Errorf("oauth callback url path must end with /callback")
	}
	return nil
}
