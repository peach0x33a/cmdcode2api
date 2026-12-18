package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cmdcode2api/internal/i18n"
)

// newAdminTestEnv starts an admin API server backed by temp-dir persistence.
func newAdminTestEnv(t *testing.T) (*httptest.Server, *AccountPool, *ClientKeyPool, *Config, *UsageTracker, *logRing) {
	t.Helper()

	oldConfigFile := configFile
	configFile = filepath.Join(t.TempDir(), "config.yaml")
	t.Cleanup(func() { configFile = oldConfigFile })

	oldUsageFile := usageFile
	usageFile = filepath.Join(t.TempDir(), "usage.json")
	t.Cleanup(func() { usageFile = oldUsageFile })

	// Stub upstream: keeps background refreshes off the network and fast.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)

	cfg := &Config{APIKey: "client-key", Host: "localhost", Port: 11434}
	cfg.SetUpstreamBaseURL(upstream.URL)
	cfg.setAdminPassword("admin-pass-123")
	pool := NewAccountPool(nil)
	keys := NewClientKeyPool(nil)
	cc := NewCCClientWithPool(pool, upstream.URL)
	usage := &UsageTracker{}
	ring := newLogRing()
	quotas := NewQuotaService(cc, pool, usage)

	mux := http.NewServeMux()
	registerAdminRoutes(mux, cc, pool, keys, cfg, usage, ring, quotas)
	// Mirror runServer: the public OAuth callback lives outside adminAuth.
	root := http.NewServeMux()
	root.HandleFunc("POST /admin/api/oauth/callback", handleWebOAuthCallback())
	root.Handle("/admin/", adminAuth(cfg, nil)(mux))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	// Drain background quota refreshes before restoring the shared globals.
	t.Cleanup(quotas.Wait)
	return srv, pool, keys, cfg, usage, ring
}

func adminRequest(t *testing.T, srv *httptest.Server, method, path, password string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, srv.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode %s %s: %v", method, path, err)
	}
	return resp, payload
}

func TestAdminAuthRejectsBadPassword(t *testing.T) {
	srv, _, _, _, _, _ := newAdminTestEnv(t)

	for _, password := range []string{"", "wrong"} {
		resp, _ := adminRequest(t, srv, "GET", "/admin/api/overview", password, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("password %q: status = %d, want 401", password, resp.StatusCode)
		}
	}
}

func TestAdminAccountLifecycle(t *testing.T) {
	srv, pool, _, _, usage, _ := newAdminTestEnv(t)

	// Add
	resp, payload := adminRequest(t, srv, "POST", "/admin/api/accounts", "admin-pass-123",
		map[string]any{"name": "main", "api_key": "cc-key-1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add status = %d, want 201: %v", resp.StatusCode, payload)
	}
	if payload["key_masked"] == "cc-key-1" || strings.Contains(fmt.Sprint(payload["key_masked"]), "key-1") {
		t.Fatalf("raw key leaked: %v", payload["key_masked"])
	}

	// Duplicate add rejected
	resp, _ = adminRequest(t, srv, "POST", "/admin/api/accounts", "admin-pass-123",
		map[string]any{"name": "dup", "api_key": "cc-key-1"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate status = %d, want 409", resp.StatusCode)
	}

	// Persisted to config.yaml
	saved, err := loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.CommandCode.Accounts) != 1 || saved.CommandCode.Accounts[0].APIKey != "cc-key-1" {
		t.Fatalf("persisted accounts = %+v", saved.CommandCode.Accounts)
	}

	// List
	_, payload = adminRequest(t, srv, "GET", "/admin/api/accounts", "admin-pass-123", nil)
	list := payload["accounts"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "main" {
		t.Fatalf("list = %v", list)
	}

	id := list[0].(map[string]any)["id"].(string)

	// Disable via PATCH
	_, payload = adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+id, "admin-pass-123",
		map[string]any{"enabled": false})
	if payload["status"] != "disabled" {
		t.Fatalf("patched status = %v, want disabled", payload["status"])
	}
	if pool.Get(id).Enabled {
		t.Fatal("account still enabled in pool")
	}

	// Credit-pause threshold via PATCH
	_, payload = adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+id, "admin-pass-123",
		map[string]any{"pause_below_credits": 7.5})
	if payload["pause_below_credits"] != 7.5 {
		t.Fatalf("patched pause threshold = %v, want 7.5", payload["pause_below_credits"])
	}
	if got := pool.Get(id).PauseThreshold(); got != 7.5 {
		t.Fatalf("pool threshold = %v, want 7.5", got)
	}
	saved, err = loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.CommandCode.Accounts) != 1 || saved.CommandCode.Accounts[0].PauseBelowCredits != 7.5 {
		t.Fatalf("persisted threshold = %+v", saved.CommandCode.Accounts)
	}
	resp, _ = adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+id, "admin-pass-123",
		map[string]any{"pause_below_credits": -1})
	if resp.StatusCode != 400 {
		t.Fatalf("negative threshold status = %d, want 400", resp.StatusCode)
	}

	// ZDR override via PATCH
	resp, payload = adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+id, "admin-pass-123",
		map[string]any{"zdr": "on"})
	if resp.StatusCode != 200 || payload["zdr"] != "on" {
		t.Fatalf("patched zdr = %d %v, want 200 on", resp.StatusCode, payload["zdr"])
	}
	saved, err = loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.CommandCode.Accounts) != 1 || saved.CommandCode.Accounts[0].ZDR != "on" {
		t.Fatalf("persisted zdr = %+v", saved.CommandCode.Accounts)
	}
	resp, _ = adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+id, "admin-pass-123",
		map[string]any{"zdr": "invalid"})
	if resp.StatusCode != 400 {
		t.Fatalf("invalid zdr status = %d, want 400", resp.StatusCode)
	}
	resp, payload = adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+id, "admin-pass-123",
		map[string]any{"zdr": "inherit"})
	if resp.StatusCode != 200 || payload["zdr"] != "inherit" {
		t.Fatalf("reset zdr = %d %v, want 200 inherit", resp.StatusCode, payload["zdr"])
	}

	// Delete
	resp, _ = adminRequest(t, srv, "DELETE", "/admin/api/accounts/"+id, "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}
	if pool.Len() != 0 {
		t.Fatalf("pool len = %d, want 0", pool.Len())
	}
	if got := usage.AccountUsage(id); got.Requests != 0 {
		t.Fatal("usage counters not dropped")
	}

	resp, _ = adminRequest(t, srv, "DELETE", "/admin/api/accounts/"+id, "admin-pass-123", nil)
	if resp.StatusCode != 404 {
		t.Fatalf("second delete status = %d, want 404", resp.StatusCode)
	}
}

func TestAdminOverviewAndLogs(t *testing.T) {
	srv, pool, keys, _, usage, ring := newAdminTestEnv(t)

	pool.Add("main", "cc-key-1", true)
	keys.Add("cli", "ccgw-key-ov", true)
	usage.Record(1, 2, 0, 0)
	modelCatalog = []ModelInfo{{ID: "m1", Object: "model", Created: 1700000000, OwnedBy: "commandcode"}}
	t.Cleanup(func() { modelCatalog = nil })

	resp, payload := adminRequest(t, srv, "GET", "/admin/api/overview", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("overview status = %d", resp.StatusCode)
	}
	if payload["version"] != Version {
		t.Fatalf("version = %v", payload["version"])
	}
	accounts := payload["accounts"].(map[string]any)
	if accounts["total"] != float64(1) || accounts["enabled"] != float64(1) {
		t.Fatalf("accounts summary = %v", accounts)
	}
	keysSummary := payload["keys"].(map[string]any)
	if keysSummary["total"] != float64(1) || keysSummary["enabled"] != float64(1) {
		t.Fatalf("keys summary = %v", keysSummary)
	}

	// Logs endpoint returns lines written through the registered ring.
	fmt.Fprint(ring, "hello ring\n")
	_, payload = adminRequest(t, srv, "GET", "/admin/api/logs?after=0", "admin-pass-123", nil)
	entries := payload["entries"].([]any)
	if len(entries) != 1 || !strings.Contains(entries[0].(map[string]any)["line"].(string), "hello ring") {
		t.Fatalf("logs payload = %v", payload)
	}
}

func TestAdminSettingsPut(t *testing.T) {
	srv, pool, _, cfg, _, _ := newAdminTestEnv(t)
	pool.Add("main", "cc-key-1", true)

	// Changing the password requires the current one.
	resp, _ := adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123", map[string]any{
		"admin_password": "new-password-9",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing old password status = %d, want 403", resp.StatusCode)
	}
	resp, _ = adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123", map[string]any{
		"admin_password": "new-password-9",
		"old_password":   "wrong-current",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong old password status = %d, want 403", resp.StatusCode)
	}

	resp, payload := adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123", map[string]any{
		"base_url":       "https://api2.commandcode.test",
		"exclude_models": []string{"gpt-", " claude- "},
		"admin_password": "new-password-9",
		"old_password":   "admin-pass-123",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("settings status = %d: %v", resp.StatusCode, payload)
	}
	if got := cfg.Excludes(); len(got) != 2 || got[1] != "claude-" {
		t.Fatalf("excludes = %v, want [gpt- claude-]", got)
	}
	if cfg.UpstreamBaseURL() != "https://api2.commandcode.test" {
		t.Fatalf("base_url = %q", cfg.UpstreamBaseURL())
	}
	if !subtleConstantTimeEqual(cfg.adminPassword(), "new-password-9") {
		t.Fatal("admin password not updated")
	}

	saved, err := loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if saved.CommandCode.BaseURL != "https://api2.commandcode.test" {
		t.Fatalf("persisted base_url = %q", saved.CommandCode.BaseURL)
	}
	if len(saved.CommandCode.Accounts) != 1 {
		t.Fatalf("settings save must not lose accounts: %+v", saved.CommandCode.Accounts)
	}

	// Old password no longer works.
	resp, _ = adminRequest(t, srv, "GET", "/admin/api/overview", "admin-pass-123", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password still accepted, status = %d", resp.StatusCode)
	}

	// Short password rejected.
	resp, _ = adminRequest(t, srv, "PUT", "/admin/api/settings", "new-password-9", map[string]any{
		"admin_password": "short",
	})
	if resp.StatusCode != 400 {
		t.Fatalf("short password status = %d, want 400", resp.StatusCode)
	}
}

func TestAdminClientKeyLifecycle(t *testing.T) {
	srv, _, keys, _, usage, _ := newAdminTestEnv(t)

	// Create with an auto-generated key.
	resp, created := adminRequest(t, srv, "POST", "/admin/api/keys", "admin-pass-123",
		map[string]any{"name": "agent"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d: %v", resp.StatusCode, created)
	}
	if !strings.HasPrefix(created["key"].(string), "ccgw-") {
		t.Fatalf("generated key = %v", created["key"])
	}
	id := created["id"].(string)

	// A client-provided key value is ignored: the server always generates.
	resp, second := adminRequest(t, srv, "POST", "/admin/api/keys", "admin-pass-123",
		map[string]any{"name": "mine", "key": "ccgw-i-wish"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("second create status = %d", resp.StatusCode)
	}
	if !strings.HasPrefix(second["key"].(string), "ccgw-") || second["key"] == "ccgw-i-wish" {
		t.Fatalf("server must generate the value, got %v", second["key"])
	}
	if second["key"] == created["key"] {
		t.Fatal("two creations must not collide")
	}

	// Usage recorded under the key's ID is returned in the list.
	usage.Recorder("", id).Record(2, 3, 0, 0)
	_, payload := adminRequest(t, srv, "GET", "/admin/api/keys", "admin-pass-123", nil)
	list := payload["keys"].([]any)
	if len(list) != 2 {
		t.Fatalf("keys list = %v", list)
	}
	var first map[string]any
	for _, entry := range list {
		if entry.(map[string]any)["id"] == id {
			first = entry.(map[string]any)
		}
	}
	if first == nil {
		t.Fatalf("created key missing from list: %v", list)
	}
	if first["requests"] != float64(1) || first["prompt_tokens"] != float64(2) {
		t.Fatalf("key usage not merged: %v", first)
	}
	// List responses must carry the masked key only — no raw key anywhere.
	raw, _ := json.Marshal(payload)
	if strings.Contains(string(raw), created["key"].(string)) {
		t.Fatalf("raw key leaked in list response: %s", raw)
	}
	if masked, _ := first["key_masked"].(string); masked == "" || !strings.Contains(masked, "…") {
		t.Fatalf("key_masked missing or wrong: %v", first["key_masked"])
	}

	// Reveal returns the full value.
	_, payload = adminRequest(t, srv, "GET", "/admin/api/keys/"+id+"/reveal", "admin-pass-123", nil)
	if payload["key"] != created["key"].(string) {
		t.Fatalf("reveal = %v, want the created key", payload)
	}

	// Persisted to config.yaml.
	saved, err := loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.APIKeys) != 2 || saved.APIKey != "" {
		t.Fatalf("persisted keys = %+v (legacy = %q)", saved.APIKeys, saved.APIKey)
	}

	// Disable.
	_, payload = adminRequest(t, srv, "PATCH", "/admin/api/keys/"+id, "admin-pass-123",
		map[string]any{"enabled": false})
	if payload["enabled"] != false {
		t.Fatalf("patched = %v", payload)
	}
	if keys.Get(id).Enabled {
		t.Fatal("key still enabled in pool")
	}

	// With two keys, deletion works normally.
	other := list[1].(map[string]any)["id"].(string)
	resp, _ = adminRequest(t, srv, "DELETE", "/admin/api/keys/"+other, "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delete other status = %d", resp.StatusCode)
	}

	// Deleting every key (down to zero) is allowed.
	resp, _ = adminRequest(t, srv, "DELETE", "/admin/api/keys/"+id, "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("final delete status = %d", resp.StatusCode)
	}
	if keys.Len() != 0 {
		t.Fatalf("pool len = %d, want 0", keys.Len())
	}
	if usage.ClientKeyUsage(id).Requests != 0 {
		t.Fatal("usage counters not dropped")
	}
}

func TestNormalizeExcludeModels(t *testing.T) {
	got := normalizeExcludeModels([]string{"gpt-", " claude- ,gemini-", "", ","})
	want := []string{"gpt-", "claude-", "gemini-"}
	if len(got) != len(want) {
		t.Fatalf("got = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got = %v, want %v", got, want)
		}
	}
}

func TestAccountTestKeyProbe(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer cc-good" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"invalid key"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2"}]}`))
	}))
	defer upstream.Close()

	result := testAccountKey(upstream.URL, "cc-good")
	if !result.OK || result.Models != 2 || calls != 1 {
		t.Fatalf("good key result = %+v", result)
	}

	result = testAccountKey(upstream.URL, "cc-bad")
	if result.OK || result.Status != http.StatusUnauthorized || result.Error == "" {
		t.Fatalf("bad key result = %+v", result)
	}
}

func TestConfigFileRedirectedForAdminPersistence(t *testing.T) {
	// Guards against admin handlers accidentally writing into the package dir.
	srv, _, _, _, _, _ := newAdminTestEnv(t)
	adminRequest(t, srv, "POST", "/admin/api/accounts", "admin-pass-123",
		map[string]any{"name": "x", "api_key": "cc-k"})
	if _, err := os.Stat(configFile); err != nil {
		t.Fatalf("config file not written: %v", err)
	}
}

func TestLocalizeQuotaSnapshot(t *testing.T) {
	snap := &QuotaSnapshot{
		LastError: "API key rejected: HTTP 401",
		Failures:  []string{"whoami: context deadline exceeded", "quota endpoints returned no data"},
	}

	// English (the source of truth) returns the snapshot unchanged.
	if got := localizeQuotaSnapshot(i18n.EN, snap); got != snap {
		t.Fatalf("EN should return the same snapshot, got %+v", got)
	}

	// Chinese translates both fields and leaves the stored snapshot intact.
	got := localizeQuotaSnapshot(i18n.ZHCN, snap)
	if got.LastError != "API Key 被拒绝：HTTP 401" {
		t.Fatalf("LastError = %q", got.LastError)
	}
	wantFailures := []string{"whoami: context deadline exceeded", "额度接口返回空数据"}
	if len(got.Failures) != len(wantFailures) || got.Failures[0] != wantFailures[0] || got.Failures[1] != wantFailures[1] {
		t.Fatalf("Failures = %v, want %v", got.Failures, wantFailures)
	}
	if snap.LastError != "API key rejected: HTTP 401" || len(snap.Failures) != 2 {
		t.Fatalf("stored snapshot was mutated: %+v", snap)
	}

	// A snapshot without error texts is passed through untouched.
	clean := &QuotaSnapshot{MonthlyCredits: floatPtr(1)}
	if got := localizeQuotaSnapshot(i18n.ZHCN, clean); got != clean {
		t.Fatalf("clean snapshot should be returned as-is, got %+v", got)
	}

	// Nil is nil-safe (mirrors usage.Quota returning nil for unknown accounts).
	if got := localizeQuotaSnapshot(i18n.ZHCN, nil); got != nil {
		t.Fatalf("nil snapshot = %+v, want nil", got)
	}
}

func TestAdminSettingsZDR(t *testing.T) {
	srv, _, _, cfg, _, _ := newAdminTestEnv(t)

	resp, payload := adminRequest(t, srv, "GET", "/admin/api/settings", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET settings status = %d", resp.StatusCode)
	}
	if payload["zdr"] != "off" {
		t.Fatalf("initial zdr = %v, want off", payload["zdr"])
	}

	resp, payload = adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123",
		map[string]any{"zdr": "on"})
	if resp.StatusCode != 200 {
		t.Fatalf("PUT settings status = %d", resp.StatusCode)
	}
	settingsMap := payload["settings"].(map[string]any)
	if settingsMap["zdr"] != "on" {
		t.Fatalf("updated zdr = %v, want on", settingsMap["zdr"])
	}
	if cfg.ZDRMode() != ZDROn {
		t.Fatalf("cfg.ZDRMode()=%q, want %q", cfg.ZDRMode(), ZDROn)
	}

	resp, payload = adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123",
		map[string]any{"zdr": "passthrough"})
	if resp.StatusCode != 200 {
		t.Fatalf("PUT passthrough status = %d", resp.StatusCode)
	}
	settingsMap = payload["settings"].(map[string]any)
	if settingsMap["zdr"] != "passthrough" {
		t.Fatalf("updated zdr = %v, want passthrough", settingsMap["zdr"])
	}
	if cfg.ZDRMode() != ZDRPassthrough {
		t.Fatalf("cfg.ZDRMode()=%q, want %q", cfg.ZDRMode(), ZDRPassthrough)
	}

	saved, err := loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ZDRMode() != ZDRPassthrough {
		t.Fatalf("persisted config zdr = %q, want %q", saved.ZDRMode(), ZDRPassthrough)
	}

	// Reject invalid zdr value
	resp, _ = adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123",
		map[string]any{"zdr": "invalid"})
	if resp.StatusCode != 400 {
		t.Fatalf("invalid zdr status = %d, want 400", resp.StatusCode)
	}

	// Backward compatibility with legacy boolean YAML (zdr: true -> on)
	legacyCfg := &Config{}
	legacyCfg.CommandCode.ZDR = "true"
	if legacyCfg.ZDRMode() != ZDROn {
		t.Fatalf("legacy true ZDRMode() = %q, want %q", legacyCfg.ZDRMode(), ZDROn)
	}
}

func TestAdminSettingsSessionIdentity(t *testing.T) {
	srv, _, _, cfg, _, _ := newAdminTestEnv(t)

	resp, payload := adminRequest(t, srv, "GET", "/admin/api/settings", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET settings status = %d", resp.StatusCode)
	}
	if got := payload["disable_session_identity"]; got != false {
		t.Fatalf("initial disable_session_identity = %v, want false", got)
	}

	resp, payload = adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123",
		map[string]any{"disable_session_identity": true})
	if resp.StatusCode != 200 {
		t.Fatalf("PUT settings status = %d", resp.StatusCode)
	}
	settingsMap := payload["settings"].(map[string]any)
	if got := settingsMap["disable_session_identity"]; got != true {
		t.Fatalf("updated disable_session_identity = %v, want true", got)
	}
	if !cfg.SessionIdentityDisabled() {
		t.Fatal("cfg.SessionIdentityDisabled() = false, want true")
	}

	saved, err := loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.SessionIdentityDisabled() {
		t.Fatal("persisted disable_session_identity = false, want true")
	}

	resp, payload = adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123",
		map[string]any{"disable_session_identity": false})
	if resp.StatusCode != 200 {
		t.Fatalf("PUT disable false status = %d", resp.StatusCode)
	}
	settingsMap = payload["settings"].(map[string]any)
	if got := settingsMap["disable_session_identity"]; got != false {
		t.Fatalf("disable_session_identity after disabling = %v, want false", got)
	}
	if cfg.SessionIdentityDisabled() {
		t.Fatal("cfg.SessionIdentityDisabled() = true, want false")
	}
}

func TestAdminAccountsIncludesAvailableModels(t *testing.T) {
	srv, pool, _, _, usage, _ := newAdminTestEnv(t)

	setModelCatalog([]ModelInfo{
		{ID: "deepseek/deepseek-v4-flash", Category: "opensource"},
		{ID: "anthropic/claude-sonnet-4-6", Category: "premium"},
		{ID: "internal/hidden", Category: "opensource", Hidden: true},
	})
	t.Cleanup(func() { setModelCatalog(nil) })

	goAcct, _ := pool.Add("go-acct", "cc-go-1", true)
	proAcct, _ := pool.Add("pro-acct", "cc-pro-1", true)
	usage.SetQuota(goAcct.ID, &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-go"}})
	usage.SetQuota(proAcct.ID, &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-pro"}})

	resp, payload := adminRequest(t, srv, "GET", "/admin/api/accounts", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /admin/api/accounts status = %d", resp.StatusCode)
	}
	accounts := payload["accounts"].([]any)
	byName := map[string]map[string]any{}
	for _, raw := range accounts {
		a := raw.(map[string]any)
		byName[a["name"].(string)] = a
	}

	goView := byName["go-acct"]
	if int(goView["available_model_count"].(float64)) != 1 {
		t.Fatalf("go available_model_count = %v, want 1", goView["available_model_count"])
	}
	goModels := goView["available_models"].([]any)
	if len(goModels) != 1 || goModels[0] != "deepseek/deepseek-v4-flash" {
		t.Fatalf("go available_models = %v, want [deepseek/deepseek-v4-flash]", goModels)
	}

	proView := byName["pro-acct"]
	if int(proView["available_model_count"].(float64)) != 2 {
		t.Fatalf("pro available_model_count = %v, want 2", proView["available_model_count"])
	}

	// Single-account PATCH response also includes available_models and available_model_count.
	resp, patchPayload := adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+goAcct.ID, "admin-pass-123",
		map[string]any{"name": "go-renamed"})
	if resp.StatusCode != 200 {
		t.Fatalf("PATCH status = %d", resp.StatusCode)
	}
	if int(patchPayload["available_model_count"].(float64)) != 1 {
		t.Fatalf("patch available_model_count = %v, want 1", patchPayload["available_model_count"])
	}
	if len(patchPayload["available_models"].([]any)) != 1 {
		t.Fatalf("patch available_models = %v, want len 1", patchPayload["available_models"])
	}
}

func TestAdminMoatCreditsSettingsAndAccountPatch(t *testing.T) {
	srv, pool, _, cfg, _, _ := newAdminTestEnv(t)
	acct, err := pool.Add("moat-acct", "cc-moat-key", true)
	if err != nil {
		t.Fatalf("pool.Add: %v", err)
	}

	// Default global mode is passthrough.
	resp, got := adminRequest(t, srv, "GET", "/admin/api/settings", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET settings status = %d", resp.StatusCode)
	}
	if got["moat_credits"] != MoatCreditsPassthrough {
		t.Fatalf("default moat_credits = %v, want %q", got["moat_credits"], MoatCreditsPassthrough)
	}

	// Invalid global value returns 400.
	resp, _ = adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123", map[string]any{"moat_credits": "invalid"})
	if resp.StatusCode != 400 {
		t.Fatalf("invalid global moat_credits status = %d, want 400", resp.StatusCode)
	}

	// Valid global values persist and update cfg.
	for _, mode := range []string{MoatCreditsOn, MoatCreditsOff, MoatCreditsPassthrough} {
		resp, body := adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123", map[string]any{"moat_credits": mode})
		if resp.StatusCode != 200 {
			t.Fatalf("PUT moat_credits=%s status=%d", mode, resp.StatusCode)
		}
		if body["settings"].(map[string]any)["moat_credits"] != mode {
			t.Fatalf("settings.moat_credits = %v, want %q", body["settings"].(map[string]any)["moat_credits"], mode)
		}
		if cfg.MoatCreditsMode() != mode {
			t.Fatalf("cfg.MoatCreditsMode() = %q, want %q", cfg.MoatCreditsMode(), mode)
		}
	}

	// Per-account override validation and persistence.
	resp, _ = adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+acct.ID, "admin-pass-123", map[string]any{"moat_credits": "passthrough"})
	if resp.StatusCode != 400 {
		t.Fatalf("invalid account moat_credits status = %d, want 400", resp.StatusCode)
	}
	resp, acctBody := adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+acct.ID, "admin-pass-123", map[string]any{"moat_credits": MoatCreditsOn})
	if resp.StatusCode != 200 {
		t.Fatalf("PATCH account moat_credits status = %d", resp.StatusCode)
	}
	if acctBody["moat_credits"] != MoatCreditsOn {
		t.Fatalf("account moat_credits = %v, want %q", acctBody["moat_credits"], MoatCreditsOn)
	}
	loaded, err := loadConfig(configFile)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(loaded.CommandCode.Accounts) != 1 || loaded.CommandCode.Accounts[0].MoatCredits != MoatCreditsOn {
		t.Fatalf("persisted accounts = %+v, want moat_credits=on", loaded.CommandCode.Accounts)
	}
}

func TestAdminKeysListNoAuthUsageOnlyWhenPresent(t *testing.T) {
	srv, _, _, _, usage, _ := newAdminTestEnv(t)

	// Without any no-auth traffic, "no_auth" is omitted from /admin/api/keys and /usage.
	resp, emptyBody := adminRequest(t, srv, "GET", "/admin/api/keys", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET keys status = %d", resp.StatusCode)
	}
	if _, ok := emptyBody["no_auth"]; ok {
		t.Fatalf("expected no_auth to be omitted when empty, got %v", emptyBody["no_auth"])
	}
	if _, ok := usage.Snapshot().ClientKeys[noAuthClientKeyID]; ok {
		t.Fatalf("expected client_keys[%q] to be omitted when empty", noAuthClientKeyID)
	}

	// Recording under noAuthClientKeyID exposes it in both /usage and /admin/api/keys.
	usage.RecorderFor(nil, noAuthClientKeyID).Record(12, 8, 3, 1)
	snap := usage.Snapshot()
	if got := snap.ClientKeys[noAuthClientKeyID]; got.Requests != 1 || got.PromptTokens != 12 || got.CompletionTokens != 8 || got.CacheReadTokens != 3 || got.CacheWriteTokens != 1 {
		t.Fatalf("unexpected client_keys[no-auth]: %+v", got)
	}

	resp, populated := adminRequest(t, srv, "GET", "/admin/api/keys", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET keys status = %d", resp.StatusCode)
	}
	noAuth, ok := populated["no_auth"].(map[string]any)
	if !ok {
		t.Fatalf("expected no_auth object, got %#v", populated["no_auth"])
	}
	if int(noAuth["requests"].(float64)) != 1 || int(noAuth["prompt_tokens"].(float64)) != 12 || int(noAuth["completion_tokens"].(float64)) != 8 {
		t.Fatalf("unexpected no_auth usage payload: %+v", noAuth)
	}
}
