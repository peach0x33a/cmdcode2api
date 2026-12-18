package app

import (
	"sort"
	"strings"
)

// Official command-code@1.100.0 plan rank order (us; formerly Ds in 1.96.2).
var planRankOrder = []string{
	"individual-go",
	"individual-go-v1",
	"individual-goat",
	"individual-pro",
	"individual-pro-v1",
	"individual-provider",
	"individual-max",
	"individual-ultra",
	"teams-pro",
}

var planRanks = func() map[string]int {
	ranks := make(map[string]int, len(planRankOrder))
	for i, id := range planRankOrder {
		ranks[id] = i
	}
	return ranks
}()

// Longest-first keys ensure individual-pro-v1 and individual-goat match before
// shorter prefixes like individual-pro or individual-go.
var planRankKeysDesc = func() []string {
	keys := append([]string(nil), planRankOrder...)
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}()

// Official command-code@1.100.0 category rules (ds; formerly Ls in 1.96.2).
var planAllowedCategories = map[string]map[string]bool{
	"individual-go":       {"opensource": true},
	"individual-go-v1":    {"opensource": true},
	"individual-goat":     {"opensource": true},
	"individual-pro":      {"premium": true, "opensource": true},
	"individual-pro-v1":   {"premium": true, "opensource": true},
	"individual-provider": {"premium": true, "opensource": true},
	"individual-max":      {"premium": true, "opensource": true},
	"individual-ultra":    {"premium": true, "opensource": true},
	"teams-pro":           {"premium": true, "opensource": true},
}

var planDisplayLabels = map[string]string{
	"individual-go":       "Go",
	"individual-go-v1":    "Go",
	"individual-goat":     "GOAT",
	"individual-pro":      "Pro",
	"individual-pro-v1":   "Pro",
	"individual-provider": "Provider",
	"individual-max":      "Max",
	"individual-ultra":    "Ultra",
	"teams-pro":           "Teams Pro",
}

func canonicalPlanKey(planID string) (string, bool) {
	normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(planID), "_", "-"))
	if normalized == "" {
		return "", false
	}
	for _, key := range planRankKeysDesc {
		if normalized == key || strings.HasPrefix(normalized, key+"-") {
			return key, true
		}
	}
	return "", false
}

// ModelAllowedForQuota implements official command-code@1.100.0 evaluateModelAccess
// against an account's cached QuotaSnapshot.
func ModelAllowedForQuota(m ModelInfo, snap *QuotaSnapshot) bool {
	// 1) Extra purchased or free credits unlock all catalog models.
	if snap != nil && ((snap.PurchasedCredits != nil && *snap.PurchasedCredits > 0) ||
		(snap.FreeCredits != nil && *snap.FreeCredits > 0)) {
		return true
	}

	// 2) Fail-open when quota/plan has not been fetched yet or plan is unknown.
	var planID string
	if snap != nil && snap.Plan != nil {
		planID = snap.Plan.PlanID
	}
	userKey, knownUserPlan := canonicalPlanKey(planID)
	if !knownUserPlan {
		return true
	}

	// 3) Uncategorized models are unrestricted.
	category := strings.ToLower(strings.TrimSpace(m.Category))
	if category == "" {
		return true
	}

	// 4) Explicit minimumPlan takes precedence over category rules.
	if m.MinimumPlan != nil {
		if reqPlan := strings.TrimSpace(*m.MinimumPlan); reqPlan != "" {
			if reqKey, ok := canonicalPlanKey(reqPlan); ok {
				return planRanks[userKey] >= planRanks[reqKey]
			}
			return true
		}
	} else if m.MinimumPlanSet {
		// Explicit JSON null requires extra/purchased/free credits.
		return false
	}

	// 5) Fallback to category allowance for the plan.
	return planAllowedCategories[userKey][category]
}

// AccountAvailableModels returns the non-hidden catalog model IDs allowed for snap.
func AccountAvailableModels(snap *QuotaSnapshot, catalog []ModelInfo) []string {
	out := make([]string, 0, len(catalog))
	for _, m := range catalog {
		if m.Hidden {
			continue
		}
		if ModelAllowedForQuota(m, snap) {
			out = append(out, m.ID)
		}
	}
	return out
}

func snapshotHasPlanOrCreditInfo(snap *QuotaSnapshot) bool {
	if snap == nil {
		return false
	}
	if snap.Plan != nil && strings.TrimSpace(snap.Plan.PlanID) != "" {
		return true
	}
	return snap.MonthlyCredits != nil || snap.PurchasedCredits != nil || snap.FreeCredits != nil
}

// PoolIntersectModels returns the set of non-hidden model IDs allowed by every
// account snapshot that carries plan or credit info. It returns nil when no
// account has quota info yet so callers do not hide all models before refresh.
func PoolIntersectModels(snaps []*QuotaSnapshot, catalog []ModelInfo) map[string]bool {
	active := make([]*QuotaSnapshot, 0, len(snaps))
	for _, s := range snaps {
		if snapshotHasPlanOrCreditInfo(s) {
			active = append(active, s)
		}
	}
	if len(active) == 0 {
		return nil
	}

	allowed := make(map[string]bool, len(catalog))
	for _, m := range catalog {
		if m.Hidden {
			continue
		}
		ok := true
		for _, s := range active {
			if !ModelAllowedForQuota(m, s) {
				ok = false
				break
			}
		}
		if ok {
			allowed[m.ID] = true
		}
	}
	return allowed
}

// ModelMinimumPlanLabel returns a human-friendly minimum plan badge for a model
// (e.g. "Go", "Pro", "Max", "Ultra", "Extra usage", or "").
func ModelMinimumPlanLabel(m ModelInfo) string {
	if m.MinimumPlan != nil {
		raw := strings.TrimSpace(*m.MinimumPlan)
		if raw != "" {
			if key, ok := canonicalPlanKey(raw); ok {
				return planDisplayLabels[key]
			}
			return raw
		}
	} else if m.MinimumPlanSet {
		return "Extra usage"
	}
	if strings.ToLower(strings.TrimSpace(m.Category)) == "premium" {
		return "Pro"
	}
	return ""
}
