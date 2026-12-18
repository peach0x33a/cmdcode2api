package app

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"cmdcode2api/internal/i18n"
)

// registerAdminRoutes wires the admin JSON API used by the WebUI. It must be
// mounted behind adminAuth.
func registerAdminRoutes(mux *http.ServeMux, cc *CCClient, pool *AccountPool, keys *ClientKeyPool, cfg *Config, usage *UsageTracker, ring *logRing, quotas *QuotaService) {
	mux.HandleFunc("GET /admin/api/overview", handleAdminOverview(cfg, pool, keys, usage))
	mux.HandleFunc("GET /admin/api/accounts", handleAdminAccountsList(pool, usage))
	mux.HandleFunc("POST /admin/api/accounts", handleAdminAccountAdd(pool, cfg, usage, quotas))
	mux.HandleFunc("PATCH /admin/api/accounts/{id}", handleAdminAccountPatch(pool, cfg, usage, quotas))
	mux.HandleFunc("DELETE /admin/api/accounts/{id}", handleAdminAccountDelete(pool, cfg, usage))
	mux.HandleFunc("POST /admin/api/accounts/{id}/quota/refresh", handleAdminAccountQuotaRefresh(pool, usage, quotas))
	mux.HandleFunc("POST /admin/api/accounts/{id}/test", handleAdminAccountTest(pool, cc))
	mux.HandleFunc("POST /admin/api/quotas/refresh", handleAdminQuotaRefreshAll(pool, usage, quotas))
	mux.HandleFunc("GET /admin/api/models", handleAdminModelsGet(cfg, pool, quotas))
	mux.HandleFunc("PUT /admin/api/models", handleAdminModelsPut(cfg))
	mux.HandleFunc("GET /admin/api/keys", handleAdminKeysList(keys, usage))
	mux.HandleFunc("POST /admin/api/keys", handleAdminKeyAdd(keys, cfg, usage))
	mux.HandleFunc("PATCH /admin/api/keys/{id}", handleAdminKeyPatch(keys, cfg, usage))
	mux.HandleFunc("DELETE /admin/api/keys/{id}", handleAdminKeyDelete(keys, cfg, usage))
	mux.HandleFunc("GET /admin/api/keys/{id}/reveal", handleAdminKeyReveal(keys))
	mux.HandleFunc("GET /admin/api/settings", handleAdminSettingsGet(cfg))
	mux.HandleFunc("PUT /admin/api/settings", handleAdminSettingsPut(cfg, cc, pool))
	mux.HandleFunc("GET /admin/api/logs", handleAdminLogs(ring))
	mux.HandleFunc("POST /admin/api/oauth/start", handleAdminOAuthStart(pool, cfg, quotas))
	mux.HandleFunc("GET /admin/api/oauth/status", handleAdminOAuthStatus(pool))
	mux.HandleFunc("POST /admin/api/oauth/complete", handleAdminOAuthComplete(pool, cfg, quotas))
	mux.HandleFunc("POST /admin/api/oauth/cancel", handleAdminOAuthCancel())
}

func writeAdminJSON(w http.ResponseWriter, status int, payload any) {
	// Admin responses can carry credentials (key reveal, masks) — never cache.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(payload)
}

// writeAdminError answers with an error message localized for the caller's
// Accept-Language. Messages are written in English at the call site; English is
// also the fallback, so an unsupported language changes nothing.
func writeAdminError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeAdminJSON(w, status, map[string]any{"error": i18n.Message(i18n.FromRequest(r), msg)})
}

func subtleConstantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// adminAccount merges the ephemeral health view with durable usage counters
// and the cached quota snapshot.
type adminAccount struct {
	AccountView
	UsageSnapshotEntry
	Quota               *QuotaSnapshot `json:"quota,omitempty"`
	Boosted             *BoostedView   `json:"boosted,omitempty"`
	AvailableModels     []string       `json:"available_models"`
	AvailableModelCount int            `json:"available_model_count"`
}

func poolAllowedModels(pool *AccountPool, quota *QuotaService, catalog []ModelInfo) map[string]bool {
	if pool == nil || quota == nil || quota.usage == nil {
		return nil
	}
	var snaps []*QuotaSnapshot
	for _, a := range pool.List() {
		if a.Enabled {
			snaps = append(snaps, quota.usage.Quota(a.ID))
		}
	}
	return PoolIntersectModels(snaps, catalog)
}

// handleModelsWithPool serves /v1/models filtered by catalog hidden flags,
// config exposure rules, and the enabled-account plan intersection.
func handleModelsWithPool(cfg *Config, pool *AccountPool, quota *QuotaService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		catalog := getModelCatalog()
		allowed := poolAllowedModels(pool, quota, catalog)
		filtered := make([]ModelInfo, 0, len(catalog))
		for _, m := range catalog {
			if m.Hidden {
				continue
			}
			if cfg != nil && !cfg.IsModelExposed(m.ID) {
				continue
			}
			if allowed != nil && !allowed[m.ID] {
				continue
			}
			filtered = append(filtered, m)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ModelList{Object: "list", Data: filtered})
	}
}

// localizeQuotaSnapshot returns a shallow copy of snap with the user-facing
// error texts (LastError, Failures) translated to the request language. The
// stored snapshot keeps English sources; only the admin API copy is localized.
// English returns the snapshot unchanged, matching i18n's EN-is-source design.
func localizeQuotaSnapshot(lang i18n.Lang, snap *QuotaSnapshot) *QuotaSnapshot {
	if snap == nil || lang == i18n.EN || (snap.LastError == "" && len(snap.Failures) == 0) {
		return snap
	}
	out := *snap
	if out.LastError != "" {
		out.LastError = i18n.Message(lang, out.LastError)
	}
	if len(out.Failures) > 0 {
		out.Failures = make([]string, len(snap.Failures))
		for i, f := range snap.Failures {
			out.Failures[i] = i18n.Message(lang, f)
		}
	}
	return &out
}

func buildAdminAccount(v AccountView, usage *UsageTracker, lang i18n.Lang, catalog []ModelInfo) adminAccount {
	rawSnap := usage.Quota(v.ID)
	snap := localizeQuotaSnapshot(lang, rawSnap)
	avail := AccountAvailableModels(rawSnap, catalog)
	return adminAccount{
		AccountView:         v,
		UsageSnapshotEntry:  usage.AccountUsage(v.ID),
		Quota:               snap,
		Boosted:             BoostedFor(snap),
		AvailableModels:     avail,
		AvailableModelCount: len(avail),
	}
}

func adminAccountViews(pool *AccountPool, usage *UsageTracker, r *http.Request) []adminAccount {
	views := pool.Views()
	lang := i18n.FromRequest(r)
	catalog := getModelCatalog()
	out := make([]adminAccount, 0, len(views))
	for _, v := range views {
		out = append(out, buildAdminAccount(v, usage, lang, catalog))
	}
	return out
}

func handleAdminOverview(cfg *Config, pool *AccountPool, keys *ClientKeyPool, usage *UsageTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		total, enabled, rateLimited := pool.Stats()
		keyTotal, keyEnabled := keys.Stats()
		catalog := getModelCatalog()
		loaded := len(catalog)
		available := 0
		for _, m := range catalog {
			if cfg.IsModelExposed(m.ID) {
				available++
			}
		}
		overview := adminOverview{
			Version:       Version,
			UptimeSeconds: int64(time.Since(serverStartedAt).Seconds()),
			Listen:        fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
			WebUI:         cfg.WebUIEnabled(),
			Usage:         usage.Snapshot(),
		}
		overview.Accounts = adminAccountsSummary{Total: total, Enabled: enabled, RateLimited: rateLimited}
		overview.Keys = adminKeysSummary{Total: keyTotal, Enabled: keyEnabled}
		overview.Models = adminModelsSummary{Loaded: loaded, Available: available}
		overview.Quotas = quotaSummary(pool, usage)
		writeAdminJSON(w, 200, overview)
	}
}

type adminOverview struct {
	Version       string               `json:"version"`
	UptimeSeconds int64                `json:"uptime_seconds"`
	Listen        string               `json:"listen"`
	WebUI         bool                 `json:"webui"`
	Usage         UsageSnapshot        `json:"usage"`
	Accounts      adminAccountsSummary `json:"accounts"`
	Keys          adminKeysSummary     `json:"keys"`
	Models        adminModelsSummary   `json:"models"`
	Quotas        adminQuotaSummary    `json:"quotas"`
}

type adminKeysSummary struct {
	Total   int `json:"total"`
	Enabled int `json:"enabled"`
}

type adminAccountsSummary struct {
	Total       int `json:"total"`
	Enabled     int `json:"enabled"`
	RateLimited int `json:"rate_limited"`
}

type adminModelsSummary struct {
	Loaded    int `json:"loaded"`
	Available int `json:"available"`
}

type adminQuotaSummary struct {
	Synced        int        `json:"synced"`
	Exceeded      int        `json:"exceeded"`
	LowBalance    int        `json:"low_balance"`
	LastCheckedAt *time.Time `json:"last_checked_at,omitempty"`
}

// quotaSummary aggregates the cached quota snapshots across the pool.
func quotaSummary(pool *AccountPool, usage *UsageTracker) adminQuotaSummary {
	var summary adminQuotaSummary
	var latest time.Time
	for _, view := range pool.Views() {
		snap := usage.Quota(view.ID)
		if snap == nil {
			continue
		}
		summary.Synced++
		if snap.Blocked() {
			summary.Exceeded++
		}
		if snap.BelowThreshold {
			summary.LowBalance++
		}
		if snap.LastChecked != nil && snap.LastChecked.After(latest) {
			latest = *snap.LastChecked
		}
	}
	if !latest.IsZero() {
		summary.LastCheckedAt = &latest
	}
	return summary
}

func handleAdminAccountsList(pool *AccountPool, usage *UsageTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeAdminJSON(w, 200, map[string]any{"accounts": adminAccountViews(pool, usage, r)})
	}
}

func handleAdminAccountAdd(pool *AccountPool, cfg *Config, usage *UsageTracker, quotas *QuotaService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name   string `json:"name"`
			APIKey string `json:"api_key"`
		}
		if err := decodeJSONBody(w, r, &body); err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}
		body.Name = strings.TrimSpace(body.Name)
		if body.Name == "" {
			body.Name = fmt.Sprintf("account-%d", pool.Len()+1)
		}
		acct, err := pool.Add(body.Name, body.APIKey, true)
		if err != nil {
			writeAdminError(w, r, http.StatusConflict, err.Error())
			return
		}
		if err := persistPool(pool, cfg); err != nil {
			writeAdminError(w, r, 500, "account added but saving config failed: "+err.Error())
			return
		}
		// Started without accounts? The model catalog is empty then; fetch it
		// now so /v1/models and the Models tab fill in immediately.
		if len(getModelCatalog()) == 0 && acct.Enabled {
			FetchProviderModels(cfg.UpstreamBaseURL(), acct.APIKey)
		}
		// The first quota query runs in the background so adding an account
		// stays fast; the UI picks the snapshot up on its next poll.
		quotas.RefreshAsync(acct)
		log.Printf("account %q added via webui", acct.Name)
		writeAdminJSON(w, 201, buildAdminAccount(acct.View(), usage, i18n.FromRequest(r), getModelCatalog()))
	}
}

func handleAdminAccountPatch(pool *AccountPool, cfg *Config, usage *UsageTracker, quotas *QuotaService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var body struct {
			Enabled           *bool    `json:"enabled"`
			Name              *string  `json:"name"`
			APIKey            *string  `json:"api_key"`
			PauseBelowCredits *float64 `json:"pause_below_credits"`
			ZDR               *string  `json:"zdr"`
			MoatCredits       *string  `json:"moat_credits"`
		}
		if err := decodeJSONBody(w, r, &body); err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}
		if body.PauseBelowCredits != nil {
			if *body.PauseBelowCredits < 0 {
				writeAdminError(w, r, 400, "pause_below_credits cannot be negative")
				return
			}
			if !pool.SetPauseBelowCredits(id, *body.PauseBelowCredits) {
				writeAdminError(w, r, 404, "account not found")
				return
			}
		}
		if body.ZDR != nil {
			mode, ok := normalizeZDRMode(*body.ZDR)
			if !ok {
				writeAdminError(w, r, 400, "zdr must be \"inherit\", \"on\", or \"off\"")
				return
			}
			if !pool.SetZDR(id, mode) {
				writeAdminError(w, r, 404, "account not found")
				return
			}
		}
		if body.MoatCredits != nil {
			mode, ok := normalizeMoatCreditsMode(*body.MoatCredits)
			if !ok {
				writeAdminError(w, r, 400, "moat_credits must be \"inherit\", \"on\", or \"off\"")
				return
			}
			if !pool.SetMoatCredits(id, mode) {
				writeAdminError(w, r, 404, "account not found")
				return
			}
		}
		if body.Enabled != nil && !pool.SetEnabled(id, *body.Enabled) {
			writeAdminError(w, r, 404, "account not found")
			return
		}
		if body.Name != nil {
			if !pool.Rename(id, strings.TrimSpace(*body.Name)) {
				writeAdminError(w, r, 404, "account not found")
				return
			}
		}
		keyChanged := false
		if body.APIKey != nil {
			newID, err := pool.SetKey(id, *body.APIKey)
			if err != nil {
				writeAdminError(w, r, http.StatusConflict, err.Error())
				return
			}
			// The ID derives from the key; carry the usage history over, but
			// the cached quota belongs to the old credential and is dropped.
			usage.MoveAccount(id, newID)
			usage.DropQuota(id)
			id = newID
			keyChanged = true
		}
		if err := persistPool(pool, cfg); err != nil {
			writeAdminError(w, r, 500, "saving config failed: "+err.Error())
			return
		}
		acct := pool.Get(id)
		if keyChanged && quotas != nil {
			quotas.RefreshAsync(acct)
		}
		writeAdminJSON(w, 200, buildAdminAccount(acct.View(), usage, i18n.FromRequest(r), getModelCatalog()))
	}
}

func handleAdminAccountDelete(pool *AccountPool, cfg *Config, usage *UsageTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !pool.Remove(id) {
			writeAdminError(w, r, 404, "account not found")
			return
		}
		usage.DropAccount(id)
		if err := persistPool(pool, cfg); err != nil {
			writeAdminError(w, r, 500, "saving config failed: "+err.Error())
			return
		}
		writeAdminJSON(w, 200, map[string]any{"deleted": true})
	}
}

// handleAdminAccountQuotaRefresh refreshes one account's quota synchronously
// and returns the updated account row.
func handleAdminAccountQuotaRefresh(pool *AccountPool, usage *UsageTracker, quotas *QuotaService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		acct := pool.Get(r.PathValue("id"))
		if acct == nil {
			writeAdminError(w, r, 404, "account not found")
			return
		}
		if quotas == nil {
			writeAdminError(w, r, http.StatusServiceUnavailable, "quota service unavailable")
			return
		}
		quotas.RefreshAccount(r.Context(), acct)
		writeAdminJSON(w, 200, buildAdminAccount(acct.View(), usage, i18n.FromRequest(r), getModelCatalog()))
	}
}

// handleAdminQuotaRefreshAll refreshes every account's quota, or a single one
// synchronously when the body carries an id. Refreshing all returns 202
// immediately and runs in the background — the WebUI polls and picks the
// snapshots up as they land.
func handleAdminQuotaRefreshAll(pool *AccountPool, usage *UsageTracker, quotas *QuotaService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if quotas == nil {
			writeAdminError(w, r, http.StatusServiceUnavailable, "quota service unavailable")
			return
		}
		var body struct {
			ID string `json:"id"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
		}
		if body.ID != "" {
			acct := pool.Get(body.ID)
			if acct == nil {
				writeAdminError(w, r, 404, "account not found")
				return
			}
			quotas.RefreshAccount(r.Context(), acct)
			writeAdminJSON(w, 200, map[string]any{"accounts": adminAccountViews(pool, usage, r)})
			return
		}
		queued := quotas.RefreshAllAsync()
		writeAdminJSON(w, http.StatusAccepted, map[string]any{"started": true, "accounts": queued})
	}
}

// ====== model exposure ======

type adminModel struct {
	ID                 string `json:"id"`
	Exposed            bool   `json:"exposed"`
	Category           string `json:"category,omitempty"`
	MinimumPlan        string `json:"minimum_plan,omitempty"`
	MaxOutputTokens    int    `json:"max_output_tokens,omitempty"`
	Vision             bool   `json:"vision"`
	Thinking           bool   `json:"thinking"`
	ZDR                *bool  `json:"zdr,omitempty"`
	Hidden             bool   `json:"hidden"`
	InPlanIntersection bool   `json:"in_plan_intersection"`
}

func hasVision(m ModelInfo) bool {
	for _, mod := range m.InputModalities {
		if strings.EqualFold(strings.TrimSpace(mod), "image") {
			return true
		}
	}
	return false
}

// handleAdminModelsGet lists every loaded upstream model together with its
// exposure state, catalog capabilities, and pool plan intersection status.
func handleAdminModelsGet(cfg *Config, pool *AccountPool, quota *QuotaService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		catalog := getModelCatalog()
		allowed := poolAllowedModels(pool, quota, catalog)
		models := make([]adminModel, 0, len(catalog))
		for _, m := range catalog {
			var zdr *bool
			if m.ZDR != nil {
				v := *m.ZDR
				zdr = &v
			}
			models = append(models, adminModel{
				ID:                 m.ID,
				Exposed:            cfg.IsModelExposed(m.ID),
				Category:           m.Category,
				MinimumPlan:        ModelMinimumPlanLabel(m),
				MaxOutputTokens:    m.MaxOutputTokens,
				Vision:             hasVision(m),
				Thinking:           len(m.ReasoningEfforts) > 0,
				ZDR:                zdr,
				Hidden:             m.Hidden,
				InPlanIntersection: allowed == nil || allowed[m.ID],
			})
		}
		writeAdminJSON(w, 200, map[string]any{
			"models":                   models,
			"exclude_models":           cfg.Excludes(),
			"expose_models":            cfg.Exposed(),
			"new_models_default":       cfg.NewModelsPolicy(),
			"plan_intersection_active": allowed != nil,
			"plan_intersection_count":  len(allowed),
		})
	}
}

// handleAdminModelsPut sets the exposed model set. In "expose" mode it updates
// exclude_models (keeping non-catalog prefix entries); in "hide" mode it
// updates expose_models (keeping non-catalog explicit entries).
func handleAdminModelsPut(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Exposed []string `json:"exposed"`
		}
		if err := decodeJSONBody(w, r, &body); err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}
		exposed := make(map[string]bool, len(body.Exposed))
		for _, id := range body.Exposed {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				exposed[trimmed] = true
			}
		}

		catalog := getModelCatalog()
		policy := cfg.NewModelsPolicy()
		if policy == NewModelsHide {
			nextExposed := make([]string, 0, len(body.Exposed))
			known := make(map[string]bool, len(catalog))
			seen := make(map[string]bool, len(body.Exposed))
			if len(catalog) > 0 {
				for _, m := range catalog {
					known[m.ID] = true
					if exposed[m.ID] && !seen[m.ID] {
						nextExposed = append(nextExposed, m.ID)
						seen[m.ID] = true
					}
				}
				for _, e := range cfg.Exposed() {
					if !known[e] && !seen[e] {
						nextExposed = append(nextExposed, e)
						seen[e] = true
					}
				}
			} else {
				for _, id := range body.Exposed {
					id = strings.TrimSpace(id)
					if id != "" && !seen[id] {
						nextExposed = append(nextExposed, id)
						seen[id] = true
					}
				}
			}
			cfg.SetExposed(nextExposed)
		} else {
			excludes := make([]string, 0, len(catalog))
			known := make(map[string]bool, len(catalog))
			for _, m := range catalog {
				known[m.ID] = true
				if !exposed[m.ID] {
					excludes = append(excludes, m.ID)
				}
			}
			for _, e := range cfg.Excludes() {
				if known[e] {
					continue
				}
				matchesCatalog := false
				for id := range known {
					if isModelExcluded(id, []string{e}) {
						matchesCatalog = true
						break
					}
				}
				if !matchesCatalog {
					excludes = append(excludes, e)
				}
			}
			cfg.SetExcludes(excludes)
		}

		if err := saveConfig(configFile, cfg); err != nil {
			writeAdminError(w, r, 500, "applied but saving config failed: "+err.Error())
			return
		}
		log.Printf("model exposure updated via webui (policy=%s, %d exposed)", policy, len(exposed))
		writeAdminJSON(w, 200, map[string]any{
			"ok":                 true,
			"new_models_default": policy,
			"exclude_models":     cfg.Excludes(),
			"expose_models":      cfg.Exposed(),
		})
	}
}

// ====== client keys ======

// adminKey merges the masked client key view with its durable usage
// counters. The full value is only available at creation and via the
// reveal endpoint.
type adminKey struct {
	ClientKeyView
	UsageSnapshotEntry
}

func adminKeyViews(keys *ClientKeyPool, usage *UsageTracker) []adminKey {
	views := keys.Views()
	out := make([]adminKey, 0, len(views))
	for _, v := range views {
		out = append(out, adminKey{ClientKeyView: v, UsageSnapshotEntry: usage.ClientKeyUsage(v.ID)})
	}
	return out
}

func handleAdminKeysList(keys *ClientKeyPool, usage *UsageTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{"keys": adminKeyViews(keys, usage)}
		if noAuthUsage := usage.ClientKeyUsage(noAuthClientKeyID); noAuthUsage.hasData() {
			payload["no_auth"] = noAuthUsage
		}
		writeAdminJSON(w, 200, payload)
	}
}

func handleAdminKeyAdd(keys *ClientKeyPool, cfg *Config, usage *UsageTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 客户端密钥由服务端生成，不接受外部指定值。
		var body struct {
			Name string `json:"name"`
		}
		if err := decodeJSONBody(w, r, &body); err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}
		body.Name = strings.TrimSpace(body.Name)
		if body.Name == "" {
			body.Name = fmt.Sprintf("key-%d", keys.Len()+1)
		}
		key, err := keys.Add(body.Name, "", true)
		if err != nil {
			writeAdminError(w, r, http.StatusConflict, err.Error())
			return
		}
		if err := persistKeys(keys, cfg); err != nil {
			writeAdminError(w, r, 500, "key created but saving config failed: "+err.Error())
			return
		}
		log.Printf("client key %q added via webui", key.Name)
		// The full key value is returned exactly once, at creation.
		writeAdminJSON(w, 201, map[string]any{
			"id":         key.ID,
			"name":       key.Name,
			"key":        key.Key,
			"enabled":    key.Enabled,
			"key_masked": key.MaskedKey(),
		})
	}
}

// handleAdminKeyReveal returns the full key value for one key, on demand.
func handleAdminKeyReveal(keys *ClientKeyPool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := keys.Get(r.PathValue("id"))
		if key == nil {
			writeAdminError(w, r, 404, "key not found")
			return
		}
		writeAdminJSON(w, 200, map[string]any{"id": key.ID, "key": key.Key})
	}
}

func handleAdminKeyPatch(keys *ClientKeyPool, cfg *Config, usage *UsageTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var body struct {
			Enabled *bool   `json:"enabled"`
			Name    *string `json:"name"`
		}
		if err := decodeJSONBody(w, r, &body); err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}
		if body.Enabled != nil && !keys.SetEnabled(id, *body.Enabled) {
			writeAdminError(w, r, 404, "key not found")
			return
		}
		if body.Name != nil {
			if !keys.Rename(id, strings.TrimSpace(*body.Name)) {
				writeAdminError(w, r, 404, "key not found")
				return
			}
		}
		if err := persistKeys(keys, cfg); err != nil {
			writeAdminError(w, r, 500, "saving config failed: "+err.Error())
			return
		}
		key := keys.Get(id)
		writeAdminJSON(w, 200, adminKey{ClientKeyView: key.View(), UsageSnapshotEntry: usage.ClientKeyUsage(id)})
	}
}

func handleAdminKeyDelete(keys *ClientKeyPool, cfg *Config, usage *UsageTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !keys.Remove(id) {
			writeAdminError(w, r, 404, "key not found")
			return
		}
		usage.DropClientKey(id)
		if err := persistKeys(keys, cfg); err != nil {
			writeAdminError(w, r, 500, "saving config failed: "+err.Error())
			return
		}
		writeAdminJSON(w, 200, map[string]any{"deleted": true})
	}
}

// handleAdminAccountTest probes the upstream with one account's key so the
// user can validate a credential without sending a chat request.
func handleAdminAccountTest(pool *AccountPool, cc *CCClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		acct := pool.Get(r.PathValue("id"))
		if acct == nil {
			writeAdminError(w, r, 404, "account not found")
			return
		}
		result := testAccountKey(cc.BaseURLValue(), acct.APIKey)
		writeAdminJSON(w, 200, result)
	}
}

type accountTestResult struct {
	OK        bool   `json:"ok"`
	Status    int    `json:"status,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
	Models    int    `json:"models,omitempty"`
	Error     string `json:"error,omitempty"`
}

func testAccountKey(baseURL, apiKey string) accountTestResult {
	result := accountTestResult{}
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", strings.TrimRight(baseURL, "/")+"/provider/v1/models", nil)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	setCCHeaders(req.Header, apiKey)

	start := time.Now()
	resp, err := client.Do(req)
	result.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer resp.Body.Close()
	result.Status = resp.StatusCode
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024))
		result.Error = strings.TrimSpace(string(body))
		return result
	}
	var list CCProviderModelList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		result.Error = "decode response: " + err.Error()
		return result
	}
	result.OK = true
	result.Models = len(list.Data)
	return result
}

func handleAdminSettingsGet(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeAdminJSON(w, 200, adminSettingsFrom(cfg))
	}
}

func adminSettingsFrom(cfg *Config) adminSettings {
	return adminSettings{
		BaseURL:                cfg.UpstreamBaseURL(),
		ExcludeModels:          cfg.Excludes(),
		NewModelsDefault:       cfg.NewModelsPolicy(),
		ZDR:                    cfg.ZDRMode(),
		MoatCredits:            cfg.MoatCreditsMode(),
		DisableSessionIdentity: cfg.SessionIdentityDisabled(),
		Host:                   cfg.Host,
		Port:                   cfg.Port,
		WebUI:                  cfg.WebUIEnabled(),
		AdminPasswordSet:       cfg.adminPassword() != "",
	}
}

type adminSettings struct {
	BaseURL                string   `json:"base_url"`
	ExcludeModels          []string `json:"exclude_models"`
	NewModelsDefault       string   `json:"new_models_default"`
	ZDR                    string   `json:"zdr"`
	MoatCredits            string   `json:"moat_credits"`
	DisableSessionIdentity bool     `json:"disable_session_identity"`
	Host                   string   `json:"host"`
	Port                   int      `json:"port"`
	WebUI                  bool     `json:"webui"`
	AdminPasswordSet       bool     `json:"admin_password_set"`
}

type adminSettingsUpdate struct {
	BaseURL                *string   `json:"base_url"`
	ExcludeModels          *[]string `json:"exclude_models"`
	NewModelsDefault       *string   `json:"new_models_default"`
	ZDR                    *string   `json:"zdr"`
	MoatCredits            *string   `json:"moat_credits"`
	DisableSessionIdentity *bool     `json:"disable_session_identity"`
	Host                   *string   `json:"host"`
	Port                   *int      `json:"port"`
	WebUI                  *bool     `json:"webui"`
	AdminPassword          *string   `json:"admin_password"`
	OldPassword            *string   `json:"old_password"`
}

// handleAdminSettingsPut applies settings. exclude_models, base_url,
// disable_session_identity, and the admin password take effect immediately;
// host, port, and webui need a restart, which the response reports back.
func handleAdminSettingsPut(cfg *Config, cc *CCClient, pool *AccountPool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body adminSettingsUpdate
		if err := decodeJSONBody(w, r, &body); err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}
		// 修改管理密码必须提供原密码；错误即拒绝，不泄露当前值。
		if body.AdminPassword != nil && len(strings.TrimSpace(*body.AdminPassword)) < 8 {
			writeAdminError(w, r, 400, "admin_password must be at least 8 characters")
			return
		}
		if body.AdminPassword != nil {
			if body.OldPassword == nil || !subtleConstantTimeEqual(*body.OldPassword, cfg.adminPassword()) {
				writeAdminError(w, r, http.StatusForbidden, "current admin password is incorrect")
				return
			}
		}

		restartRequired := []string{}

		if body.ExcludeModels != nil {
			cfg.SetExcludes(normalizeExcludeModels(*body.ExcludeModels))
		}
		if body.NewModelsDefault != nil {
			policy := strings.ToLower(strings.TrimSpace(*body.NewModelsDefault))
			if policy != NewModelsExpose && policy != NewModelsHide {
				writeAdminError(w, r, 400, "new_models_default must be \"expose\" or \"hide\"")
				return
			}
			cfg.SwitchNewModelsPolicy(policy, getModelCatalog())
		}
		if body.BaseURL != nil {
			url := strings.TrimSpace(*body.BaseURL)
			if url == "" {
				writeAdminError(w, r, 400, "base_url cannot be empty")
				return
			}
			cfg.SetUpstreamBaseURL(url)
			cc.SetBaseURL(url)
		}
		if body.ZDR != nil {
			mode, ok := normalizeGlobalZDRMode(*body.ZDR)
			if !ok {
				writeAdminError(w, r, 400, "zdr must be \"off\", \"on\", or \"passthrough\"")
				return
			}
			cfg.SetZDRMode(mode)
			cc.SetZDRMode(mode)
		}
		if body.MoatCredits != nil {
			mode, ok := normalizeGlobalMoatCreditsMode(*body.MoatCredits)
			if !ok {
				writeAdminError(w, r, 400, "moat_credits must be \"off\", \"on\", or \"passthrough\"")
				return
			}
			cfg.SetMoatCreditsMode(mode)
			cc.SetMoatCreditsMode(mode)
		}
		if body.DisableSessionIdentity != nil {
			cfg.SetSessionIdentityDisabled(*body.DisableSessionIdentity)
			cc.SetSessionIDDisabled(*body.DisableSessionIdentity)
		}
		if body.AdminPassword != nil {
			password := strings.TrimSpace(*body.AdminPassword)
			if len(password) < 8 {
				writeAdminError(w, r, 400, "admin_password must be at least 8 characters")
				return
			}
			// 管理认证就是密码本身：改完即踢出所有已持有的旧凭据。
			cfg.setAdminPassword(password)
		}
		if body.Host != nil && strings.TrimSpace(*body.Host) != "" {
			cfg.Host = strings.TrimSpace(*body.Host)
			restartRequired = append(restartRequired, "host")
		}
		if body.Port != nil && *body.Port > 0 {
			cfg.Port = *body.Port
			restartRequired = append(restartRequired, "port")
		}
		if body.WebUI != nil {
			cfg.WebUI = body.WebUI
			restartRequired = append(restartRequired, "webui")
		}

		// Keep the persisted config consistent with the live pool.
		pool.SyncToConfig(cfg)
		if err := saveConfig(configFile, cfg); err != nil {
			writeAdminError(w, r, 500, "applied but saving config failed: "+err.Error())
			return
		}
		log.Printf("settings updated via webui (restart required: %v)", restartRequired)
		writeAdminJSON(w, 200, map[string]any{
			"settings":         adminSettingsFrom(cfg),
			"restart_required": restartRequired,
		})
	}
}

func normalizeExcludeModels(list []string) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		for _, part := range strings.Split(item, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func handleAdminLogs(ring *logRing) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		after := int64(0)
		if raw := r.URL.Query().Get("after"); raw != "" {
			fmt.Sscanf(raw, "%d", &after)
		}
		entries, last := ring.After(after)
		writeAdminJSON(w, 200, map[string]any{"entries": entries, "last_seq": last})
	}
}

// ====== WebUI OAuth flow management ======

var (
	webOAuthMu   sync.Mutex
	webOAuthFlow *OAuthFlow
)

func handleAdminOAuthStart(pool *AccountPool, cfg *Config, quotas *QuotaService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallbackURL string `json:"callback_url"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&body)
		body.CallbackURL = strings.TrimSpace(body.CallbackURL)

		opts := OAuthOptions{}
		if body.CallbackURL != "" {
			if err := validateCallbackURL(body.CallbackURL); err != nil {
				writeAdminError(w, r, 400, err.Error())
				return
			}
			// 自定义回调走网关自身的公开回调端点，浏览器可达即可，
			// 无需容器内 127.0.0.1:5959 可达。
			opts.CallbackURL = body.CallbackURL
			opts.NoLocalListener = true
		}

		webOAuthMu.Lock()
		if webOAuthFlow != nil && webOAuthFlow.StateName() == "pending" {
			authURL := webOAuthFlow.AuthURL
			webOAuthMu.Unlock()
			writeAdminJSON(w, 200, map[string]any{"state": "pending", "auth_url": authURL, "already_running": true})
			return
		}
		flow, err := StartOAuthFlow(opts)
		if err != nil {
			webOAuthMu.Unlock()
			writeAdminError(w, r, 500, err.Error())
			return
		}
		webOAuthFlow = flow
		webOAuthMu.Unlock()

		go func() {
			cb, err := flow.Wait(oauthTimeout)
			if err != nil {
				log.Printf("[WARN] webui oauth flow ended: %v", err)
				return
			}
			acct, err := addOAuthAccount(pool, cfg, quotas, cb)
			if err != nil {
				log.Printf("[WARN] webui oauth: add account failed: %v", err)
				return
			}
			log.Printf("✓ OAuth account %q added via webui (user %s)", acct.Name, cb.UserName)
		}()

		writeAdminJSON(w, 200, map[string]any{"state": "pending", "auth_url": flow.AuthURL})
	}
}

func handleAdminOAuthStatus(pool *AccountPool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		webOAuthMu.Lock()
		flow := webOAuthFlow
		webOAuthMu.Unlock()

		if flow == nil {
			writeAdminJSON(w, 200, map[string]any{"state": "idle"})
			return
		}
		resp := map[string]any{
			"state":    flow.StateName(),
			"auth_url": flow.AuthURL,
		}
		switch flow.StateName() {
		case "success":
			if cb, ok := flow.Result(); ok {
				if acct := pool.Get(accountID(cb.APIKey)); acct != nil {
					resp["account_id"] = acct.ID
					resp["account_name"] = acct.Name
				}
			}
		case "failed":
			if err := flow.Err(); err != nil {
				resp["error"] = i18n.Message(i18n.FromRequest(r), err.Error())
			}
		}
		writeAdminJSON(w, 200, resp)
	}
}

func handleAdminOAuthCancel() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		webOAuthMu.Lock()
		flow := webOAuthFlow
		webOAuthMu.Unlock()

		if flow != nil && flow.StateName() == "pending" {
			flow.Cancel()
		}
		writeAdminJSON(w, 200, map[string]any{"canceled": true})
	}
}

// addOAuthAccount turns a completed callback into a configured account, then
// persists it. Shared by the redirect callback and the pasted-link path.
func addOAuthAccount(pool *AccountPool, cfg *Config, quotas *QuotaService, cb oauthCallback) (*Account, error) {
	name := cb.displayName()
	if name == "" {
		name = "oauth"
	}
	acct, err := pool.Add(name, cb.APIKey, true)
	if err != nil {
		return nil, err
	}
	if err := persistPool(pool, cfg); err != nil {
		return nil, err
	}
	if len(getModelCatalog()) == 0 && acct.Enabled {
		FetchProviderModels(cfg.UpstreamBaseURL(), acct.APIKey)
	}
	quotas.RefreshAsync(acct)
	return acct, nil
}

// handleAdminOAuthComplete finishes a pending flow from a callback URL the user
// copied out of their browser. When the browser cannot reach the server's
// 127.0.0.1 listener (remote or containerized deployments), Command Code
// redirects to the callback with the credential in the query string; pasting
// that link here is the manual equivalent of letting the redirect land.
//
// The URL is parsed locally, never fetched: the gateway must not issue
// attacker-directed requests. The single-use state token still has to match the
// pending flow, so a forged link cannot inject an account.
func handleAdminOAuthComplete(pool *AccountPool, cfg *Config, quotas *QuotaService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallbackURL string `json:"callback_url"`
		}
		if err := decodeJSONBody(w, r, &body); err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}

		cb, err := ParseCallbackURL(body.CallbackURL)
		if err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}

		webOAuthMu.Lock()
		flow := webOAuthFlow
		webOAuthMu.Unlock()
		if flow == nil {
			writeAdminError(w, r, 400, "no pending OAuth flow")
			return
		}
		if flow.StateName() != "pending" {
			writeAdminError(w, r, 400, "OAuth flow is no longer pending")
			return
		}
		// deliver verifies the single-use state token and closes the flow, so the
		// same link cannot be replayed and a forged link cannot add an account.
		if err := flow.deliver(cb); err != nil {
			writeAdminError(w, r, 400, err.Error())
			return
		}

		acct, err := addOAuthAccount(pool, cfg, quotas, cb)
		if err != nil {
			writeAdminError(w, r, 500, err.Error())
			return
		}
		log.Printf("✓ OAuth account %q added via pasted callback link (user %s)", acct.Name, cb.UserName)
		writeAdminJSON(w, 200, map[string]any{"state": "success", "account_id": acct.ID, "account_name": acct.Name})
	}
}

// handleWebOAuthCallback mirrors the CLI callback server's POST contract so
// the Command Code page can deliver credentials to a URL the browser can
// reach (the gateway itself), instead of the container's 127.0.0.1:5959.
// It is public by design: the single-use state token is the proof.
func handleWebOAuthCallback() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://commandcode.ai")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")

		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		if r.Method != "POST" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(405)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "error": i18n.Message(i18n.FromRequest(r), "method not allowed")})
			return
		}

		webOAuthMu.Lock()
		flow := webOAuthFlow
		webOAuthMu.Unlock()
		if flow == nil || flow.StateName() != "pending" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "error": i18n.Message(i18n.FromRequest(r), "no pending OAuth flow")})
			return
		}

		var cb oauthCallback
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&cb); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "error": i18n.Message(i18n.FromRequest(r), "invalid JSON")})
			return
		}
		if errMsg, _ := r.URL.Query()["error"]; len(errMsg) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			json.NewEncoder(w).Encode(map[string]any{"success": true})
			flow.Cancel()
			return
		}
		if cb.APIKey == "" || cb.State == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "error": i18n.Message(i18n.FromRequest(r), "api_key and state are required")})
			return
		}

		if err := flow.deliver(cb); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "error": i18n.Message(i18n.FromRequest(r), err.Error())})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		json.NewEncoder(w).Encode(map[string]any{"success": true})
	}
}

// persistPool snapshots the pool into cfg and writes config.yaml.
func persistPool(pool *AccountPool, cfg *Config) error {
	pool.SyncToConfig(cfg)
	return saveConfig(configFile, cfg)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, target any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if len(body) == 0 {
		return fmt.Errorf("request body is required")
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}
