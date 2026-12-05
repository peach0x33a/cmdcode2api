package app

import (
	"reflect"
	"testing"
	"time"
)

func strPtr(s string) *string { return &s }

func snapWithPlan(planID string) *QuotaSnapshot {
	return &QuotaSnapshot{Plan: &QuotaPlan{PlanID: planID}}
}

func TestModelAllowedForQuota(t *testing.T) {
	openModel := ModelInfo{ID: "qwen3-coder", Category: "opensource"}
	premModel := ModelInfo{ID: "claude-sonnet-4-6", Category: "premium"}
	maxModel := ModelInfo{ID: "claude-opus-4-6", Category: "premium", MinimumPlan: strPtr("individual-max"), MinimumPlanSet: true}
	extraOnlyModel := ModelInfo{ID: "openai/o3-deep", Category: "premium", MinimumPlan: nil, MinimumPlanSet: true}
	uncategorized := ModelInfo{ID: "legacy-model"}
	uncategorizedNull := ModelInfo{ID: "legacy-null", MinimumPlan: nil, MinimumPlanSet: true}
	openProMin := ModelInfo{ID: "open-pro", Category: "opensource", MinimumPlan: strPtr("individual-pro"), MinimumPlanSet: true}

	t.Run("credits unlock everything", func(t *testing.T) {
		purchased := &QuotaSnapshot{
			Plan:             &QuotaPlan{PlanID: "individual-go"},
			PurchasedCredits: floatPtr(2.5),
		}
		free := &QuotaSnapshot{
			Plan:        &QuotaPlan{PlanID: "individual-go"},
			FreeCredits: floatPtr(1.0),
		}
		for _, snap := range []*QuotaSnapshot{purchased, free} {
			for _, m := range []ModelInfo{openModel, premModel, maxModel, extraOnlyModel} {
				if !ModelAllowedForQuota(m, snap) {
					t.Fatalf("expected %s to be allowed with positive credits", m.ID)
				}
			}
		}

		// Zero credits do not bypass plan restrictions.
		zeroCredits := &QuotaSnapshot{
			Plan:             &QuotaPlan{PlanID: "individual-go"},
			PurchasedCredits: floatPtr(0),
			FreeCredits:      floatPtr(0),
		}
		if ModelAllowedForQuota(premModel, zeroCredits) {
			t.Fatal("expected zero credits not to unlock premium model for go plan")
		}
	})

	t.Run("fail-open when snapshot missing or plan unknown", func(t *testing.T) {
		for _, snap := range []*QuotaSnapshot{
			nil,
			{},
			snapWithPlan(""),
			snapWithPlan("enterprise-custom"),
			snapWithPlan("individual-mystery"),
		} {
			for _, m := range []ModelInfo{openModel, premModel, maxModel, extraOnlyModel} {
				if !ModelAllowedForQuota(m, snap) {
					t.Fatalf("expected fail-open for snap=%+v model=%s", snap, m.ID)
				}
			}
		}
	})

	t.Run("uncategorized models always allowed", func(t *testing.T) {
		goSnap := snapWithPlan("individual-go")
		if !ModelAllowedForQuota(uncategorized, goSnap) {
			t.Fatal("expected uncategorized model allowed")
		}
		if !ModelAllowedForQuota(uncategorizedNull, goSnap) {
			t.Fatal("expected uncategorized model allowed before minimumPlan check")
		}
	})

	t.Run("explicit null minimumPlan denied across all plans without credits", func(t *testing.T) {
		for _, planID := range planRankOrder {
			if ModelAllowedForQuota(extraOnlyModel, snapWithPlan(planID)) {
				t.Fatalf("expected extraOnlyModel denied for %s without credits", planID)
			}
		}
	})

	t.Run("category rules for go vs pro+ plans", func(t *testing.T) {
		for _, planID := range []string{"individual-go", "individual-go-v1", "individual-goat"} {
			snap := snapWithPlan(planID)
			if !ModelAllowedForQuota(openModel, snap) {
				t.Fatalf("expected %s to allow opensource", planID)
			}
			if ModelAllowedForQuota(premModel, snap) {
				t.Fatalf("expected %s to deny premium", planID)
			}
		}
		for _, planID := range []string{
			"individual-pro", "individual-pro-v1", "individual-provider",
			"individual-max", "individual-ultra", "teams-pro",
		} {
			snap := snapWithPlan(planID)
			if !ModelAllowedForQuota(openModel, snap) {
				t.Fatalf("expected %s to allow opensource", planID)
			}
			if !ModelAllowedForQuota(premModel, snap) {
				t.Fatalf("expected %s to allow premium", planID)
			}
		}
		if ModelAllowedForQuota(ModelInfo{ID: "x", Category: "internal"}, snapWithPlan("individual-ultra")) {
			t.Fatal("expected unknown category denied")
		}
	})

	t.Run("minimumPlan rank comparison", func(t *testing.T) {
		for i, planID := range planRankOrder {
			snap := snapWithPlan(planID)
			gotMax := ModelAllowedForQuota(maxModel, snap)
			wantMax := i >= planRanks["individual-max"]
			if gotMax != wantMax {
				t.Fatalf("maxModel for %s: got %v, want %v", planID, gotMax, wantMax)
			}

			gotOpenPro := ModelAllowedForQuota(openProMin, snap)
			wantOpenPro := i >= planRanks["individual-pro"]
			if gotOpenPro != wantOpenPro {
				t.Fatalf("openProMin for %s: got %v, want %v", planID, gotOpenPro, wantOpenPro)
			}
		}

		// Normalized underscore/suffix plan IDs.
		if !ModelAllowedForQuota(maxModel, snapWithPlan("individual_max_monthly")) {
			t.Fatal("expected normalized individual_max_monthly to match individual-max")
		}
		if ModelAllowedForQuota(maxModel, snapWithPlan("individual_pro")) {
			t.Fatal("expected individual_pro denied for individual-max model")
		}
	})
}

func TestAccountAvailableModels(t *testing.T) {
	catalog := []ModelInfo{
		{ID: "open-1", Category: "opensource"},
		{ID: "prem-1", Category: "premium"},
		{ID: "hidden-open", Category: "opensource", Hidden: true},
		{ID: "max-1", Category: "premium", MinimumPlan: strPtr("individual-max"), MinimumPlanSet: true},
	}

	gotGo := AccountAvailableModels(snapWithPlan("individual-go"), catalog)
	if !reflect.DeepEqual(gotGo, []string{"open-1"}) {
		t.Fatalf("go available = %v, want [open-1]", gotGo)
	}

	gotMax := AccountAvailableModels(snapWithPlan("individual-max"), catalog)
	if !reflect.DeepEqual(gotMax, []string{"open-1", "prem-1", "max-1"}) {
		t.Fatalf("max available = %v, want [open-1 prem-1 max-1]", gotMax)
	}
}

func TestPoolIntersectModels(t *testing.T) {
	catalog := []ModelInfo{
		{ID: "open-1", Category: "opensource"},
		{ID: "prem-1", Category: "premium"},
		{ID: "max-1", Category: "premium", MinimumPlan: strPtr("individual-max"), MinimumPlanSet: true},
		{ID: "extra-1", Category: "premium", MinimumPlan: nil, MinimumPlanSet: true},
		{ID: "hidden-1", Category: "opensource", Hidden: true},
	}

	// No snapshots or only error-only snapshots -> nil.
	if got := PoolIntersectModels(nil, catalog); got != nil {
		t.Fatalf("expected nil for empty snaps, got %v", got)
	}
	now := time.Now()
	errOnly := &QuotaSnapshot{LastChecked: &now, LastError: "timeout"}
	if got := PoolIntersectModels([]*QuotaSnapshot{nil, errOnly}, catalog); got != nil {
		t.Fatalf("expected nil when no snap has plan or credit info, got %v", got)
	}

	// Intersection across Go + Max excludes premium and hidden models.
	got := PoolIntersectModels([]*QuotaSnapshot{
		nil,
		errOnly,
		snapWithPlan("individual-go"),
		snapWithPlan("individual-max"),
	}, catalog)
	want := map[string]bool{"open-1": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("go+max intersection = %v, want %v", got, want)
	}

	// Go with free credits + Pro unlocks premium, still excludes max-1 and extra-1.
	got = PoolIntersectModels([]*QuotaSnapshot{
		{Plan: &QuotaPlan{PlanID: "individual-go"}, FreeCredits: floatPtr(5)},
		snapWithPlan("individual-pro"),
	}, catalog)
	want = map[string]bool{"open-1": true, "prem-1": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("go(credits)+pro intersection = %v, want %v", got, want)
	}

	// Pro + Max allows open-1 and prem-1.
	got = PoolIntersectModels([]*QuotaSnapshot{
		snapWithPlan("individual-pro"),
		snapWithPlan("individual-max"),
	}, catalog)
	want = map[string]bool{"open-1": true, "prem-1": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pro+max intersection = %v, want %v", got, want)
	}
}

func TestModelMinimumPlanLabel(t *testing.T) {
	cases := []struct {
		name  string
		model ModelInfo
		want  string
	}{
		{"explicit go", ModelInfo{MinimumPlan: strPtr("individual-go"), MinimumPlanSet: true}, "Go"},
		{"explicit go-v1", ModelInfo{MinimumPlan: strPtr("individual-go-v1"), MinimumPlanSet: true}, "Go"},
		{"explicit goat", ModelInfo{MinimumPlan: strPtr("individual-goat"), MinimumPlanSet: true}, "GOAT"},
		{"explicit pro", ModelInfo{MinimumPlan: strPtr("individual-pro"), MinimumPlanSet: true}, "Pro"},
		{"explicit max", ModelInfo{MinimumPlan: strPtr("individual-max"), MinimumPlanSet: true}, "Max"},
		{"explicit ultra", ModelInfo{MinimumPlan: strPtr("individual-ultra"), MinimumPlanSet: true}, "Ultra"},
		{"explicit teams-pro", ModelInfo{MinimumPlan: strPtr("teams-pro"), MinimumPlanSet: true}, "Teams Pro"},
		{"explicit null", ModelInfo{Category: "premium", MinimumPlan: nil, MinimumPlanSet: true}, "Extra usage"},
		{"premium category default", ModelInfo{Category: "premium"}, "Pro"},
		{"opensource category default", ModelInfo{Category: "opensource"}, ""},
		{"empty model", ModelInfo{}, ""},
	}
	for _, tc := range cases {
		if got := ModelMinimumPlanLabel(tc.model); got != tc.want {
			t.Fatalf("%s: ModelMinimumPlanLabel() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
