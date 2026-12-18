package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func floatPtr(v float64) *float64 { return &v }

func redirectUsageFile(t *testing.T) {
	t.Helper()
	old := usageFile
	usageFile = filepath.Join(t.TempDir(), "usage.json")
	t.Cleanup(func() { usageFile = old })
}

// ====== plan mapping ======

func TestPlanInfoLongestPrefix(t *testing.T) {
	cases := []struct {
		planID  string
		name    string
		credits float64
		known   bool
	}{
		{"individual-pro", "Pro", 30, true},
		{"individual-pro-v1", "Pro", 80, true},
		{"individual_pro", "Pro", 30, true},
		{"individual-goat", "GOAT", 70, true},
		{"teams-pro", "Teams Pro", 40, true},
		{"individual-max", "Max", 150, true},
		{"enterprise-unknown", "", 0, false},
		{"", "", 0, false},
	}
	for _, tc := range cases {
		spec, ok := planInfo(tc.planID)
		if ok != tc.known {
			t.Fatalf("planInfo(%q) known = %v, want %v", tc.planID, ok, tc.known)
		}
		if !tc.known {
			continue
		}
		if spec.Name != tc.name || spec.MonthlyCredits != tc.credits {
			t.Fatalf("planInfo(%q) = %+v, want %s/%.0f", tc.planID, spec, tc.name, tc.credits)
		}
	}
}

func TestEpochTimeVariants(t *testing.T) {
	seconds := epochTime(float64(1700000000))
	millis := epochTime(float64(1700000000000))
	if seconds == nil || millis == nil {
		t.Fatal("numeric timestamps not parsed")
	}
	if !seconds.Equal(*millis) {
		t.Fatalf("seconds=%v millis=%v", seconds, millis)
	}
	iso := epochTime("2030-01-02T03:04:05Z")
	if iso == nil || iso.UTC().Year() != 2030 {
		t.Fatalf("ISO timestamp = %v", iso)
	}
	if numeric := epochTime("1700000000"); numeric == nil || !numeric.Equal(*seconds) {
		t.Fatalf("numeric string = %v", epochTime("1700000000"))
	}
	if epochTime(0) != nil || epochTime("") != nil || epochTime("garbage") != nil {
		t.Fatal("invalid timestamps must be nil")
	}
}

// ====== fetch/parse ======

type quotaTestUpstream struct {
	mu       sync.Mutex
	requests []string
	auths    []string
	agents   []string
	versions []string
	accepts  []string
}

func (u *quotaTestUpstream) record(r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	target := r.URL.Path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	u.requests = append(u.requests, target)
	u.auths = append(u.auths, r.Header.Get("Authorization"))
	u.agents = append(u.agents, r.Header.Get("User-Agent"))
	u.versions = append(u.versions, r.Header.Get("x-command-code-version"))
	u.accepts = append(u.accepts, r.Header.Get("Accept"))
}

func (u *quotaTestUpstream) paths() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.requests...)
}

func TestFetchQuotaSnapshotHappyPath(t *testing.T) {
	up := &quotaTestUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/whoami":
			fmt.Fprint(w, `{"user":{"userName":"alice"},"org":{"id":"org_123"}}`)
		case "/v1/billing/credits":
			fmt.Fprint(w, `{"credits":{"monthlyCredits":12.5,"purchasedCredits":3.25,"freeCredits":1.5,"belowThreshold":true,"creditThreshold":5},"windowLimits":{"limited":true,"exceeded":"weekly","fiveHour":{"used":4,"cap":10,"resetAt":1800000000000},"weekly":{"used":25,"cap":20,"resetAt":1800000000}}}`)
		case "/v1/billing/subscriptions":
			fmt.Fprint(w, `{"data":{"planId":"individual-pro-v1","status":"active","currentPeriodEnd":1767225600000,"cancelAtPeriodEnd":true}}`)
		case "/v1/usage/summary":
			fmt.Fprint(w, `{"data":{"totalCount":42,"totalCost":9.5,"averageCost":0.22,"successRate":0.98,"completedCount":40,"failedCount":2,"totalTokensIn":1000,"totalTokensOut":2000,"totalCredits":8.5,"periodBasis":"billing_period"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	snap, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-key")
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	if len(snap.Failures) != 0 || snap.LastError != "" {
		t.Fatalf("unexpected failures: %+v", snap)
	}
	if snap.MonthlyCredits == nil || *snap.MonthlyCredits != 12.5 ||
		snap.PurchasedCredits == nil || *snap.PurchasedCredits != 3.25 ||
		snap.FreeCredits == nil || *snap.FreeCredits != 1.5 {
		t.Fatalf("balances = %+v", snap)
	}
	if !snap.BelowThreshold || snap.CreditThreshold == nil || *snap.CreditThreshold != 5 {
		t.Fatalf("threshold fields = %+v", snap)
	}
	if snap.FiveHour == nil || snap.FiveHour.Used != 4 || snap.FiveHour.Cap != 10 ||
		snap.FiveHour.Exceeded || snap.FiveHour.ResetAt == nil {
		t.Fatalf("five hour window = %+v", snap.FiveHour)
	}
	if snap.Weekly == nil || snap.Weekly.Used != 25 || snap.Weekly.Cap != 20 || !snap.Weekly.Exceeded {
		t.Fatalf("weekly window = %+v", snap.Weekly)
	}
	if !snap.Limited || snap.Exceeded != "weekly" {
		t.Fatalf("limit flags = limited:%v exceeded:%q", snap.Limited, snap.Exceeded)
	}
	// The cap is the observed allowance (remaining 12.5 + spend 8.5), not the
	// plan mapping estimate.
	if snap.Plan == nil || snap.Plan.PlanID != "individual-pro-v1" || snap.Plan.Name != "Pro" ||
		snap.Plan.MonthlyCredits == nil || *snap.Plan.MonthlyCredits != 21 ||
		snap.Plan.Status != "active" || !snap.Plan.CancelAtPeriodEnd || snap.Plan.CurrentPeriodEnd == nil {
		t.Fatalf("plan = %+v", snap.Plan)
	}
	if snap.Usage == nil || snap.Usage.TotalCount != 42 || snap.Usage.SuccessRate != 0.98 ||
		snap.Usage.TotalTokensOut != 2000 || snap.Usage.PeriodBasis != "billing_period" {
		t.Fatalf("usage = %+v", snap.Usage)
	}

	want := []string{
		"/v1/whoami?limits=1",
		"/v1/billing/credits?orgId=org_123",
		"/v1/billing/subscriptions?orgId=org_123",
		"/v1/usage/summary?orgId=org_123",
	}
	if got := up.paths(); !equalStrings(got, want) {
		t.Fatalf("requested paths = %v, want %v", got, want)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	for i := range up.auths {
		if up.auths[i] != "Bearer cc-key" {
			t.Fatalf("request %d auth = %q", i, up.auths[i])
		}
		if up.accepts[i] != "application/json" {
			t.Fatalf("request %d accept = %q", i, up.accepts[i])
		}
		if up.agents[i] != ccUserAgent {
			t.Fatalf("request %d user-agent = %q, want %q", i, up.agents[i], ccUserAgent)
		}
		if up.versions[i] != ccCLIVersion {
			t.Fatalf("request %d x-command-code-version = %q, want %q", i, up.versions[i], ccCLIVersion)
		}
	}
}

func TestFetchQuotaSnapshotKeepsUpstreamWindowCaps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/billing/credits":
			fmt.Fprint(w, `{"credits":{"monthlyCredits":60,"planId":"individual-goat"},"windowLimits":{"limited":true,"fiveHour":{"used":5,"cap":14},"weekly":{"used":35,"cap":35,"exceeded":true}}}`)
		case "/v1/billing/subscriptions":
			fmt.Fprint(w, `{"data":{"planId":"individual-goat","status":"active"}}`)
		case "/v1/usage/summary":
			fmt.Fprint(w, `{"data":{"totalCost":10,"totalCredits":10}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	snap, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-key")
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	// The upstream allowance is per-model, so the plan cap must be derived from
	// remaining + spend instead of a static dollar figure.
	if snap.Plan == nil || snap.Plan.MonthlyCredits == nil || *snap.Plan.MonthlyCredits != 70 {
		t.Fatalf("GOAT plan = %+v, want a derived 70 credit allowance", snap.Plan)
	}
	// Credit windows come from the upstream untouched.
	if snap.FiveHour == nil || snap.FiveHour.Cap != 14 {
		t.Fatalf("GOAT five hour window = %+v, want the upstream cap 14", snap.FiveHour)
	}
	if snap.Weekly == nil || snap.Weekly.Cap != 35 || !snap.Weekly.Exceeded {
		t.Fatalf("GOAT weekly window = %+v, want the upstream cap 35", snap.Weekly)
	}
	// The remaining balance is the upstream value; it must not be rewritten.
	if snap.MonthlyCredits == nil || *snap.MonthlyCredits != 60 {
		t.Fatalf("GOAT remaining credits = %v, want the upstream 60", snap.MonthlyCredits)
	}
}

func TestFetchQuotaSnapshotSnakeCaseAndNested(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/whoami":
			fmt.Fprint(w, `{"data":{"user":{"userName":"bob"},"org":{"id":"org snake"}}}`)
		case "/v1/billing/credits":
			fmt.Fprint(w, `{"data":{"credits":{"monthly_credits":12.5,"purchased_credits":3,"free_credits":1,"below_threshold":true,"credit_threshold":5,"plan_id":"individual-go"},"window_limits":{"five_hour":{"usage":4,"limit":10,"reset_at":"2030-01-02T03:04:05Z"},"weekly":{"usage":1,"cap_credits":20,"exceeded":"true"}}}}`)
		case "/v1/billing/subscriptions":
			fmt.Fprint(w, `{"subscription":{"plan_id":"unknown-plan","status":"trialing","current_period_end":"2030-02-01T00:00:00Z"}}`)
		case "/v1/usage/summary":
			fmt.Fprint(w, `{"total_count":7,"total_cost":0.7,"success_rate":0.5,"completed_count":3,"failed_count":4,"total_tokens_in":5,"total_tokens_out":6,"total_credits":0.3,"period_basis":"month"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	snap, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL+"/", "cc-key")
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	if snap.MonthlyCredits == nil || *snap.MonthlyCredits != 12.5 || !snap.BelowThreshold {
		t.Fatalf("snake_case balances = %+v", snap)
	}
	if snap.FiveHour == nil || snap.FiveHour.Used != 4 || snap.FiveHour.Cap != 10 || snap.FiveHour.ResetAt == nil {
		t.Fatalf("five_hour window = %+v", snap.FiveHour)
	}
	if snap.Weekly == nil || snap.Weekly.Used != 1 || snap.Weekly.Cap != 20 || !snap.Weekly.Exceeded {
		t.Fatalf("weekly window = %+v", snap.Weekly)
	}
	// Unknown plans still get an observed allowance: remaining 12.5 + spend 0.3.
	if snap.Plan == nil || snap.Plan.Name != "unknown-plan" || snap.Plan.MonthlyCredits == nil ||
		*snap.Plan.MonthlyCredits < 12.8-1e-9 || *snap.Plan.MonthlyCredits > 12.8+1e-9 {
		t.Fatalf("unknown plan = %+v", snap.Plan)
	}
	if snap.Plan.CurrentPeriodEnd == nil || snap.Plan.CurrentPeriodEnd.UTC().Year() != 2030 {
		t.Fatalf("period end = %v", snap.Plan.CurrentPeriodEnd)
	}
	if snap.Usage == nil || snap.Usage.TotalCount != 7 || snap.Usage.FailedCount != 4 || snap.Usage.PeriodBasis != "month" {
		t.Fatalf("usage = %+v", snap.Usage)
	}
}

func TestFetchQuotaSnapshotPartialFailureKeepsData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/billing/credits":
			fmt.Fprint(w, `{"credits":{"monthlyCredits":7,"purchasedCredits":2,"freeCredits":0,"planId":"individual-max"},"windowLimits":{"fiveHour":{"used":1,"cap":9}}}`)
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	snap, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-key")
	if err != nil {
		t.Fatalf("partial failure must still succeed: %v", err)
	}
	if snap.MonthlyCredits == nil || *snap.MonthlyCredits != 7 {
		t.Fatalf("credits lost: %+v", snap)
	}
	if snap.FiveHour == nil || snap.FiveHour.Cap != 9 {
		t.Fatalf("window lost: %+v", snap.FiveHour)
	}
	// subscriptions failed, so the plan is reconstructed from the credits planId.
	if snap.Plan == nil || snap.Plan.PlanID != "individual-max" || snap.Plan.Name != "Max" {
		t.Fatalf("plan fallback = %+v", snap.Plan)
	}
	if len(snap.Failures) != 3 {
		t.Fatalf("failures = %v, want 3 entries", snap.Failures)
	}
}

func TestFetchQuotaSnapshotRejectsKeyWithoutFurtherCalls(t *testing.T) {
	up := &quotaTestUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		http.Error(w, `{"message":"invalid key"}`, http.StatusForbidden)
	}))
	defer srv.Close()

	if _, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-bad"); err == nil {
		t.Fatal("rejected key must fail")
	}
	if got := up.paths(); len(got) != 1 || got[0] != "/v1/whoami?limits=1" {
		t.Fatalf("requests after 403 = %v, want only whoami?limits=1", got)
	}
}

func TestFetchQuotaSnapshotNonJSONFailsWhenNoData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "not json at all")
	}))
	defer srv.Close()

	_, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-key")
	if err == nil || !strings.Contains(err.Error(), "all quota endpoints failed") {
		t.Fatalf("err = %v, want aggregate failure", err)
	}
}

func TestFetchQuotaSnapshotMissingFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/billing/credits":
			fmt.Fprint(w, `{}`)
		case "/v1/usage/summary":
			fmt.Fprint(w, `{"data":{}}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	snap, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-key")
	if err != nil {
		t.Fatalf("empty-but-200 responses should still parse: %v", err)
	}
	if snap.MonthlyCredits != nil || snap.FiveHour != nil || snap.Weekly != nil || snap.Plan != nil {
		t.Fatalf("empty response produced fields: %+v", snap)
	}
	if snap.Usage == nil || snap.Usage.TotalCount != 0 {
		t.Fatalf("usage = %+v", snap.Usage)
	}
}

// ====== refresh service ======

func TestRefreshAccountKeepsSnapshotOnFailure(t *testing.T) {
	redirectUsageFile(t)
	var fail bool
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		down := fail
		mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeQuotaFixture(w, r)
	}))
	defer srv.Close()

	pool := NewAccountPool(nil)
	acct, err := pool.Add("main", "cc-key", true)
	if err != nil {
		t.Fatal(err)
	}
	cc := NewCCClientWithPool(pool, srv.URL)
	usage := &UsageTracker{}
	svc := NewQuotaService(cc, pool, usage)

	first := svc.RefreshAccount(context.Background(), acct)
	if first == nil || first.MonthlyCredits == nil || *first.MonthlyCredits != 12.5 {
		t.Fatalf("first refresh = %+v", first)
	}
	if first.LastChecked == nil || first.LastError != "" {
		t.Fatalf("first refresh metadata = %+v", first)
	}

	mu.Lock()
	fail = true
	mu.Unlock()
	second := svc.RefreshAccount(context.Background(), acct)
	if second == nil || second.LastError == "" {
		t.Fatalf("second refresh must record the error: %+v", second)
	}
	if second.MonthlyCredits == nil || *second.MonthlyCredits != 12.5 {
		t.Fatalf("previous quota not preserved: %+v", second)
	}
	if second.LastChecked == nil || !second.LastChecked.After(*first.LastChecked) {
		t.Fatalf("last_checked not advanced: %+v", second.LastChecked)
	}
	if cached := usage.Quota(acct.ID); cached == nil || cached.LastError == "" {
		t.Fatalf("cached snapshot not updated: %+v", cached)
	}
}

func TestRefreshAllRefreshesEveryAccount(t *testing.T) {
	redirectUsageFile(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeQuotaFixture(w, r)
	}))
	defer srv.Close()

	pool := NewAccountPool(nil)
	for _, key := range []string{"key-1", "key-2", "key-3"} {
		if _, err := pool.Add(key, key, true); err != nil {
			t.Fatal(err)
		}
	}
	cc := NewCCClientWithPool(pool, srv.URL)
	usage := &UsageTracker{}
	svc := NewQuotaService(cc, pool, usage)

	if n := svc.RefreshAll(context.Background()); n != 3 {
		t.Fatalf("RefreshAll returned %d, want 3", n)
	}
	for _, acct := range pool.List() {
		if usage.Quota(acct.ID) == nil {
			t.Fatalf("account %s missing snapshot", acct.Name)
		}
	}
}

func TestRefreshAllSkipsDisabledAccounts(t *testing.T) {
	redirectUsageFile(t)
	up := &quotaTestUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.Header().Set("Content-Type", "application/json")
		writeQuotaFixture(w, r)
	}))
	defer srv.Close()

	pool := NewAccountPool(nil)
	on, err := pool.Add("on", "key-on", true)
	if err != nil {
		t.Fatal(err)
	}
	off, err := pool.Add("off", "key-off", false)
	if err != nil {
		t.Fatal(err)
	}
	usage := &UsageTracker{}
	svc := NewQuotaService(NewCCClientWithPool(pool, srv.URL), pool, usage)

	if n := svc.RefreshAll(context.Background()); n != 1 {
		t.Fatalf("RefreshAll returned %d, want 1", n)
	}
	if usage.Quota(on.ID) == nil {
		t.Fatal("enabled account missing snapshot")
	}
	if usage.Quota(off.ID) != nil {
		t.Fatal("disabled account was refreshed")
	}
	up.mu.Lock()
	auths := append([]string(nil), up.auths...)
	up.mu.Unlock()
	if len(auths) == 0 {
		t.Fatal("enabled account was never queried")
	}
	for _, auth := range auths {
		if auth != "Bearer key-on" {
			t.Fatalf("unexpected upstream request with %q", auth)
		}
	}
}

func TestRefreshAllWithEveryAccountDisabledQueriesNothing(t *testing.T) {
	redirectUsageFile(t)
	up := &quotaTestUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.Header().Set("Content-Type", "application/json")
		writeQuotaFixture(w, r)
	}))
	defer srv.Close()

	pool := NewAccountPool(nil)
	off, err := pool.Add("off", "key-off", false)
	if err != nil {
		t.Fatal(err)
	}
	usage := &UsageTracker{}
	svc := NewQuotaService(NewCCClientWithPool(pool, srv.URL), pool, usage)

	if n := svc.RefreshAll(context.Background()); n != 0 {
		t.Fatalf("RefreshAll returned %d, want 0", n)
	}
	if got := up.paths(); len(got) != 0 {
		t.Fatalf("upstream queried for a disabled account: %v", got)
	}
	if usage.Quota(off.ID) != nil {
		t.Fatal("disabled account received a snapshot")
	}
}

func TestRefreshAllKeepsDisabledSnapshotUntouched(t *testing.T) {
	redirectUsageFile(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeQuotaFixture(w, r)
	}))
	defer srv.Close()

	pool := NewAccountPool(nil)
	off, err := pool.Add("off", "key-off", false)
	if err != nil {
		t.Fatal(err)
	}
	usage := &UsageTracker{}
	stale := time.Now().Add(-time.Hour)
	usage.SetQuota(off.ID, &QuotaSnapshot{MonthlyCredits: floatPtr(4), LastChecked: &stale})
	svc := NewQuotaService(NewCCClientWithPool(pool, srv.URL), pool, usage)

	if n := svc.RefreshAll(context.Background()); n != 0 {
		t.Fatalf("RefreshAll returned %d, want 0", n)
	}
	got := usage.Quota(off.ID)
	if got == nil || got.LastChecked == nil || !got.LastChecked.Equal(stale) {
		t.Fatalf("disabled account snapshot was rewritten: %+v", got)
	}
	if got.MonthlyCredits == nil || *got.MonthlyCredits != 4 {
		t.Fatalf("disabled account snapshot changed: %+v", got)
	}
}

// All worker slots can be busy with a slow refresh; a caller with a done
// context (an aborted admin request, a shutting-down server) must not queue
// behind them.
func TestRefreshAccountCancelledContextDoesNotQuery(t *testing.T) {
	redirectUsageFile(t)
	var hits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		writeQuotaFixture(w, r)
	}))
	defer srv.Close()

	pool := NewAccountPool(nil)
	acct, err := pool.Add("main", "cc-key", true)
	if err != nil {
		t.Fatal(err)
	}
	cc := NewCCClientWithPool(pool, srv.URL)
	usage := &UsageTracker{}
	svc := NewQuotaService(cc, pool, usage)

	for i := 0; i < quotaRefreshWorkers; i++ {
		svc.sem <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if snap := svc.RefreshAccount(ctx, acct); snap != nil {
		t.Fatalf("cancelled refresh returned %+v, want nil", snap)
	}
	mu.Lock()
	n := hits
	mu.Unlock()
	if n != 0 {
		t.Fatalf("upstream hit %d times on a cancelled context", n)
	}
	if usage.Quota(acct.ID) != nil {
		t.Fatal("cancelled refresh stored a snapshot")
	}

	for i := 0; i < quotaRefreshWorkers; i++ {
		<-svc.sem
	}
	if snap := svc.RefreshAccount(context.Background(), acct); snap == nil || snap.MonthlyCredits == nil {
		t.Fatalf("refresh after cancel = %+v", snap)
	}
}

// ====== persistence ======

func TestUsageSnapshotPersistsQuotas(t *testing.T) {
	redirectUsageFile(t)
	usage := &UsageTracker{}
	usage.SetQuota("a1", &QuotaSnapshot{
		MonthlyCredits: floatPtr(12.5),
		Plan:           &QuotaPlan{Name: "Pro", MonthlyCredits: floatPtr(80)},
		FiveHour:       &QuotaWindow{Used: 4, Cap: 10},
	})
	if err := usage.save(); err != nil {
		t.Fatal(err)
	}

	reloaded := loadUsage()
	snap := reloaded.Quota("a1")
	if snap == nil {
		t.Fatal("quota not persisted")
	}
	if snap.MonthlyCredits == nil || *snap.MonthlyCredits != 12.5 {
		t.Fatalf("monthly credits = %+v", snap.MonthlyCredits)
	}
	if snap.Plan == nil || snap.Plan.Name != "Pro" || snap.Plan.MonthlyCredits == nil || *snap.Plan.MonthlyCredits != 80 {
		t.Fatalf("plan = %+v", snap.Plan)
	}
	if snap.FiveHour == nil || snap.FiveHour.Cap != 10 {
		t.Fatalf("five hour = %+v", snap.FiveHour)
	}
}

func TestDropAccountClearsQuota(t *testing.T) {
	usage := &UsageTracker{}
	usage.SetQuota("a1", &QuotaSnapshot{MonthlyCredits: floatPtr(1)})
	usage.DropAccount("a1")
	if usage.Quota("a1") != nil {
		t.Fatal("quota not cleared with the account")
	}
}

func TestKeyChangeDoesNotMigrateQuota(t *testing.T) {
	usage := &UsageTracker{}
	usage.SetQuota("old", &QuotaSnapshot{MonthlyCredits: floatPtr(1)})
	usage.MoveAccount("old", "new")
	if usage.Quota("new") != nil {
		t.Fatal("quota must not migrate to the new key")
	}
	if usage.Quota("old") == nil {
		t.Fatal("old quota should remain until explicitly dropped")
	}
	usage.DropQuota("old")
	if usage.Quota("old") != nil {
		t.Fatal("quota not dropped")
	}
}

// ====== admin API ======

type quotaUpstreamStub struct {
	mu       sync.Mutex
	fail     bool
	requests []string
}

func (s *quotaUpstreamStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.URL.Path)
	down := s.fail
	s.mu.Unlock()
	if down {
		http.Error(w, "upstream down", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	writeQuotaFixture(w, r)
}

func (s *quotaUpstreamStub) setFail(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = v
}

func writeQuotaFixture(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/whoami":
		fmt.Fprint(w, `{"org":{"id":"org_123"}}`)
	case "/v1/billing/credits":
		fmt.Fprint(w, `{"credits":{"monthlyCredits":12.5,"purchasedCredits":3,"freeCredits":1},"windowLimits":{"fiveHour":{"used":4,"cap":10},"weekly":{"used":25,"cap":20}}}`)
	case "/v1/billing/subscriptions":
		fmt.Fprint(w, `{"data":{"planId":"individual-pro","status":"active","currentPeriodEnd":1767225600000}}`)
	case "/v1/usage/summary":
		fmt.Fprint(w, `{"totalCount":5,"totalCost":1.5,"successRate":1,"totalTokensIn":10,"totalTokensOut":20,"totalCredits":1}`)
	default:
		http.NotFound(w, r)
	}
}

func newQuotaAdminTestEnv(t *testing.T) (*httptest.Server, *AccountPool, *UsageTracker, *quotaUpstreamStub) {
	t.Helper()

	oldConfigFile := configFile
	configFile = filepath.Join(t.TempDir(), "config.yaml")
	t.Cleanup(func() { configFile = oldConfigFile })
	redirectUsageFile(t)

	stub := &quotaUpstreamStub{}
	upstream := httptest.NewServer(stub)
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
	root := http.NewServeMux()
	root.HandleFunc("POST /admin/api/oauth/callback", handleWebOAuthCallback())
	root.Handle("/admin/", adminAuth(cfg, nil)(mux))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	t.Cleanup(quotas.Wait)
	return srv, pool, usage, stub
}

func waitForQuota(t *testing.T, usage *UsageTracker, id string) *QuotaSnapshot {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if snap := usage.Quota(id); snap != nil {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("quota for %s not refreshed in time", id)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForQuotaCredits polls until the cached snapshot reports the expected
// monthly credits — for waiting out an async refresh that replaces a stale
// snapshot.
func waitForQuotaCredits(t *testing.T, usage *UsageTracker, id string, credits float64) *QuotaSnapshot {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if snap := usage.Quota(id); snap != nil && snap.MonthlyCredits != nil && *snap.MonthlyCredits == credits {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("quota for %s did not reach %v in time: %+v", id, credits, usage.Quota(id))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAdminAddAccountTriggersQuotaRefresh(t *testing.T) {
	srv, _, usage, _ := newQuotaAdminTestEnv(t)

	resp, _ := adminRequest(t, srv, "POST", "/admin/api/accounts", "admin-pass-123",
		map[string]any{"name": "main", "api_key": "cc-key-quota"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add status = %d", resp.StatusCode)
	}

	snap := waitForQuota(t, usage, accountID("cc-key-quota"))
	if snap.MonthlyCredits == nil || *snap.MonthlyCredits != 12.5 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.Plan == nil || snap.Plan.Name != "Pro" {
		t.Fatalf("plan = %+v", snap.Plan)
	}
}

func TestAdminAccountListIncludesQuota(t *testing.T) {
	srv, pool, usage, _ := newQuotaAdminTestEnv(t)
	acct, err := pool.Add("main", "cc-key-quota", true)
	if err != nil {
		t.Fatal(err)
	}
	usage.SetQuota(acct.ID, &QuotaSnapshot{MonthlyCredits: floatPtr(9.5), LastChecked: timePtr(time.Now())})

	_, payload := adminRequest(t, srv, "GET", "/admin/api/accounts", "admin-pass-123", nil)
	list := payload["accounts"].([]any)
	if len(list) != 1 {
		t.Fatalf("accounts = %v", list)
	}
	quota, ok := list[0].(map[string]any)["quota"].(map[string]any)
	if !ok {
		t.Fatalf("quota missing from account row: %v", list[0])
	}
	if quota["monthly_credits"] != 9.5 {
		t.Fatalf("quota = %v", quota)
	}
}

func TestAdminQuotaRefreshEndpoints(t *testing.T) {
	srv, pool, usage, _ := newQuotaAdminTestEnv(t)
	acct, err := pool.Add("main", "cc-key-quota", true)
	if err != nil {
		t.Fatal(err)
	}

	// Single-account refresh returns the account row with a fresh snapshot.
	resp, payload := adminRequest(t, srv, "POST", "/admin/api/accounts/"+acct.ID+"/quota/refresh", "admin-pass-123", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("single refresh status = %d: %v", resp.StatusCode, payload)
	}
	quota, ok := payload["quota"].(map[string]any)
	if !ok || quota["monthly_credits"] != 12.5 {
		t.Fatalf("single refresh quota = %v", payload["quota"])
	}

	// Unknown account.
	resp, _ = adminRequest(t, srv, "POST", "/admin/api/accounts/nope/quota/refresh", "admin-pass-123", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown account status = %d, want 404", resp.StatusCode)
	}

	// Refresh all returns immediately and runs in the background.
	usage.SetQuota(acct.ID, &QuotaSnapshot{MonthlyCredits: floatPtr(0)})
	resp, payload = adminRequest(t, srv, "POST", "/admin/api/quotas/refresh", "admin-pass-123", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("refresh all status = %d: %v", resp.StatusCode, payload)
	}
	if payload["started"] != true || payload["accounts"] != float64(1) {
		t.Fatalf("refresh all payload = %v", payload)
	}
	waitForQuotaCredits(t, usage, acct.ID, 12.5)

	// Refresh one via the body id.
	resp, payload = adminRequest(t, srv, "POST", "/admin/api/quotas/refresh", "admin-pass-123",
		map[string]any{"id": acct.ID})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refresh by id status = %d: %v", resp.StatusCode, payload)
	}
	resp, _ = adminRequest(t, srv, "POST", "/admin/api/quotas/refresh", "admin-pass-123",
		map[string]any{"id": "missing"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("refresh missing id status = %d, want 404", resp.StatusCode)
	}
}

func TestAdminOverviewQuotaSummary(t *testing.T) {
	srv, pool, usage, _ := newQuotaAdminTestEnv(t)
	acct1, _ := pool.Add("a", "key-1-quota", true)
	acct2, _ := pool.Add("b", "key-2-quota", true)

	older := time.Now().Add(-time.Hour)
	newer := time.Now()
	usage.SetQuota(acct1.ID, &QuotaSnapshot{
		MonthlyCredits: floatPtr(1),
		BelowThreshold: true,
		FiveHour:       &QuotaWindow{Used: 5, Cap: 5, Exceeded: true},
		LastChecked:    timePtr(older),
	})
	usage.SetQuota(acct2.ID, &QuotaSnapshot{MonthlyCredits: floatPtr(50), LastChecked: timePtr(newer)})

	_, payload := adminRequest(t, srv, "GET", "/admin/api/overview", "admin-pass-123", nil)
	summary, ok := payload["quotas"].(map[string]any)
	if !ok {
		t.Fatalf("overview missing quotas: %v", payload)
	}
	if summary["synced"] != float64(2) || summary["exceeded"] != float64(1) || summary["low_balance"] != float64(1) {
		t.Fatalf("quota summary = %v", summary)
	}
	last, ok := summary["last_checked_at"].(string)
	if !ok {
		t.Fatalf("last_checked_at missing: %v", summary)
	}
	parsed, err := time.Parse(time.RFC3339Nano, last)
	if err != nil {
		t.Fatalf("last_checked_at parse: %v", err)
	}
	if parsed.Unix() != newer.Unix() {
		t.Fatalf("last_checked_at = %v, want %v", parsed, newer)
	}
}

func TestAdminOverviewQuotaSummaryEmpty(t *testing.T) {
	srv, pool, _, _ := newQuotaAdminTestEnv(t)
	pool.Add("a", "key-1-quota", true)

	_, payload := adminRequest(t, srv, "GET", "/admin/api/overview", "admin-pass-123", nil)
	summary := payload["quotas"].(map[string]any)
	if summary["synced"] != float64(0) || summary["exceeded"] != float64(0) || summary["low_balance"] != float64(0) {
		t.Fatalf("empty summary = %v", summary)
	}
	if _, present := summary["last_checked_at"]; present {
		t.Fatalf("empty summary should omit last_checked_at: %v", summary)
	}
}

func TestAdminAccountKeyChangeDropsQuota(t *testing.T) {
	srv, pool, usage, _ := newQuotaAdminTestEnv(t)
	acct, err := pool.Add("main", "cc-key-old", true)
	if err != nil {
		t.Fatal(err)
	}
	oldID := acct.ID
	usage.SetQuota(oldID, &QuotaSnapshot{MonthlyCredits: floatPtr(4), LastChecked: timePtr(time.Now())})

	resp, _ := adminRequest(t, srv, "PATCH", "/admin/api/accounts/"+oldID, "admin-pass-123",
		map[string]any{"api_key": "cc-key-new"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch status = %d", resp.StatusCode)
	}
	if usage.Quota(oldID) != nil {
		t.Fatal("quota for the old credential must be dropped")
	}
	newID := accountID("cc-key-new")
	if newID == oldID {
		t.Fatal("key change did not change the account ID")
	}
	// The new credential gets its own snapshot from the background refresh.
	if snap := waitForQuota(t, usage, newID); snap.MonthlyCredits == nil {
		t.Fatalf("new credential snapshot = %+v", snap)
	}
}

func TestAdminAccountDeleteClearsQuota(t *testing.T) {
	srv, pool, usage, _ := newQuotaAdminTestEnv(t)
	acct, err := pool.Add("main", "cc-key-delete", true)
	if err != nil {
		t.Fatal(err)
	}
	usage.SetQuota(acct.ID, &QuotaSnapshot{MonthlyCredits: floatPtr(4), LastChecked: timePtr(time.Now())})

	resp, _ := adminRequest(t, srv, "DELETE", "/admin/api/accounts/"+acct.ID, "admin-pass-123", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}
	if usage.Quota(acct.ID) != nil {
		t.Fatal("quota not cleared with the account")
	}
}

// ====== small helpers ======

func timePtr(t time.Time) *time.Time { return &t }

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	left := append([]string(nil), a...)
	right := append([]string(nil), b...)
	sort.Strings(left)
	sort.Strings(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func TestQuotaServiceApplyCachedRestoresPause(t *testing.T) {
	pool := NewAccountPool([]AccountConfig{{Name: "main", APIKey: "cc-key", PauseBelowCredits: 5}})
	acct := pool.Get(accountID("cc-key"))
	usage := &UsageTracker{}
	remaining := 4.0
	usage.SetQuota(acct.ID, &QuotaSnapshot{MonthlyCredits: &remaining})
	svc := NewQuotaService(NewCCClientWithPool(pool, "http://127.0.0.1:0"), pool, usage)
	if acct.Paused() {
		t.Fatal("account paused before the cached snapshot is applied")
	}
	svc.ApplyCached()
	if !acct.Paused() {
		t.Fatal("cached snapshot did not restore the pause after restart")
	}
	if got := pool.Acquire(); got != nil {
		t.Fatalf("Acquire() = %v, want nil from the restored pause", got)
	}
}

func TestQuotaRefreshPausesBelowThreshold(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/billing/credits":
			fmt.Fprint(w, `{"credits":{"monthlyCredits":4,"planId":"individual-go"},"windowLimits":{"fiveHour":{"used":1,"cap":10},"weekly":{"used":2,"cap":20}}}`)
		case "/v1/billing/subscriptions":
			fmt.Fprint(w, `{"data":{"planId":"individual-go","status":"active"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pool := NewAccountPool([]AccountConfig{{Name: "main", APIKey: "cc-key", PauseBelowCredits: 5}})
	acct := pool.Get(accountID("cc-key"))
	svc := NewQuotaService(NewCCClientWithPool(pool, srv.URL), pool, &UsageTracker{})

	snap := svc.RefreshAccount(context.Background(), acct)
	if snap == nil || snap.MonthlyCredits == nil || *snap.MonthlyCredits != 4 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !acct.Paused() {
		t.Fatal("refresh with 4 credits did not pause an account floored at 5")
	}
	if got := pool.Acquire(); got != nil {
		t.Fatalf("Acquire() = %v, want nil while paused", got)
	}
}

func TestFetchQuotaSnapshotQueryParamsWithPeriodStartAndDailyWindow(t *testing.T) {
	up := &quotaTestUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/whoami":
			fmt.Fprint(w, `{"org":{"id":"org_xyz"}}`)
		case "/v1/billing/credits":
			fmt.Fprint(w, `{"credits":{"monthlyCredits":50,"planId":"individual-goat"},"windowLimits":{"daily":{"used":12,"cap":12,"exceeded":true,"resetAt":"2030-01-02T00:00:00Z"}}}`)
		case "/v1/billing/subscriptions":
			fmt.Fprint(w, `{"data":{"planId":"individual-goat","status":"active","currentPeriodStart":"2026-04-01T00:00:00Z"}}`)
		case "/v1/usage/summary":
			fmt.Fprint(w, `{"data":{"totalCount":3,"totalCredits":20}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	snap, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-key")
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	if snap.Daily == nil || snap.Daily.Used != 12 || snap.Daily.Cap != 12 || !snap.Daily.Exceeded {
		t.Fatalf("daily window = %+v", snap.Daily)
	}
	if !snap.Blocked() {
		t.Fatal("expected Blocked() == true when daily window is exceeded")
	}
	want := []string{
		"/v1/whoami?limits=1",
		"/v1/billing/credits?orgId=org_xyz",
		"/v1/billing/subscriptions?orgId=org_xyz",
		"/v1/usage/summary?orgId=org_xyz&since=2026-04-01T00%3A00%3A00Z",
	}
	if got := up.paths(); !equalStrings(got, want) {
		t.Fatalf("requested paths = %v, want %v", got, want)
	}
}

func TestQuotaPurchasedAndFreeCreditsPreventFalsePause(t *testing.T) {
	purchasedOnlySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/billing/credits":
			fmt.Fprint(w, `{"credits":{"monthlyCredits":0,"purchasedCredits":10,"planId":"individual-go"}}`)
		case "/v1/billing/subscriptions":
			fmt.Fprint(w, `{"data":{"planId":"individual-go","status":"active"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer purchasedOnlySrv.Close()

	pool := NewAccountPool([]AccountConfig{{Name: "main", APIKey: "cc-key", PauseBelowCredits: 5}})
	acct := pool.Get(accountID("cc-key"))
	usage := &UsageTracker{}
	svc := NewQuotaService(NewCCClientWithPool(pool, purchasedOnlySrv.URL), pool, usage)

	snap := svc.RefreshAccount(context.Background(), acct)
	if snap == nil {
		t.Fatal("expected non-nil snapshot")
	}
	if acct.Paused() {
		t.Fatal("account with 10 purchased credits must not be paused at threshold 5")
	}
	if got := svc.Get(acct.ID); got == nil || got.PurchasedCredits == nil || *got.PurchasedCredits != 10 {
		t.Fatalf("QuotaService.Get = %+v", got)
	}
	if (*QuotaService)(nil).Get(acct.ID) != nil {
		t.Fatal("nil QuotaService.Get should return nil")
	}

	// ApplyCached with monthly + free credits above threshold must keep account unpaused,
	// while total <= threshold must pause.
	m, f := 1.0, 5.0
	usage.SetQuota(acct.ID, &QuotaSnapshot{MonthlyCredits: &m, FreeCredits: &f})
	svc.ApplyCached()
	if acct.Paused() {
		t.Fatal("total remaining 6 (1 monthly + 5 free) should not pause at threshold 5")
	}

	p := 2.0
	fLow := 1.0
	usage.SetQuota(acct.ID, &QuotaSnapshot{MonthlyCredits: &m, PurchasedCredits: &p, FreeCredits: &fLow})
	svc.ApplyCached()
	if !acct.Paused() {
		t.Fatal("total remaining 4 (1+2+1) should pause at threshold 5")
	}
}

func TestFetchQuotaSnapshotParsesMoat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/whoami":
			fmt.Fprint(w, `{"org":{"id":"org_1"},"moat":{"interval":"month","savingsTotalUsd":1.25,"discounts":[]}}`)
		case "/v1/billing/credits":
			fmt.Fprint(w, `{"credits":{"monthlyCredits":20,"planId":"individual-pro-v1","moat":{"interval":"year","currentPeriodEnd":1798761600000,"cancelAtPeriodEnd":true,"savingsTotalUsd":12.5,"discounts":[{"modelId":"deepseek/deepseek-v4-flash","percentOff":25},{"modelId":"","percentOff":10},{"modelId":"bad-zero","percentOff":0},{"modelId":"bad-hundred","percentOff":100},{"modelId":"bad-float","percentOff":12.5}]}}}`)
		case "/v1/billing/subscriptions":
			fmt.Fprint(w, `{"data":{"planId":"individual-pro-v1","status":"active"}}`)
		case "/v1/usage/summary":
			fmt.Fprint(w, `{"data":{"totalCount":1,"totalCredits":2}}`)
		}
	}))
	defer srv.Close()

	snap, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-key")
	if err != nil {
		t.Fatalf("fetchQuotaSnapshot error: %v", err)
	}
	if !snap.HasMoat() || snap.Moat == nil {
		t.Fatalf("expected MOAT metadata, got snap=%+v", snap)
	}
	// credits.moat takes precedence over whoami.moat.
	if snap.Moat.Interval != "year" || !snap.Moat.CancelAtPeriodEnd || snap.Moat.SavingsTotalUsd != 12.5 {
		t.Fatalf("unexpected Moat: %+v", snap.Moat)
	}
	if snap.Moat.CurrentPeriodEnd == nil || snap.Moat.CurrentPeriodEnd.UnixMilli() != 1798761600000 {
		t.Fatalf("CurrentPeriodEnd = %v, want 1798761600000", snap.Moat.CurrentPeriodEnd)
	}
	if len(snap.Moat.Discounts) != 1 || snap.Moat.Discounts[0].ModelID != "deepseek/deepseek-v4-flash" || snap.Moat.Discounts[0].PercentOff != 25 {
		t.Fatalf("Discounts = %+v, want only valid integer 1..99 entry", snap.Moat.Discounts)
	}
}

func TestFetchQuotaSnapshotMoatFromWhoamiFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/whoami":
			fmt.Fprint(w, `{"moat":{"interval":"month","savings_total_usd":3.5,"discounts":[{"model_id":"mimo-v2","percent_off":15}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	snap, err := fetchQuotaSnapshot(context.Background(), srv.Client(), srv.URL, "cc-key")
	if err != nil {
		t.Fatalf("fetchQuotaSnapshot error: %v", err)
	}
	if !snap.HasMoat() || snap.Moat == nil || snap.Moat.Interval != "month" || snap.Moat.SavingsTotalUsd != 3.5 {
		t.Fatalf("expected whoami moat fallback, got %+v", snap.Moat)
	}
	if len(snap.Moat.Discounts) != 1 || snap.Moat.Discounts[0].ModelID != "mimo-v2" || snap.Moat.Discounts[0].PercentOff != 15 {
		t.Fatalf("Discounts = %+v, want mimo-v2 15%%", snap.Moat.Discounts)
	}
}

func TestQuotaSnapshotHasMoatFromPlanID(t *testing.T) {
	snap := &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-moat"}}
	if !snap.HasMoat() {
		t.Fatal("expected HasMoat() true when PlanID contains moat")
	}
	nonMoat := &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-pro"}}
	if nonMoat.HasMoat() {
		t.Fatal("expected HasMoat() false for non-MOAT plan without moat metadata")
	}
}
