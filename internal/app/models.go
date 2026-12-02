package app

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"
)

var modelCatalog []ModelInfo

// FetchProviderModels 从 CC API 拉取模型列表，填充 modelCatalog。
func FetchProviderModels(baseURL, apiKey string) {
	url := baseURL + "/provider/v1/models"

	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		log.Printf("[WARN] fetch models: build request failed: %v (using empty catalog)", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[WARN] fetch models: request failed: %v (using empty catalog)", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		log.Printf("[WARN] fetch models: unexpected status %d (using empty catalog)", resp.StatusCode)
		return
	}

	var list CCProviderModelList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		log.Printf("[WARN] fetch models: decode response failed: %v (using empty catalog)", err)
		return
	}

	catalog := make([]ModelInfo, 0, len(list.Data))
	for _, m := range list.Data {
		catalog = append(catalog, ModelInfo{
			ID:            m.ID,
			Object:        "model",
			Created:       1700000000,
			OwnedBy:       "commandcode",
			ContextWindow: m.ContextLength,
		})
	}
	modelCatalog = catalog
	log.Printf("models: %d loaded from %s", len(modelCatalog), url)
}

func availableModels() []string {
	out := make([]string, 0, len(modelCatalog))
	for _, model := range modelCatalog {
		out = append(out, model.ID)
	}
	return out
}

func isModelExcluded(model string, excludes []string) bool {
	if len(excludes) == 0 {
		return false
	}
	candidates := []string{model}
	if idx := strings.LastIndex(model, "/"); idx >= 0 {
		candidates = append(candidates, model[idx+1:])
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		for _, e := range excludes {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			if strings.HasPrefix(c, e) {
				return true
			}
		}
	}
	return false
}

func isModelIncluded(model string, allowed []string) bool {
	model = strings.TrimSpace(model)
	if model == "" || len(allowed) == 0 {
		return false
	}
	resolved := resolveModelName(model)
	for _, a := range allowed {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if a == model || a == resolved {
			return true
		}
		if !strings.Contains(a, "/") && strings.HasSuffix(model, "/"+a) {
			return true
		}
	}
	return false
}
