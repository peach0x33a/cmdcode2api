package app

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultRateLimitCooldown is applied when a 429 carries no usable Retry-After.
const defaultRateLimitCooldown = time.Minute

// Account is one upstream Command Code credential plus its ephemeral health
// state. Durable request/token counters live in the UsageTracker keyed by ID;
// everything here resets on restart.
type Account struct {
	ID      string
	Name    string
	APIKey  string
	Enabled bool
	Errors  atomic.Int64

	mu               sync.Mutex
	lastError        string
	lastErrorAt      time.Time
	lastUsedAt       time.Time
	rateLimitedUntil time.Time
	authFailures     atomic.Int64
	pauseBelow       float64
	paused           bool
	lastRemaining    *float64
	zdr              string
	moatCredits      string
}

func newAccount(name, apiKey string, enabled bool, pauseBelow float64) *Account {
	return &Account{
		ID:         accountID(apiKey),
		Name:       name,
		APIKey:     apiKey,
		Enabled:    enabled,
		pauseBelow: pauseBelow,
	}
}

// accountID derives a stable identifier from the key so stats survive renames
// and the raw key never has to appear in persisted data or URLs.
func accountID(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return "a" + hex.EncodeToString(sum[:4])
}

func (a *Account) MaskedKey() string {
	if len(a.APIKey) > 12 {
		return a.APIKey[:6] + "…" + a.APIKey[len(a.APIKey)-4:]
	}
	return strings.Repeat("*", len(a.APIKey))
}

func (a *Account) RateLimited(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Before(a.rateLimitedUntil)
}

// Paused reports whether the credit threshold currently parks this account.
// A paused account is skipped by the pool but keeps its configuration and
// history; it resumes automatically once the balance recovers.
func (a *Account) Paused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.paused
}

// ZDRMode returns the per-account ZDR override: "inherit", "on", or "off".
func (a *Account) ZDRMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.zdr == "" {
		return ZDRInherit
	}
	return a.zdr
}

// SetZDRMode updates the per-account ZDR override ("inherit", "on", or "off").
func (a *Account) SetZDRMode(mode string) {
	norm, ok := normalizeZDRMode(mode)
	if !ok {
		norm = ZDRInherit
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if norm == ZDRInherit {
		a.zdr = ""
	} else {
		a.zdr = norm
	}
}

// MoatCreditsMode returns the per-account MOAT credits override: "inherit",
// "on", or "off".
func (a *Account) MoatCreditsMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.moatCredits == "" {
		return MoatCreditsInherit
	}
	return a.moatCredits
}

// SetMoatCreditsMode updates the per-account MOAT credits override ("inherit",
// "on", or "off").
func (a *Account) SetMoatCreditsMode(mode string) {
	norm, ok := normalizeMoatCreditsMode(mode)
	if !ok {
		norm = MoatCreditsInherit
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if norm == MoatCreditsInherit {
		a.moatCredits = ""
	} else {
		a.moatCredits = norm
	}
}

// PauseThreshold returns the configured remaining-credit floor, 0 when unset.
func (a *Account) PauseThreshold() float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pauseBelow
}

// SetPauseThreshold changes the floor and re-evaluates the pause state against
// the last observed balance, so lowering it takes effect immediately.
func (a *Account) SetPauseThreshold(v float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pauseBelow = v
	a.applyPauseLocked()
}

// ApplyQuotaThreshold re-evaluates the pause state from the latest remaining
// monthly balance. A nil balance means the value is unknown (no quota data
// yet) and leaves the current state untouched.
func (a *Account) ApplyQuotaThreshold(remaining *float64) {
	if remaining == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	value := *remaining
	a.lastRemaining = &value
	a.applyPauseLocked()
}

// applyPauseLocked parks the account when the balance is at or below the
// configured floor. The caller holds a.mu.
func (a *Account) applyPauseLocked() {
	if a.pauseBelow <= 0 || a.lastRemaining == nil {
		a.paused = false
		return
	}
	a.paused = *a.lastRemaining <= a.pauseBelow
}

func (a *Account) RecordSuccess() {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastUsedAt = now
	a.lastError = ""
	a.lastErrorAt = time.Time{}
	a.authFailures.Store(0)
}

func (a *Account) RecordFailure(err error) {
	now := time.Now()
	a.Errors.Add(1)

	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastError = err.Error()
	a.lastErrorAt = now

	var upstreamErr *upstreamAPIError
	if errors.As(err, &upstreamErr) {
		switch {
		case upstreamErr.Status == http.StatusTooManyRequests:
			a.rateLimitedUntil = now.Add(parseRetryAfterCooldown(upstreamErr.RetryAfter, now))
		case upstreamErr.Status == http.StatusUnauthorized || upstreamErr.Status == http.StatusForbidden:
			a.authFailures.Add(1)
		}
	}
}

func parseRetryAfterCooldown(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultRateLimitCooldown
	}
	if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if retryAt, err := http.ParseTime(raw); err == nil && retryAt.After(now) {
		return retryAt.Sub(now)
	}
	return defaultRateLimitCooldown
}

// authErrorThreshold marks an account as suspect once this many consecutive
// 401/403 failures accumulate. The account stays enabled; the UI surfaces it.
const authErrorThreshold = 3

// AccountView is the JSON projection of an account for the admin API. It never
// contains the raw key.
type AccountView struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	KeyMasked         string     `json:"key_masked"`
	Enabled           bool       `json:"enabled"`
	RateLimited       bool       `json:"rate_limited"`
	Paused            bool       `json:"paused"`
	PauseBelowCredits float64    `json:"pause_below_credits"`
	ZDR               string     `json:"zdr"`
	MoatCredits       string     `json:"moat_credits"`
	Status            string     `json:"status"`
	Errors            int64      `json:"errors"`
	AuthFailures      int        `json:"auth_failures"`
	LastError         string     `json:"last_error,omitempty"`
	LastErrorAt       *time.Time `json:"last_error_at,omitempty"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
	RateLimitedUntil  *time.Time `json:"rate_limited_until,omitempty"`
}

func (a *Account) View() AccountView {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()

	view := AccountView{
		ID:                a.ID,
		Name:              a.Name,
		KeyMasked:         a.MaskedKey(),
		Enabled:           a.Enabled,
		Paused:            a.paused,
		PauseBelowCredits: a.pauseBelow,
		ZDR:               ZDRInherit,
		MoatCredits:       MoatCreditsInherit,
		Errors:            a.Errors.Load(),
		AuthFailures:      int(a.authFailures.Load()),
	}
	if a.zdr != "" {
		view.ZDR = a.zdr
	}
	if a.moatCredits != "" {
		view.MoatCredits = a.moatCredits
	}
	if a.lastError != "" {
		view.LastError = a.lastError
		lastErrorAt := a.lastErrorAt
		view.LastErrorAt = &lastErrorAt
	}
	if !a.lastUsedAt.IsZero() {
		lastUsedAt := a.lastUsedAt
		view.LastUsedAt = &lastUsedAt
	}
	if now.Before(a.rateLimitedUntil) {
		rateLimitedUntil := a.rateLimitedUntil
		view.RateLimitedUntil = &rateLimitedUntil
		view.RateLimited = true
	}
	switch {
	case !a.Enabled:
		view.Status = "disabled"
	case now.Before(a.rateLimitedUntil):
		view.Status = "rate_limited"
	case a.authFailures.Load() >= authErrorThreshold:
		view.Status = "auth_error"
	case a.paused:
		view.Status = "paused"
	default:
		view.Status = "ok"
	}
	return view
}

// AccountPool holds the configured upstream accounts and rotates between them.
type AccountPool struct {
	mu       sync.RWMutex
	accounts []*Account
	cursor   atomic.Uint64
}

func NewAccountPool(list []AccountConfig) *AccountPool {
	pool := &AccountPool{}
	for _, ac := range list {
		if strings.TrimSpace(ac.APIKey) == "" {
			continue
		}
		acct := newAccount(ac.Name, ac.APIKey, ac.IsEnabled(), ac.PauseBelowCredits)
		acct.SetZDRMode(ac.ZDR)
		acct.SetMoatCreditsMode(ac.MoatCredits)
		pool.accounts = append(pool.accounts, acct)
	}
	return pool
}

// Acquire picks the next eligible account in round-robin order. Disabled,
// rate-limited and credit-paused accounts are skipped; nil means every enabled
// account is currently cooling down or parked below its threshold (or the pool
// is empty).
func (p *AccountPool) Acquire() *Account {
	now := time.Now()
	p.mu.RLock()
	defer p.mu.RUnlock()

	n := len(p.accounts)
	if n == 0 {
		return nil
	}
	start := int((p.cursor.Add(1) - 1) % uint64(n))
	for i := 0; i < n; i++ {
		a := p.accounts[(start+i)%n]
		if !a.Enabled || a.RateLimited(now) || a.Paused() || a.authFailures.Load() >= authErrorThreshold {
			continue
		}
		return a
	}
	return nil
}

// AcquireOrder returns all currently eligible accounts ordered for one request.
// When sessionID is non-empty, the starting account is chosen deterministically
// from sessionID so every turn of a conversation sticks to the same upstream
// account (preserving account-scoped prompt caches), while subsequent entries
// provide automatic failover order if the preferred account fails or is rate
// limited. When sessionID is empty, the starting index advances round-robin.
func (p *AccountPool) AcquireOrder(sessionID string) []*Account {
	now := time.Now()
	p.mu.RLock()
	defer p.mu.RUnlock()

	n := len(p.accounts)
	if n == 0 {
		return nil
	}
	var start int
	if sessionID != "" {
		sum := sha256.Sum256([]byte(sessionID))
		start = int(binary.BigEndian.Uint64(sum[:8]) % uint64(n))
	} else {
		start = int((p.cursor.Add(1) - 1) % uint64(n))
	}
	out := make([]*Account, 0, n)
	for i := 0; i < n; i++ {
		a := p.accounts[(start+i)%n]
		if !a.Enabled || a.RateLimited(now) || a.Paused() || a.authFailures.Load() >= authErrorThreshold {
			continue
		}
		out = append(out, a)
	}
	return out
}

func (p *AccountPool) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.accounts)
}

// List returns a snapshot of the pool's accounts for background jobs that
// iterate without holding the pool lock.
func (p *AccountPool) List() []*Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]*Account(nil), p.accounts...)
}

func (p *AccountPool) EnabledCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	for _, a := range p.accounts {
		if a.Enabled {
			n++
		}
	}
	return n
}

// Primary returns the first enabled account, for callers that need a single
// representative key (e.g. the model catalog fetch).
func (p *AccountPool) Primary() *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.Enabled {
			return a
		}
	}
	if len(p.accounts) > 0 {
		return p.accounts[0]
	}
	return nil
}

func (p *AccountPool) Get(id string) *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

var errDuplicateAccount = errors.New("an account with this key already exists")

func (p *AccountPool) Add(name, apiKey string, enabled bool) (*Account, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("api_key is required")
	}
	if id := accountID(apiKey); p.Get(id) != nil {
		return nil, errDuplicateAccount
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := newAccount(name, apiKey, enabled, 0)
	p.accounts = append(p.accounts, account)
	return account, nil
}

func (p *AccountPool) Remove(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.ID == id {
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
			return true
		}
	}
	return false
}

func (p *AccountPool) SetEnabled(id string, enabled bool) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.Enabled = enabled
	return true
}

// SetPauseBelowCredits updates one account's remaining-credit floor. Zero
// clears the guard and resumes the account immediately.
func (p *AccountPool) SetPauseBelowCredits(id string, v float64) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.SetPauseThreshold(v)
	return true
}

// SetZDR updates one account's ZDR override ("inherit", "on", or "off").
func (p *AccountPool) SetZDR(id, mode string) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.SetZDRMode(mode)
	return true
}

// SetMoatCredits updates one account's MOAT credits override ("inherit", "on",
// or "off").
func (p *AccountPool) SetMoatCredits(id, mode string) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.SetMoatCreditsMode(mode)
	return true
}

// PausedCount reports how many enabled accounts are parked below their
// credit threshold.
func (p *AccountPool) PausedCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	for _, a := range p.accounts {
		if a.Enabled && a.Paused() {
			n++
		}
	}
	return n
}

func (p *AccountPool) Rename(id, name string) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.Name = name
	return true
}

// SetKey replaces an account's credential. Because IDs derive from the key,
// the account's ID changes too; the caller is responsible for migrating usage
// counters (UsageTracker.MoveAccount).
func (p *AccountPool) SetKey(id, newKey string) (string, error) {
	newKey = strings.TrimSpace(newKey)
	if newKey == "" {
		return "", fmt.Errorf("api_key cannot be empty")
	}
	newID := accountID(newKey)

	p.mu.Lock()
	defer p.mu.Unlock()
	var a *Account
	for _, cand := range p.accounts {
		if cand.ID == id {
			a = cand
			break
		}
	}
	if a == nil {
		return "", fmt.Errorf("account not found")
	}
	for _, other := range p.accounts {
		if other != a && other.ID == newID {
			return "", errDuplicateAccount
		}
	}
	a.mu.Lock()
	a.APIKey = newKey
	a.ID = newID
	a.authFailures.Store(0)
	a.rateLimitedUntil = time.Time{}
	a.paused = false
	a.lastRemaining = nil
	a.lastError = ""
	a.lastErrorAt = time.Time{}
	a.mu.Unlock()
	return newID, nil
}

// EarliestRateLimitWait reports how long until the first rate-limited account
// recovers, for the 429 response sent when every enabled account is cooling
// down.
func (p *AccountPool) EarliestRateLimitWait(now time.Time) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var earliest time.Time
	for _, a := range p.accounts {
		if !a.Enabled {
			continue
		}
		a.mu.Lock()
		until := a.rateLimitedUntil
		a.mu.Unlock()
		if until.After(now) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	if earliest.IsZero() {
		return 0
	}
	return earliest.Sub(now)
}

func (p *AccountPool) Views() []AccountView {
	p.mu.RLock()
	defer p.mu.RUnlock()
	views := make([]AccountView, 0, len(p.accounts))
	for _, a := range p.accounts {
		views = append(views, a.View())
	}
	return views
}

// Stats returns total, enabled, and currently-rate-limited account counts.
func (p *AccountPool) Stats() (total, enabled, rateLimited int) {
	now := time.Now()
	p.mu.RLock()
	defer p.mu.RUnlock()
	total = len(p.accounts)
	for _, a := range p.accounts {
		if a.Enabled {
			enabled++
			if a.RateLimited(now) {
				rateLimited++
			}
		}
	}
	return total, enabled, rateLimited
}

// Config projects the pool back into its YAML representation for persistence.
func (p *AccountPool) Config() []AccountConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	list := make([]AccountConfig, 0, len(p.accounts))
	for _, a := range p.accounts {
		enabled := a.Enabled
		zdr := a.ZDRMode()
		if zdr == ZDRInherit {
			zdr = ""
		}
		moatCredits := a.MoatCreditsMode()
		if moatCredits == MoatCreditsInherit {
			moatCredits = ""
		}
		list = append(list, AccountConfig{
			Name:              a.Name,
			APIKey:            a.APIKey,
			Enabled:           &enabled,
			PauseBelowCredits: a.PauseThreshold(),
			ZDR:               zdr,
			MoatCredits:       moatCredits,
		})
	}
	return list
}

// SyncToConfig copies the pool state into cfg so a subsequent saveConfig
// persists it. The legacy single-key field is cleared whenever accounts exist
// so a deleted account cannot resurrect from the stale field.
func (p *AccountPool) SyncToConfig(cfg *Config) {
	cfg.CommandCode.Accounts = p.Config()
	if len(cfg.CommandCode.Accounts) > 0 {
		cfg.CommandCode.APIKey = ""
	}
}
