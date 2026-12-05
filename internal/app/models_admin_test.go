package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAdminModelsExposureRoundTrip(t *testing.T) {
	srv, _, _, cfg, _, _ := newAdminTestEnv(t)
	modelCatalog = []ModelInfo{
		{ID: "model-a", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
		{ID: "model-b", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
		{ID: "vendor/model-c", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
	}
	t.Cleanup(func() { modelCatalog = nil })

	// Default: everything exposed when exclude_models is empty.
	_, payload := adminRequest(t, srv, "GET", "/admin/api/models", "admin-pass-123", nil)
	for _, m := range payload["models"].([]any) {
		if !m.(map[string]any)["exposed"].(bool) {
			t.Fatalf("expected all exposed, got %v", payload)
		}
	}

	// Hide model-b and model-c via the exposed list.
	resp, payload := adminRequest(t, srv, "PUT", "/admin/api/models", "admin-pass-123",
		map[string]any{"exposed": []string{"model-a"}})
	if resp.StatusCode != 200 {
		t.Fatalf("put status = %d: %v", resp.StatusCode, payload)
	}
	got := cfg.Excludes()
	if len(got) != 2 || got[0] != "model-b" || got[1] != "vendor/model-c" {
		t.Fatalf("excludes = %v, want [model-b vendor/model-c]", got)
	}

	// GET reflects the new exposure states.
	_, payload = adminRequest(t, srv, "GET", "/admin/api/models", "admin-pass-123", nil)
	states := map[string]bool{}
	for _, m := range payload["models"].([]any) {
		entry := m.(map[string]any)
		states[entry["id"].(string)] = entry["exposed"].(bool)
	}
	if !states["model-a"] || states["model-b"] || states["vendor/model-c"] {
		t.Fatalf("states = %v", states)
	}
}

func TestAdminModelsKeepsNonCatalogPrefixes(t *testing.T) {
	srv, _, _, cfg, _, _ := newAdminTestEnv(t)
	cfg.SetExcludes([]string{"gpt-", "stale-"})

	modelCatalog = []ModelInfo{
		{ID: "gpt-4", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
		{ID: "model-a", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
	}
	t.Cleanup(func() { modelCatalog = nil })

	// Expose everything from the catalog; "gpt-" materializes into the
	// concrete catalog IDs it matches, "stale-" (matches nothing loaded) is
	// preserved for chat-time filtering.
	resp, _ := adminRequest(t, srv, "PUT", "/admin/api/models", "admin-pass-123",
		map[string]any{"exposed": []string{"gpt-4", "model-a"}})
	if resp.StatusCode != 200 {
		t.Fatalf("put status = %d", resp.StatusCode)
	}
	got := cfg.Excludes()
	if len(got) != 1 || got[0] != "stale-" {
		t.Fatalf("excludes = %v, want only stale-", got)
	}
}

func TestAdminAccountPatchKeyMovesUsage(t *testing.T) {
	srv, pool, _, _, usage, _ := newAdminTestEnv(t)
	acct, _ := pool.Add("main", "cc-old-key", true)
	oldID := acct.ID
	usage.Recorder(oldID, "").Record(9, 8, 0, 0)

	resp, payload := adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+oldID, "admin-pass-123",
		map[string]any{"api_key": "cc-new-key"})
	if resp.StatusCode != 200 {
		t.Fatalf("patch status = %d: %v", resp.StatusCode, payload)
	}
	newID := payload["id"].(string)
	if newID != accountID("cc-new-key") {
		t.Fatalf("new id = %q", newID)
	}
	if usage.AccountUsage(oldID).Requests != 0 {
		t.Fatal("old ID still has counters")
	}
	if got := usage.AccountUsage(newID); got.Requests != 1 || got.PromptTokens != 9 {
		t.Fatalf("moved usage = %+v", got)
	}

	saved := loadConfigForTest(t)
	found := false
	for _, a := range saved.CommandCode.Accounts {
		if a.APIKey == "cc-new-key" && a.Name == "main" {
			found = true
		}
	}
	if !found {
		t.Fatalf("persisted accounts missing updated key: %+v", saved.CommandCode.Accounts)
	}

	// Patching to a key owned by another account is rejected.
	if _, err := pool.Add("other", "cc-taken-key", true); err != nil {
		t.Fatal(err)
	}
	resp, _ = adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+newID, "admin-pass-123",
		map[string]any{"api_key": "cc-taken-key"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate key patch status = %d, want 409", resp.StatusCode)
	}
}

func TestOAuthDisplayNamePrefersUser(t *testing.T) {
	cb := oauthCallback{UserName: "dev@example.com", KeyName: "my-cli-key"}
	if got := cb.displayName(); got != "dev@example.com" {
		t.Fatalf("displayName = %q", got)
	}
	if got := (oauthCallback{KeyName: "only-key"}).displayName(); got != "only-key" {
		t.Fatalf("displayName fallback = %q", got)
	}
	if got := (oauthCallback{}).displayName(); got != "" {
		t.Fatalf("empty displayName = %q", got)
	}
}

func loadConfigForTest(t *testing.T) *Config {
	t.Helper()
	cfg, err := loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestAdminNewModelsDefaultHideAndSwitch(t *testing.T) {
	srv, _, _, cfg, _, _ := newAdminTestEnv(t)
	modelCatalog = []ModelInfo{
		{ID: "model-a", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
		{ID: "model-b", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
		{ID: "vendor/model-c", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
	}
	t.Cleanup(func() { modelCatalog = nil })

	// Hide model-b in default "expose" mode.
	resp, _ := adminRequest(t, srv, "PUT", "/admin/api/models", "admin-pass-123",
		map[string]any{"exposed": []string{"model-a", "vendor/model-c"}})
	if resp.StatusCode != 200 {
		t.Fatalf("put models status = %d", resp.StatusCode)
	}

	// Switch new_models_default to "hide" via settings.
	resp, payload := adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123",
		map[string]any{"new_models_default": "hide"})
	if resp.StatusCode != 200 {
		t.Fatalf("put settings status = %d: %v", resp.StatusCode, payload)
	}
	if rr := payload["restart_required"].([]any); len(rr) != 0 {
		t.Fatalf("restart_required = %v, want empty", rr)
	}
	if got := payload["settings"].(map[string]any)["new_models_default"]; got != "hide" {
		t.Fatalf("settings.new_models_default = %v, want hide", got)
	}

	// Existing visibility is preserved.
	if !cfg.IsModelExposed("model-a") || cfg.IsModelExposed("model-b") || !cfg.IsModelExposed("vendor/model-c") {
		t.Fatalf("existing model visibility not preserved after switch")
	}
	if !cfg.IsModelExposed("model-c") {
		t.Fatalf("expected unprefixed model-c to resolve to vendor/model-c and be exposed")
	}

	// Simulate upstream adding model-d and model-a-pro: both must be hidden by default,
	// and model-a must not prefix-match model-a-pro.
	modelCatalog = append(modelCatalog,
		ModelInfo{ID: "model-d", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
		ModelInfo{ID: "model-a-pro", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
	)
	if cfg.IsModelExposed("model-d") || cfg.IsModelExposed("model-a-pro") {
		t.Fatalf("newly added models should be hidden in hide mode")
	}

	// /v1/models omits hidden models.
	rec := httptest.NewRecorder()
	handleModels(cfg)(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var list ModelList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 2 || list.Data[0].ID != "model-a" || list.Data[1].ID != "vendor/model-c" {
		t.Fatalf("/v1/models = %+v, want [model-a, vendor/model-c]", list.Data)
	}

	// Expose model-d via PUT /admin/api/models and verify persistence.
	resp, _ = adminRequest(t, srv, "PUT", "/admin/api/models", "admin-pass-123",
		map[string]any{"exposed": []string{"model-a", "vendor/model-c", "model-d"}})
	if resp.StatusCode != 200 {
		t.Fatalf("put models in hide mode status = %d", resp.StatusCode)
	}
	if !cfg.IsModelExposed("model-d") || cfg.IsModelExposed("model-a-pro") {
		t.Fatalf("model-d should be exposed and model-a-pro hidden")
	}
	saved := loadConfigForTest(t)
	if saved.NewModelsPolicy() != NewModelsHide || len(saved.Exposed()) != 3 {
		t.Fatalf("saved config policy=%s exposed=%v", saved.NewModelsPolicy(), saved.Exposed())
	}

	// Switch back to "expose": model-b and model-a-pro remain hidden,
	// while a newly added model-e is automatically exposed.
	resp, _ = adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123",
		map[string]any{"new_models_default": "expose"})
	if resp.StatusCode != 200 {
		t.Fatalf("switch back to expose status = %d", resp.StatusCode)
	}
	modelCatalog = append(modelCatalog, ModelInfo{ID: "model-e", Object: "model", Created: 1700000000, OwnedBy: "commandcode"})
	if cfg.IsModelExposed("model-b") || cfg.IsModelExposed("model-a-pro") {
		t.Fatalf("previously hidden models must stay hidden after switching back to expose")
	}
	if !cfg.IsModelExposed("model-e") {
		t.Fatalf("new model-e should be exposed by default in expose mode")
	}
}

func TestAdminSettingsRejectsInvalidNewModelsDefault(t *testing.T) {
	srv, _, _, _, _, _ := newAdminTestEnv(t)
	resp, _ := adminRequest(t, srv, "PUT", "/admin/api/settings", "admin-pass-123",
		map[string]any{"new_models_default": "invalid"})
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestHandleModelsWithPoolPlanIntersection(t *testing.T) {
	zdrTrue := true
	proPlan := "individual-pro"
	setModelCatalog([]ModelInfo{
		{
			ID:               "deepseek/deepseek-v4-flash",
			Object:           "model",
			Category:         "opensource",
			MaxOutputTokens:  8192,
			InputModalities:  []string{"text"},
			ReasoningEfforts: []string{"low", "high"},
			ZDR:              &zdrTrue,
		},
		{
			ID:               "anthropic/claude-opus-4-6",
			Object:           "model",
			Category:         "premium",
			MinimumPlan:      &proPlan,
			MaxOutputTokens:  32000,
			InputModalities:  []string{"text", "image"},
			ReasoningEfforts: []string{"low", "medium", "high"},
		},
		{
			ID:       "internal/hidden-model",
			Object:   "model",
			Hidden:   true,
			Category: "opensource",
		},
		{
			ID:       "openai/gpt-4o",
			Object:   "model",
			Category: "premium",
		},
	})
	t.Cleanup(func() { setModelCatalog(nil) })

	cfg := &Config{}
	cfg.SetExcludes([]string{"gpt-"})

	pool := NewAccountPool(nil)
	acctPro, _ := pool.Add("pro", "cc-pro-key", true)
	acctGo, _ := pool.Add("go", "cc-go-key", true)
	acctDisabledGo, _ := pool.Add("disabled-go", "cc-disabled-go", false)

	usage := &UsageTracker{}
	quotas := NewQuotaService(nil, pool, usage)

	decodeIDs := func() []string {
		rec := httptest.NewRecorder()
		handleModelsWithPool(cfg, pool, quotas)(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/models status = %d", rec.Code)
		}
		var list ModelList
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(list.Data))
		for i, m := range list.Data {
			ids[i] = m.ID
		}
		return ids
	}

	// 1) Before any enabled account has quota/plan info, fail open (still filters Hidden & exclude_models).
	usage.SetQuota(acctDisabledGo.ID, &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-go"}})
	ids := decodeIDs()
	if len(ids) != 2 || ids[0] != "deepseek/deepseek-v4-flash" || ids[1] != "anthropic/claude-opus-4-6" {
		t.Fatalf("fail-open ids = %v, want [deepseek/deepseek-v4-flash anthropic/claude-opus-4-6]", ids)
	}

	// 2) Enabled Pro account alone allows both opensource and premium.
	usage.SetQuota(acctPro.ID, &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-pro"}})
	ids = decodeIDs()
	if len(ids) != 2 || ids[0] != "deepseek/deepseek-v4-flash" || ids[1] != "anthropic/claude-opus-4-6" {
		t.Fatalf("pro-only ids = %v, want [deepseek/deepseek-v4-flash anthropic/claude-opus-4-6]", ids)
	}

	// 3) Enabled Go account narrows the pool intersection to opensource only.
	usage.SetQuota(acctGo.ID, &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-go"}})
	ids = decodeIDs()
	if len(ids) != 1 || ids[0] != "deepseek/deepseek-v4-flash" {
		t.Fatalf("pro+go intersection ids = %v, want [deepseek/deepseek-v4-flash]", ids)
	}

	// 4) Extra credits on the Go account unlock premium models across the pool.
	free := 5.0
	usage.SetQuota(acctGo.ID, &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-go"}, FreeCredits: &free})
	ids = decodeIDs()
	if len(ids) != 2 || ids[0] != "deepseek/deepseek-v4-flash" || ids[1] != "anthropic/claude-opus-4-6" {
		t.Fatalf("pro+go-credits ids = %v, want [deepseek/deepseek-v4-flash anthropic/claude-opus-4-6]", ids)
	}

	// 5) Disabling the Go account (without credits) keeps Pro models in /v1/models.
	usage.SetQuota(acctGo.ID, &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-go"}})
	pool.SetEnabled(acctGo.ID, false)
	ids = decodeIDs()
	if len(ids) != 2 || ids[0] != "deepseek/deepseek-v4-flash" || ids[1] != "anthropic/claude-opus-4-6" {
		t.Fatalf("pro+disabled-go ids = %v, want [deepseek/deepseek-v4-flash anthropic/claude-opus-4-6]", ids)
	}
}

func TestAdminModelsMetadataAndPlanIntersection(t *testing.T) {
	srv, pool, _, _, usage, _ := newAdminTestEnv(t)

	zdrTrue := true
	maxPlan := "individual-max"
	setModelCatalog([]ModelInfo{
		{
			ID:               "deepseek/deepseek-v4-flash",
			Object:           "model",
			Category:         "opensource",
			MaxOutputTokens:  8192,
			InputModalities:  []string{"text"},
			ReasoningEfforts: []string{"low"},
			ZDR:              &zdrTrue,
		},
		{
			ID:               "anthropic/claude-opus-4-6",
			Object:           "model",
			Category:         "premium",
			MinimumPlan:      &maxPlan,
			MaxOutputTokens:  32000,
			InputModalities:  []string{"text", "image"},
			ReasoningEfforts: []string{"low", "high"},
		},
		{
			ID:             "special/extra-only",
			Object:         "model",
			Category:       "premium",
			MinimumPlanSet: true,
		},
		{
			ID:       "internal/hidden",
			Object:   "model",
			Category: "opensource",
			Hidden:   true,
		},
	})
	t.Cleanup(func() { setModelCatalog(nil) })

	// Before any account has quota, plan_intersection_active is false and all models have in_plan_intersection=true.
	resp, payload := adminRequest(t, srv, "GET", "/admin/api/models", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /admin/api/models status = %d", resp.StatusCode)
	}
	if payload["plan_intersection_active"].(bool) {
		t.Fatalf("expected plan_intersection_active=false before quota sync")
	}
	if int(payload["plan_intersection_count"].(float64)) != 0 {
		t.Fatalf("expected plan_intersection_count=0, got %v", payload["plan_intersection_count"])
	}

	// Add an enabled Pro account: deepseek is in intersection, max/extra/hidden are not.
	acct, _ := pool.Add("pro", "cc-pro-key", true)
	usage.SetQuota(acct.ID, &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-pro"}})

	resp, payload = adminRequest(t, srv, "GET", "/admin/api/models", "admin-pass-123", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /admin/api/models status = %d", resp.StatusCode)
	}
	if !payload["plan_intersection_active"].(bool) {
		t.Fatalf("expected plan_intersection_active=true")
	}
	if got := int(payload["plan_intersection_count"].(float64)); got != 1 {
		t.Fatalf("plan_intersection_count = %d, want 1", got)
	}

	byID := map[string]map[string]any{}
	for _, raw := range payload["models"].([]any) {
		m := raw.(map[string]any)
		byID[m["id"].(string)] = m
	}

	ds := byID["deepseek/deepseek-v4-flash"]
	if ds["category"] != "opensource" || ds["vision"].(bool) || !ds["thinking"].(bool) || !ds["zdr"].(bool) || ds["hidden"].(bool) || !ds["in_plan_intersection"].(bool) {
		t.Fatalf("unexpected deepseek metadata: %#v", ds)
	}
	if int(ds["max_output_tokens"].(float64)) != 8192 {
		t.Fatalf("deepseek max_output_tokens = %v, want 8192", ds["max_output_tokens"])
	}

	opus := byID["anthropic/claude-opus-4-6"]
	if opus["minimum_plan"] != "Max" || !opus["vision"].(bool) || !opus["thinking"].(bool) || opus["in_plan_intersection"].(bool) {
		t.Fatalf("unexpected opus metadata: %#v", opus)
	}

	extra := byID["special/extra-only"]
	if extra["minimum_plan"] != "Extra usage" || extra["in_plan_intersection"].(bool) {
		t.Fatalf("unexpected extra metadata: %#v", extra)
	}

	hid := byID["internal/hidden"]
	if !hid["hidden"].(bool) || hid["in_plan_intersection"].(bool) {
		t.Fatalf("unexpected hidden metadata: %#v", hid)
	}
}
