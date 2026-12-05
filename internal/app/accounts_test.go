package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func poolWithKeys(keys ...string) *AccountPool {
	list := make([]AccountConfig, 0, len(keys))
	for i, key := range keys {
		list = append(list, AccountConfig{Name: fmt.Sprintf("acct-%d", i), APIKey: key})
	}
	return NewAccountPool(list)
}

func chatRequestForTest() *ChatRequest {
	return &ChatRequest{
		Model:    "test-model",
		Messages: []Message{{Role: "user", Content: TextContent("hello")}},
	}
}

func TestAccountPoolRoundRobin(t *testing.T) {
	pool := poolWithKeys("key-a", "key-b", "key-c")
	var order []string
	for i := 0; i < 6; i++ {
		acct := pool.Acquire()
		if acct == nil {
			t.Fatalf("Acquire() = nil at %d", i)
		}
		order = append(order, acct.APIKey)
	}
	want := []string{"key-a", "key-b", "key-c", "key-a", "key-b", "key-c"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("rotation order = %v, want %v", order, want)
		}
	}
}

func TestAccountPauseBelowCredits(t *testing.T) {
	pool := NewAccountPool([]AccountConfig{{Name: "main", APIKey: "key-a", PauseBelowCredits: 5}})
	acct := pool.Get(accountID("key-a"))
	if acct == nil {
		t.Fatal("account missing")
	}

	// At the floor the account parks: Acquire must skip it.
	acct.ApplyQuotaThreshold(floatPtr(5))
	if !acct.Paused() {
		t.Fatal("account not paused at the threshold")
	}
	if got := pool.Acquire(); got != nil {
		t.Fatalf("Acquire() = %v, want nil for a paused pool", got)
	}
	if n := pool.PausedCount(); n != 1 {
		t.Fatalf("PausedCount() = %d, want 1", n)
	}
	view := acct.View()
	if view.Status != "paused" || !view.Paused || view.PauseBelowCredits != 5 {
		t.Fatalf("view = %+v, want paused at 5", view)
	}

	// Recovery above the floor resumes it.
	acct.ApplyQuotaThreshold(floatPtr(5.01))
	if acct.Paused() {
		t.Fatal("account still paused after recovery")
	}
	if got := pool.Acquire(); got != acct {
		t.Fatalf("Acquire() = %v, want the recovered account", got)
	}

	// Lowering the floor re-evaluates immediately against the last balance.
	acct.ApplyQuotaThreshold(floatPtr(3))
	if !acct.Paused() {
		t.Fatal("account not paused at 3 with a floor of 5")
	}
	pool.SetPauseBelowCredits(acct.ID, 2)
	if acct.Paused() {
		t.Fatal("lowering the floor did not resume the account")
	}
	if got := pool.Config(); len(got) != 1 || got[0].PauseBelowCredits != 2 {
		t.Fatalf("persisted config = %+v", got)
	}

	// Zero clears the guard; an unknown balance never pauses on its own.
	pool.SetPauseBelowCredits(acct.ID, 0)
	acct.ApplyQuotaThreshold(nil)
	if acct.Paused() {
		t.Fatal("account paused with the guard disabled")
	}
}

func TestAccountPoolSkipsDisabledAndRateLimited(t *testing.T) {
	pool := poolWithKeys("key-a", "key-b", "key-c")
	pool.SetEnabled(accountID("key-a"), false)
	// Rate-limit key-b; only key-c remains eligible.
	b := pool.Get(accountID("key-b"))
	b.RecordFailure(&upstreamAPIError{Status: http.StatusTooManyRequests})

	for i := 0; i < 3; i++ {
		acct := pool.Acquire()
		if acct == nil || acct.APIKey != "key-c" {
			t.Fatalf("Acquire() = %v, want key-c", acct)
		}
	}
}

func TestAccountPoolAllLimitedReturnsNil(t *testing.T) {
	pool := poolWithKeys("key-a", "key-b")
	for _, key := range []string{"key-a", "key-b"} {
		pool.Get(accountID(key)).RecordFailure(&upstreamAPIError{Status: http.StatusTooManyRequests})
	}
	if acct := pool.Acquire(); acct != nil {
		t.Fatalf("Acquire() = %v, want nil when all accounts are limited", acct)
	}
	wait := pool.EarliestRateLimitWait(time.Now())
	if wait <= 0 || wait > defaultRateLimitCooldown+time.Second {
		t.Fatalf("EarliestRateLimitWait() = %v", wait)
	}
}

func TestAccountRecordFailureTracksAuthFailures(t *testing.T) {
	a := newAccount("x", "key-x", true, 0)
	a.RecordFailure(&upstreamAPIError{Status: http.StatusUnauthorized, Message: "bad key"})
	a.RecordFailure(&upstreamAPIError{Status: http.StatusForbidden, Message: "no"})
	view := a.View()
	if view.Status != "ok" || view.AuthFailures != 2 {
		t.Fatalf("view = %+v, want ok with 2 auth failures", view)
	}
	a.RecordSuccess()
	view = a.View()
	if view.AuthFailures != 0 || view.LastError != "" {
		t.Fatalf("success did not reset state: %+v", view)
	}
}

func TestAccountPoolConfigRoundTrip(t *testing.T) {
	pool := poolWithKeys("key-a", "key-b")
	pool.SetEnabled(accountID("key-b"), false)
	pool.Rename(accountID("key-a"), "primary")

	cfg := &Config{}
	pool.SyncToConfig(cfg)
	if len(cfg.CommandCode.Accounts) != 2 {
		t.Fatalf("accounts = %d, want 2", len(cfg.CommandCode.Accounts))
	}
	if cfg.CommandCode.Accounts[0].Name != "primary" {
		t.Fatalf("name = %q", cfg.CommandCode.Accounts[0].Name)
	}
	if cfg.CommandCode.Accounts[1].IsEnabled() {
		t.Fatalf("disabled account did not round-trip")
	}

	reloaded := NewAccountPool(cfg.CommandCode.Accounts)
	if reloaded.Len() != 2 || reloaded.EnabledCount() != 1 {
		t.Fatalf("reloaded pool = %d/%d, want 2/1", reloaded.Len(), reloaded.EnabledCount())
	}
}

func TestLoadConfigMigratesLegacySingleKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yamlData := "api_key: ccgw-local\ncommandcode:\n  api_key: cc-legacy\n  base_url: https://api.commandcode.ai\n"
	if err := os.WriteFile(path, []byte(yamlData), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.CommandCode.Accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(cfg.CommandCode.Accounts))
	}
	if cfg.CommandCode.Accounts[0].APIKey != "cc-legacy" || cfg.CommandCode.Accounts[0].Name != "default" {
		t.Fatalf("migrated account = %+v", cfg.CommandCode.Accounts[0])
	}
	if !cfg.CommandCode.Accounts[0].IsEnabled() {
		t.Fatalf("migrated account should be enabled")
	}
}

func TestSaveConfigClearsLegacyKeyWhenAccountsExist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := &Config{APIKey: "ccgw-local"}
	cfg.CommandCode.APIKey = "cc-legacy"
	cfg.CommandCode.Accounts = []AccountConfig{{Name: "main", APIKey: "cc-new"}}
	if err := saveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "cc-legacy") {
		t.Fatalf("legacy key should not be written when accounts exist:\n%s", data)
	}
	loaded, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.CommandCode.Accounts) != 1 || loaded.CommandCode.Accounts[0].APIKey != "cc-new" {
		t.Fatalf("reloaded accounts = %+v", loaded.CommandCode.Accounts)
	}
}

func TestCCClientFailoverOnRateLimit(t *testing.T) {
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		seen = append(seen, key)
		if key == "key-a" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"slow down"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"finish\",\"finishReason\":\"stop\",\"usage\":{\"promptTokens\":1,\"completionTokens\":1}}\n\ndata: [DONE]\n\n"))
	}))
	defer upstream.Close()

	client := NewCCClientWithPool(poolWithKeys("key-a", "key-b"), upstream.URL)

	resp, acct, err := client.Send(context.Background(), chatRequestForTest())
	if err != nil {
		t.Fatalf("Send error: %v", err)
	}
	resp.Body.Close()
	if acct == nil || acct.APIKey != "key-b" {
		t.Fatalf("served by %v, want key-b", acct)
	}
	if len(seen) != 2 || seen[0] != "key-a" || seen[1] != "key-b" {
		t.Fatalf("upstream saw %v, want [key-a key-b]", seen)
	}
	if !client.Pool.Get(accountID("key-a")).RateLimited(time.Now()) {
		t.Fatalf("key-a should be rate limited after a 429")
	}

	// Second request must skip the cooling account entirely.
	seen = nil
	resp, acct, err = client.Send(context.Background(), chatRequestForTest())
	if err != nil {
		t.Fatalf("second Send error: %v", err)
	}
	resp.Body.Close()
	if acct == nil || acct.APIKey != "key-b" {
		t.Fatalf("second request served by %v, want key-b", acct)
	}
	if len(seen) != 1 || seen[0] != "key-b" {
		t.Fatalf("second request hit upstream %v, want [key-b]", seen)
	}
}

func TestCCClientNoFailoverOnInvalidRequest(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"bad messages"}`))
	}))
	defer upstream.Close()

	client := NewCCClientWithPool(poolWithKeys("key-a", "key-b"), upstream.URL)
	_, acct, err := client.Send(context.Background(), chatRequestForTest())
	var upstreamErr *upstreamAPIError
	if !errors.As(err, &upstreamErr) || upstreamErr.Status != http.StatusBadRequest {
		t.Fatalf("error = %v, want 400 upstreamAPIError", err)
	}
	if acct == nil || acct.APIKey != "key-a" {
		t.Fatalf("account = %v, want key-a", acct)
	}
	if calls != 1 {
		t.Fatalf("upstream called %d times, want 1 (no failover on 400)", calls)
	}
}

func TestCCClientAllAccountsRateLimited(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must not be called when every account is cooling down")
	}))
	defer upstream.Close()

	client := NewCCClientWithPool(poolWithKeys("key-a", "key-b"), upstream.URL)
	for _, key := range []string{"key-a", "key-b"} {
		client.Pool.Get(accountID(key)).RecordFailure(&upstreamAPIError{
			Status:     http.StatusTooManyRequests,
			RetryAfter: "42",
		})
	}

	_, _, err := client.Send(context.Background(), chatRequestForTest())
	var upstreamErr *upstreamAPIError
	if !errors.As(err, &upstreamErr) {
		t.Fatalf("error = %v, want upstreamAPIError", err)
	}
	if upstreamErr.Status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", upstreamErr.Status)
	}
	if upstreamErr.RetryAfter != "42" {
		t.Fatalf("RetryAfter = %q, want 42 (earliest recovery)", upstreamErr.RetryAfter)
	}
}

func TestCCClientNoEnabledAccounts(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must not be called")
	}))
	defer upstream.Close()

	pool := poolWithKeys("key-a")
	pool.SetEnabled(accountID("key-a"), false)
	client := NewCCClientWithPool(pool, upstream.URL)

	_, _, err := client.Send(context.Background(), chatRequestForTest())
	var upstreamErr *upstreamAPIError
	if !errors.As(err, &upstreamErr) || upstreamErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("error = %v, want 503 upstreamAPIError", err)
	}
}

func TestShouldFailoverMatrix(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&upstreamAPIError{Status: 401}, true},
		{&upstreamAPIError{Status: 403}, true},
		{&upstreamAPIError{Status: 429}, true},
		{&upstreamAPIError{Status: 500}, true},
		{&upstreamAPIError{Status: 503}, true},
		{&upstreamAPIError{Status: 400}, false},
		{&upstreamAPIError{Status: 404}, false},
		{&upstreamAPIError{Status: 422}, false},
		{&invalidRequestError{message: "bad"}, false},
		{fmt.Errorf("dial tcp: connection refused"), true},
	}
	for _, tc := range cases {
		if got := shouldFailover(tc.err); got != tc.want {
			t.Fatalf("shouldFailover(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestUsageForAccountRecordsSeparately(t *testing.T) {
	usage := &UsageTracker{}
	acct := newAccount("main", "key-a", true, 0)

	usage.ForAccount(acct).Record(10, 20, 0, 0)
	usage.ForAccount(acct).Record(1, 2, 3, 0)
	usage.ForAccount(nil).Record(100, 100, 0, 0)

	snap := usage.Snapshot()
	if snap.TotalRequests != 3 || snap.PromptTokens != 111 || snap.CompletionTokens != 122 {
		t.Fatalf("totals = %+v", snap)
	}
	acc := usage.AccountUsage(acct.ID)
	if acc.Requests != 2 || acc.PromptTokens != 11 || acc.CompletionTokens != 22 || acc.CacheReadTokens != 3 {
		t.Fatalf("account usage = %+v", acc)
	}

	usage.DropAccount(acct.ID)
	if got := usage.AccountUsage(acct.ID); got.Requests != 0 {
		t.Fatalf("dropped account usage = %+v", got)
	}
}

func TestUsageSnapshotPersistsAccounts(t *testing.T) {
	dir := t.TempDir()
	oldFile := usageFile
	usageFile = filepath.Join(dir, "usage.json")
	t.Cleanup(func() { usageFile = oldFile })

	usage := &UsageTracker{}
	usage.ForAccount(newAccount("main", "key-a", true, 0)).Record(5, 6, 0, 0)
	if err := usage.save(); err != nil {
		t.Fatal(err)
	}

	reloaded := loadUsage()
	acc := reloaded.AccountUsage(accountID("key-a"))
	if acc.Requests != 1 || acc.PromptTokens != 5 || acc.CompletionTokens != 6 {
		t.Fatalf("persisted account usage = %+v", acc)
	}
}

func TestLogRingAfterSequence(t *testing.T) {
	ring := newLogRing()
	fmt.Fprint(ring, "first line\n")
	fmt.Fprint(ring, "\x1b[31mred line\x1b[0m\n")
	fmt.Fprint(ring, "third line\n")

	entries, last := ring.After(0)
	if len(entries) != 3 || last != 3 {
		t.Fatalf("entries = %d, last = %d, want 3/3", len(entries), last)
	}
	if entries[1].Line != "red line" {
		t.Fatalf("ANSI not stripped: %q", entries[1].Line)
	}

	entries, _ = ring.After(2)
	if len(entries) != 1 || entries[0].Line != "third line" {
		t.Fatalf("After(2) = %+v", entries)
	}
}

func TestAccountZDRModeRoundTrip(t *testing.T) {
	pool := NewAccountPool([]AccountConfig{
		{Name: "a", APIKey: "key-a"},
		{Name: "b", APIKey: "key-b", ZDR: "ON"},
		{Name: "c", APIKey: "key-c", ZDR: "off"},
	})
	views := pool.Views()
	if views[0].ZDR != ZDRInherit || views[1].ZDR != ZDROn || views[2].ZDR != ZDROff {
		t.Fatalf("initial views ZDR = [%s %s %s]", views[0].ZDR, views[1].ZDR, views[2].ZDR)
	}

	if !pool.SetZDR(accountID("key-a"), ZDROn) {
		t.Fatal("SetZDR failed for key-a")
	}
	if !pool.SetZDR(accountID("key-b"), ZDRInherit) {
		t.Fatal("SetZDR failed for key-b")
	}

	cfgList := pool.Config()
	if cfgList[0].ZDR != ZDROn || cfgList[1].ZDR != "" || cfgList[2].ZDR != ZDROff {
		t.Fatalf("Config ZDR = [%q %q %q], want [on \"\" off]", cfgList[0].ZDR, cfgList[1].ZDR, cfgList[2].ZDR)
	}
}

func TestAccountPoolSkipsDeadAuthAccounts(t *testing.T) {
	pool := poolWithKeys("key-a", "key-b")
	dead := pool.Get(accountID("key-a"))
	for i := 0; i < authErrorThreshold; i++ {
		dead.RecordFailure(&upstreamAPIError{Status: http.StatusUnauthorized, Message: "bad key"})
	}
	if dead.View().Status != "auth_error" {
		t.Fatalf("status = %q, want auth_error", dead.View().Status)
	}

	for i := 0; i < 6; i++ {
		if got := pool.Acquire(); got == nil || got.APIKey != "key-b" {
			t.Fatalf("Acquire()[%d] = %v, want key-b", i, got)
		}
	}
	order := pool.AcquireOrder("sticky-session")
	if len(order) != 1 || order[0].APIKey != "key-b" {
		t.Fatalf("AcquireOrder = %+v, want only key-b", order)
	}

	// When all accounts have dead auth, both Acquire and AcquireOrder return empty/nil.
	other := pool.Get(accountID("key-b"))
	for i := 0; i < authErrorThreshold; i++ {
		other.RecordFailure(&upstreamAPIError{Status: http.StatusForbidden, Message: "forbidden"})
	}
	if got := pool.Acquire(); got != nil {
		t.Fatalf("Acquire() = %v, want nil when all accounts have auth errors", got)
	}
	if order := pool.AcquireOrder("sticky-session"); len(order) != 0 {
		t.Fatalf("AcquireOrder = %+v, want empty", order)
	}
}

func TestAccountPoolSetKeyResetsHealthFields(t *testing.T) {
	pool := NewAccountPool([]AccountConfig{{Name: "main", APIKey: "old-key", PauseBelowCredits: 5}})
	oldID := accountID("old-key")
	acct := pool.Get(oldID)

	for i := 0; i < authErrorThreshold; i++ {
		acct.RecordFailure(&upstreamAPIError{Status: http.StatusUnauthorized, Message: "revoked"})
	}
	acct.RecordFailure(&upstreamAPIError{Status: http.StatusTooManyRequests, RetryAfter: "120", Message: "limited"})
	acct.ApplyQuotaThreshold(floatPtr(1))

	if !acct.Paused() || !acct.RateLimited(time.Now()) || acct.View().AuthFailures != authErrorThreshold {
		t.Fatalf("expected unhealthy account before SetKey: %+v", acct.View())
	}

	newID, err := pool.SetKey(oldID, "brand-new-key")
	if err != nil {
		t.Fatalf("SetKey: %v", err)
	}
	if newID == oldID {
		t.Fatal("expected new account ID")
	}

	view := acct.View()
	if view.AuthFailures != 0 || view.RateLimited || view.Paused || view.LastError != "" || view.Status != "ok" {
		t.Fatalf("stale health fields not reset after SetKey: %+v", view)
	}
	if got := pool.Acquire(); got == nil || got.ID != newID {
		t.Fatalf("Acquire() after SetKey = %v, want %s", got, newID)
	}
}

func TestRecordFailureParsesRetryAfterHTTPDate(t *testing.T) {
	a := newAccount("x", "key-date", true, 0)
	target := time.Now().UTC().Add(45 * time.Second).Truncate(time.Second)
	a.RecordFailure(&upstreamAPIError{
		Status:     http.StatusTooManyRequests,
		RetryAfter: target.Format(http.TimeFormat),
		Message:    "slow down",
	})

	a.mu.Lock()
	until := a.rateLimitedUntil
	a.mu.Unlock()
	diff := time.Until(until)
	if diff < 40*time.Second || diff > 50*time.Second {
		t.Fatalf("HTTP-date cooldown remaining = %v, want ~45s", diff)
	}

	// Past HTTP-date falls back to defaultRateLimitCooldown.
	b := newAccount("y", "key-past", true, 0)
	past := time.Now().UTC().Add(-10 * time.Second).Format(http.TimeFormat)
	b.RecordFailure(&upstreamAPIError{
		Status:     http.StatusTooManyRequests,
		RetryAfter: past,
		Message:    "slow down",
	})
	b.mu.Lock()
	bUntil := b.rateLimitedUntil
	b.mu.Unlock()
	if bDiff := time.Until(bUntil); bDiff < defaultRateLimitCooldown-5*time.Second {
		t.Fatalf("past HTTP-date cooldown = %v, want ~%v", bDiff, defaultRateLimitCooldown)
	}
}
