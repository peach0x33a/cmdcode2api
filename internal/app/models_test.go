package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
)

func TestIsModelExcludedPrefixMatch(t *testing.T) {
	cases := []struct {
		model    string
		excludes []string
		want     bool
	}{
		{"gpt-4", []string{"gpt-"}, true},
		{"claude-3-sonnet", []string{"claude-"}, true},
		{"gemini-pro", []string{"gpt-"}, false},
		{"deepseek-chat", []string{"gpt-", "claude-", "gemini-"}, false},
	}
	for _, c := range cases {
		got := isModelExcluded(c.model, c.excludes)
		if got != c.want {
			t.Fatalf("isModelExcluded(%q, %v) = %v, want %v", c.model, c.excludes, got, c.want)
		}
	}
}

func TestIsModelExcludedProviderQualified(t *testing.T) {
	cases := []struct {
		model    string
		excludes []string
		want     bool
	}{
		{"openai/gpt-4", []string{"gpt-"}, true},
		{"anthropic/claude-3", []string{"claude-"}, true},
		{"google/gemini-1.5-pro", []string{"gemini-"}, true},
		{"deepseek/deepseek-chat", []string{"gpt-"}, false},
	}
	for _, c := range cases {
		got := isModelExcluded(c.model, c.excludes)
		if got != c.want {
			t.Fatalf("isModelExcluded(%q, %v) = %v, want %v", c.model, c.excludes, got, c.want)
		}
	}
}

func TestIsModelExcludedEmptyList(t *testing.T) {
	if isModelExcluded("gpt-4", nil) {
		t.Fatal("expected false for nil excludes")
	}
	if isModelExcluded("gpt-4", []string{}) {
		t.Fatal("expected false for empty excludes")
	}
}

func TestIsModelExcludedWhitespaceEntry(t *testing.T) {
	cases := []struct {
		model    string
		excludes []string
		want     bool
	}{
		{"gpt-4", []string{"  ", "gpt-"}, true},
		{"gpt-4", []string{"", "gpt-"}, true},
	}
	for _, c := range cases {
		got := isModelExcluded(c.model, c.excludes)
		if got != c.want {
			t.Fatalf("isModelExcluded(%q, %v) = %v, want %v", c.model, c.excludes, got, c.want)
		}
	}
}


func TestCCProviderModelUnmarshalMinimumPlanAndMetadata(t *testing.T) {
	payload := `{
		"catalogVersion": "2026-04-01",
		"refreshAfterSeconds": 300,
		"models": [
			{
				"id": "claude-sonnet-4-6",
				"name": "Claude Sonnet 4.6",
				"aliases": ["sonnet", "claude-sonnet"],
				"hidden": false,
				"context_length": 200000,
				"maxOutputTokens": 16384,
				"inputModalities": ["text", "image"],
				"reasoningEfforts": ["low", "medium", "high"],
				"zdr": true,
				"category": "premium"
			},
			{
				"id": "anthropic/claude-opus-4-6",
				"name": "Claude Opus 4.6",
				"hidden": true,
				"context_length": 200000,
				"maxOutputTokens": 32768,
				"category": "premium",
				"minimumPlan": null
			},
			{
				"id": "openai/gpt-5-pro",
				"name": "GPT-5 Pro",
				"contextWindow": 400000,
				"category": "premium",
				"minimumPlan": "individual-max"
			}
		]
	}`

	var list CCProviderModelList
	if err := json.Unmarshal([]byte(payload), &list); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	items := list.Items()
	if len(items) != 3 {
		t.Fatalf("items len = %d, want 3", len(items))
	}

	if items[0].MinimumPlanSet || items[0].MinimumPlan != nil {
		t.Fatalf("omitted minimumPlan: got set=%v ptr=%v", items[0].MinimumPlanSet, items[0].MinimumPlan)
	}
	if !reflect.DeepEqual(items[0].Aliases, []string{"sonnet", "claude-sonnet"}) {
		t.Fatalf("aliases = %v", items[0].Aliases)
	}
	if items[0].MaxOutputTokens != 16384 || items[0].ZDR == nil || !*items[0].ZDR {
		t.Fatalf("metadata mismatch: %+v", items[0])
	}
	if !reflect.DeepEqual(items[0].InputModalities, []string{"text", "image"}) ||
		!reflect.DeepEqual(items[0].ReasoningEfforts, []string{"low", "medium", "high"}) {
		t.Fatalf("modalities/efforts mismatch: %+v", items[0])
	}

	if !items[1].MinimumPlanSet || items[1].MinimumPlan != nil || !items[1].Hidden {
		t.Fatalf("explicit null minimumPlan: got set=%v ptr=%v hidden=%v", items[1].MinimumPlanSet, items[1].MinimumPlan, items[1].Hidden)
	}

	if !items[2].MinimumPlanSet || items[2].MinimumPlan == nil || *items[2].MinimumPlan != "individual-max" {
		t.Fatalf("string minimumPlan: got set=%v ptr=%v", items[2].MinimumPlanSet, items[2].MinimumPlan)
	}
	if items[2].ContextLength != 400000 {
		t.Fatalf("contextWindow fallback = %d, want 400000", items[2].ContextLength)
	}
}

func TestFetchProviderModelsViewClientAndETag(t *testing.T) {
	t.Cleanup(func() { setModelCatalog(nil) })
	setModelCatalog(nil)

	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/provider/v1/models" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("view") != "client" {
			t.Fatalf("expected view=client query, got %q", r.URL.RawQuery)
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Fatalf("expected Accept: application/json, got %q", r.Header.Get("Accept"))
		}

		n := callCount.Add(1)
		switch n {
		case 1:
			if got := r.Header.Get("If-None-Match"); got != "" {
				t.Fatalf("first request should not send If-None-Match, got %q", got)
			}
			w.Header().Set("ETag", `"cat-v1"`)
			fmt.Fprint(w, `{
				"catalogVersion": "1",
				"refreshAfterSeconds": 300,
				"models": [
					{
						"id": "claude-sonnet-4-6",
						"name": "Claude Sonnet 4.6",
						"aliases": ["sonnet"],
						"context_length": 200000,
						"maxOutputTokens": 16384,
						"category": "premium",
						"minimumPlan": "individual-pro"
					},
					{
						"id": "openai/o3-deep",
						"name": "o3 Deep",
						"hidden": true,
						"context_length": 128000,
						"category": "premium",
						"minimumPlan": null
					}
				]
			}`)
		case 2:
			if got := r.Header.Get("If-None-Match"); got != `"cat-v1"` {
				t.Fatalf("second request If-None-Match = %q, want %q", got, `"cat-v1"`)
			}
			w.WriteHeader(http.StatusNotModified)
		case 3:
			if got := r.Header.Get("If-None-Match"); got != `"cat-v1"` {
				t.Fatalf("third request If-None-Match = %q, want %q", got, `"cat-v1"`)
			}
			w.Header().Set("ETag", `"cat-v2"`)
			fmt.Fprint(w, `{
				"catalogVersion": "2",
				"models": [
					{"id": "qwen3-coder", "name": "Qwen 3 Coder", "context_length": 131072, "category": "opensource"}
				]
			}`)
		}
	}))
	defer srv.Close()

	FetchProviderModels(srv.URL, "cc-key")
	got := getModelCatalog()
	if len(got) != 2 || got[0].ID != "claude-sonnet-4-6" || got[0].MinimumPlan == nil || *got[0].MinimumPlan != "individual-pro" {
		t.Fatalf("after fetch 1: %+v", got)
	}
	if !got[1].MinimumPlanSet || got[1].MinimumPlan != nil || !got[1].Hidden {
		t.Fatalf("after fetch 1 model[1]: %+v", got[1])
	}

	// 304 Not Modified keeps existing catalog intact.
	FetchProviderModels(srv.URL, "cc-key")
	got = getModelCatalog()
	if len(got) != 2 || got[0].ID != "claude-sonnet-4-6" {
		t.Fatalf("after 304 catalog changed: %+v", got)
	}

	// Updated ETag replaces catalog.
	FetchProviderModels(srv.URL, "cc-key")
	got = getModelCatalog()
	if len(got) != 1 || got[0].ID != "qwen3-coder" {
		t.Fatalf("after fetch 3: %+v", got)
	}
}

func TestFetchProviderModelsLegacyFallback(t *testing.T) {
	t.Cleanup(func() { setModelCatalog(nil) })
	setModelCatalog(nil)

	t.Run("legacy data payload on view=client", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"object":"list","data":[{"id":"anthropic/claude-sonnet-4","name":"Sonnet 4","context_length":200000}]}`)
		}))
		defer srv.Close()

		FetchProviderModels(srv.URL, "cc-key")
		got := getModelCatalog()
		if len(got) != 1 || got[0].ID != "anthropic/claude-sonnet-4" || got[0].ContextWindow != 200000 {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("fallback without query when view=client returns 404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o","name":"GPT-4o","context_length":128000}]}`)
		}))
		defer srv.Close()

		FetchProviderModels(srv.URL, "cc-key")
		got := getModelCatalog()
		if len(got) != 1 || got[0].ID != "gpt-4o" {
			t.Fatalf("got = %+v", got)
		}
	})
}

func TestLookupModelInfoAndResolveCanonicalModelID(t *testing.T) {
	t.Cleanup(func() { setModelCatalog(nil) })
	setModelCatalog([]ModelInfo{
		{ID: "claude-sonnet-4-6", Aliases: []string{"sonnet", "claude-sonnet"}},
		{ID: "gpt-5", Aliases: []string{"codex"}},
		{ID: "anthropic/claude-opus-4-6", Aliases: []string{"opus"}},
	})

	// Unprefixed catalog model must NOT be forced to anthropic/ or openai/.
	if got := resolveCanonicalModelID("claude-sonnet-4-6"); got != "claude-sonnet-4-6" {
		t.Fatalf("resolveCanonicalModelID(claude-sonnet-4-6) = %q, want claude-sonnet-4-6", got)
	}
	if got := resolveCanonicalModelID("gpt-5"); got != "gpt-5" {
		t.Fatalf("resolveCanonicalModelID(gpt-5) = %q, want gpt-5", got)
	}

	// Alias resolution.
	if got := resolveCanonicalModelID("sonnet"); got != "claude-sonnet-4-6" {
		t.Fatalf("resolveCanonicalModelID(sonnet) = %q, want claude-sonnet-4-6", got)
	}
	if got := resolveCanonicalModelID("opus"); got != "anthropic/claude-opus-4-6" {
		t.Fatalf("resolveCanonicalModelID(opus) = %q, want anthropic/claude-opus-4-6", got)
	}

	// Unprefixed suffix lookup against prefixed catalog entry.
	if got := resolveCanonicalModelID("claude-opus-4-6"); got != "anthropic/claude-opus-4-6" {
		t.Fatalf("resolveCanonicalModelID(claude-opus-4-6) = %q, want anthropic/claude-opus-4-6", got)
	}

	// Absent from catalog falls back to prefix inference.
	if got := resolveCanonicalModelID("claude-3-5-sonnet"); got != "anthropic/claude-3-5-sonnet" {
		t.Fatalf("resolveCanonicalModelID(claude-3-5-sonnet) = %q", got)
	}
	if got := resolveCanonicalModelID("gpt-4o"); got != "openai/gpt-4o" {
		t.Fatalf("resolveCanonicalModelID(gpt-4o) = %q", got)
	}
	if got := resolveCanonicalModelID("gemini-2.5-pro"); got != "google/gemini-2.5-pro" {
		t.Fatalf("resolveCanonicalModelID(gemini-2.5-pro) = %q", got)
	}

	if _, ok := lookupModelInfo("missing"); ok {
		t.Fatal("expected lookupModelInfo(missing) = false")
	}
}

func TestIsModelIncludedWithAliases(t *testing.T) {
	t.Cleanup(func() { setModelCatalog(nil) })
	setModelCatalog([]ModelInfo{
		{ID: "claude-sonnet-4-6", Aliases: []string{"sonnet"}},
		{ID: "anthropic/claude-opus-4-6", Aliases: []string{"opus"}},
	})

	cases := []struct {
		model   string
		allowed []string
		want    bool
	}{
		{"claude-sonnet-4-6", []string{"claude-sonnet-4-6"}, true},
		{"sonnet", []string{"claude-sonnet-4-6"}, true},
		{"claude-sonnet-4-6", []string{"sonnet"}, true},
		{"opus", []string{"anthropic/claude-opus-4-6"}, true},
		{"anthropic/claude-opus-4-6", []string{"opus"}, true},
		{"anthropic/claude-opus-4-6", []string{"claude-opus-4-6"}, true},
		{"claude-opus-4-6", []string{"opus"}, true},
		{"gpt-4o", []string{"openai/gpt-4o"}, true},
		{"gpt-4o", []string{"claude-sonnet-4-6"}, false},
	}
	for _, tc := range cases {
		if got := isModelIncluded(tc.model, tc.allowed); got != tc.want {
			t.Fatalf("isModelIncluded(%q, %v) = %v, want %v", tc.model, tc.allowed, got, tc.want)
		}
	}
}

func TestModelCatalogThreadSafetyAndCopyIsolation(t *testing.T) {
	t.Cleanup(func() { setModelCatalog(nil) })
	setModelCatalog([]ModelInfo{
		{ID: "claude-sonnet-4-6", Aliases: []string{"sonnet"}},
	})

	// Mutating returned slice must not affect internal catalog.
	copied := getModelCatalog()
	copied[0].ID = "tampered"
	copied[0].Aliases[0] = "tampered-alias"
	again := getModelCatalog()
	if again[0].ID != "claude-sonnet-4-6" || again[0].Aliases[0] != "sonnet" {
		t.Fatalf("catalog mutated through returned copy: %+v", again)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if idx%2 == 0 {
					setModelCatalog([]ModelInfo{
						{ID: "claude-sonnet-4-6", Aliases: []string{"sonnet"}},
						{ID: "gpt-5", Aliases: []string{"codex"}},
					})
				} else {
					_ = getModelCatalog()
					_ = availableModels()
					_, _ = lookupModelInfo("sonnet")
					_ = resolveCanonicalModelID("codex")
					_ = isModelIncluded("sonnet", []string{"claude-sonnet-4-6"})
				}
			}
		}(i)
	}
	wg.Wait()
}
