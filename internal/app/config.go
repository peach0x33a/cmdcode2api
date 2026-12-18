package app

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// AccountConfig is one upstream Command Code credential in config.yaml.
type AccountConfig struct {
	Name    string `yaml:"name"`
	APIKey  string `yaml:"api_key"`
	Enabled *bool  `yaml:"enabled,omitempty"` // nil means enabled
	// PauseBelowCredits parks this account while its remaining monthly
	// balance is at or below this USD amount. Zero disables the guard.
	PauseBelowCredits float64 `yaml:"pause_below_credits,omitempty"`
	// ZDR overrides the global ZDR setting for this account ("inherit", "on", "off").
	// Empty means "inherit".
	ZDR string `yaml:"zdr,omitempty"`
	// MoatCredits overrides the global MOAT credits setting for this account
	// ("inherit", "on", "off"). Empty means "inherit".
	MoatCredits string `yaml:"moat_credits,omitempty"`
}

func (a AccountConfig) IsEnabled() bool {
	return a.Enabled == nil || *a.Enabled
}

// ClientKeyConfig is one local bearer key that clients use to call this
// gateway.
type ClientKeyConfig struct {
	Name    string `yaml:"name"`
	Key     string `yaml:"key"`
	Enabled *bool  `yaml:"enabled,omitempty"` // nil means enabled
}

func (k ClientKeyConfig) IsEnabled() bool {
	return k.Enabled == nil || *k.Enabled
}

const (
	NewModelsExpose = "expose"
	NewModelsHide   = "hide"
)

const (
	ZDRInherit     = "inherit"
	ZDROn          = "on"
	ZDROff         = "off"
	ZDRPassthrough = "passthrough"
)

const (
	MoatCreditsInherit     = "inherit"
	MoatCreditsOn          = "on"
	MoatCreditsOff         = "off"
	MoatCreditsPassthrough = "passthrough"
)

func normalizeMoatCreditsMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", MoatCreditsInherit:
		return MoatCreditsInherit, true
	case MoatCreditsOn:
		return MoatCreditsOn, true
	case MoatCreditsOff:
		return MoatCreditsOff, true
	default:
		return "", false
	}
}

func normalizeGlobalMoatCreditsMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", MoatCreditsPassthrough:
		return MoatCreditsPassthrough, true
	case MoatCreditsOn, "true":
		return MoatCreditsOn, true
	case MoatCreditsOff, "false":
		return MoatCreditsOff, true
	default:
		return "", false
	}
}

func normalizeZDRMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ZDRInherit:
		return ZDRInherit, true
	case ZDROn:
		return ZDROn, true
	case ZDROff:
		return ZDROff, true
	default:
		return "", false
	}
}

func normalizeGlobalZDRMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ZDROff, "false":
		return ZDROff, true
	case ZDROn, "true":
		return ZDROn, true
	case ZDRPassthrough:
		return ZDRPassthrough, true
	default:
		return "", false
	}
}

type Config struct {
	APIKey string `yaml:"api_key,omitempty"`
	// APIKeys is the list of local client keys. The legacy single api_key
	// field above is migrated into it on load and cleared on save once the
	// list is non-empty.
	APIKeys []ClientKeyConfig `yaml:"api_keys,omitempty"`
	// AdminPassword guards the WebUI admin API. Generated on first start when
	// empty; changeable at runtime via the admin API.
	AdminPassword string `yaml:"admin_password,omitempty"`
	// WebUI controls whether the binary serves the embedded admin interface.
	// nil means enabled.
	WebUI *bool  `yaml:"webui,omitempty"`
	Host  string `yaml:"host"`
	Port  int    `yaml:"port"`

	CommandCode struct {
		// APIKey is the legacy single-account field. It is migrated into
		// Accounts on load and cleared on save once accounts exist.
		APIKey   string          `yaml:"api_key,omitempty"`
		BaseURL  string          `yaml:"base_url,omitempty"`
		ZDR         string          `yaml:"zdr,omitempty"`
		MoatCredits string          `yaml:"moat_credits,omitempty"`
		Accounts    []AccountConfig `yaml:"accounts,omitempty"`
	} `yaml:"commandcode"`

	ExcludeModels    []string `yaml:"exclude_models"`
	ExposeModels     []string `yaml:"expose_models,omitempty"`
	NewModelsDefault string   `yaml:"new_models_default,omitempty"`
	// DisableSessionIdentity stops sending x-session-id and body.threadId to
	// the upstream. Default false keeps the sticky conversation identity.
	DisableSessionIdentity bool `yaml:"disable_session_identity,omitempty"`
	// NoAuth disables local client Bearer API key authentication on API routes
	// (/v1/*). It does not affect /webui or /admin/* admin_password auth.
	// When enabled, the server only binds to localhost or 127.0.0.1 unless
	// --allow-remote-no-auth is explicitly passed at startup.
	NoAuth bool `yaml:"no_auth,omitempty"`
	// Runtime CLI flags, never persisted by saveConfig.
	noAuthRuntime     bool `yaml:"-"`
	allowRemoteNoAuth bool `yaml:"-"`
	Debug             bool `yaml:"-"` // runtime flag, not persisted

	// mu guards the fields that the admin API mutates while request handlers
	// read them (ExcludeModels, ExposeModels, NewModelsDefault,
	// DisableSessionIdentity, CommandCode.BaseURL, AdminPassword).
	mu sync.RWMutex
}

func (c *Config) WebUIEnabled() bool {
	return c.WebUI == nil || *c.WebUI
}

func (c *Config) Excludes() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ExcludeModels
}

func (c *Config) SetExcludes(list []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ExcludeModels = list
}

func (c *Config) Exposed() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ExposeModels
}

func (c *Config) SetExposed(list []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ExposeModels = list
}

func (c *Config) NewModelsPolicy() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.NewModelsDefault == NewModelsHide {
		return NewModelsHide
	}
	return NewModelsExpose
}

func (c *Config) SetNewModelsDefault(policy string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if policy == NewModelsHide {
		c.NewModelsDefault = NewModelsHide
	} else {
		c.NewModelsDefault = NewModelsExpose
	}
}

// SessionIdentityDisabled reports whether upstream requests should omit
// x-session-id and body.threadId.
func (c *Config) SessionIdentityDisabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.DisableSessionIdentity
}

func (c *Config) SetSessionIdentityDisabled(disabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.DisableSessionIdentity = disabled
}

// AuthDisabled reports whether local client Bearer authentication is disabled
// via config.yaml (no_auth) or the runtime --no-auth CLI flag.
func (c *Config) AuthDisabled() bool {
	if c == nil {
		return false
	}
	return c.NoAuth || c.noAuthRuntime
}

// isNoAuthDefaultHost reports whether host is explicitly allowed under no-auth
// mode without passing --allow-remote-no-auth.
func isNoAuthDefaultHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "localhost", "127.0.0.1":
		return true
	default:
		return false
	}
}

// validateNoAuthHost ensures no-auth mode only binds to localhost or 127.0.0.1
// unless --allow-remote-no-auth is set.
func validateNoAuthHost(cfg *Config) error {
	if cfg == nil || !cfg.AuthDisabled() {
		return nil
	}
	if isNoAuthDefaultHost(cfg.Host) || cfg.allowRemoteNoAuth {
		return nil
	}
	return fmt.Errorf(
		"refusing to run with no-auth enabled on host %q: default allowed hosts are localhost and 127.0.0.1; pass --allow-remote-no-auth to bind another address",
		cfg.Host,
	)
}

func (c *Config) IsModelExposed(model string) bool {
	c.mu.RLock()
	policy := c.NewModelsDefault
	excludes := c.ExcludeModels
	exposed := c.ExposeModels
	c.mu.RUnlock()
	if policy == NewModelsHide {
		return isModelIncluded(model, exposed)
	}
	return !isModelExcluded(model, excludes)
}

// SwitchNewModelsPolicy transitions between "expose" and "hide" while
// snapshotting the current catalog visibility so existing models keep their
// exact exposure state.
func (c *Config) SwitchNewModelsPolicy(target string, catalog []ModelInfo) {
	if target != NewModelsHide {
		target = NewModelsExpose
	}
	if c.NewModelsPolicy() == target {
		return
	}
	known := make(map[string]bool, len(catalog))
	for _, m := range catalog {
		known[m.ID] = true
	}
	if target == NewModelsHide {
		nextExposed := make([]string, 0, len(catalog))
		seen := make(map[string]bool, len(catalog))
		for _, m := range catalog {
			if c.IsModelExposed(m.ID) && !seen[m.ID] {
				nextExposed = append(nextExposed, m.ID)
				seen[m.ID] = true
			}
		}
		for _, e := range c.Exposed() {
			if !known[e] && !seen[e] {
				nextExposed = append(nextExposed, e)
				seen[e] = true
			}
		}
		c.mu.Lock()
		c.ExposeModels = nextExposed
		c.NewModelsDefault = NewModelsHide
		c.mu.Unlock()
		return
	}
	nextExcludes := make([]string, 0, len(catalog))
	seen := make(map[string]bool, len(catalog))
	for _, m := range catalog {
		if !c.IsModelExposed(m.ID) && !seen[m.ID] {
			nextExcludes = append(nextExcludes, m.ID)
			seen[m.ID] = true
		}
	}
	for _, e := range c.Excludes() {
		if known[e] || seen[e] {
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
			nextExcludes = append(nextExcludes, e)
			seen[e] = true
		}
	}
	c.mu.Lock()
	c.ExcludeModels = nextExcludes
	c.NewModelsDefault = NewModelsExpose
	c.mu.Unlock()
}

func (c *Config) UpstreamBaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.CommandCode.BaseURL
}

func (c *Config) SetUpstreamBaseURL(url string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.CommandCode.BaseURL = url
}

func (c *Config) ZDRMode() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if mode, ok := normalizeGlobalZDRMode(c.CommandCode.ZDR); ok {
		return mode
	}
	return ZDROff
}

func (c *Config) SetZDRMode(mode string) {
	norm, ok := normalizeGlobalZDRMode(mode)
	if !ok {
		norm = ZDROff
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if norm == ZDROff {
		c.CommandCode.ZDR = ""
	} else {
		c.CommandCode.ZDR = norm
	}
}

// MoatCreditsMode returns the global MOAT credits policy ("passthrough", "on",
// or "off"). Default is "passthrough".
func (c *Config) MoatCreditsMode() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if mode, ok := normalizeGlobalMoatCreditsMode(c.CommandCode.MoatCredits); ok {
		return mode
	}
	return MoatCreditsPassthrough
}

func (c *Config) SetMoatCreditsMode(mode string) {
	norm, ok := normalizeGlobalMoatCreditsMode(mode)
	if !ok {
		norm = MoatCreditsPassthrough
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if norm == MoatCreditsPassthrough {
		c.CommandCode.MoatCredits = ""
	} else {
		c.CommandCode.MoatCredits = norm
	}
}

func (c *Config) adminPassword() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.AdminPassword
}

func (c *Config) setAdminPassword(password string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.AdminPassword = password
}

func defaultConfig() (*Config, error) {
	apiKey, err := genAPIKey()
	if err != nil {
		return nil, err
	}
	adminPassword, err := genAdminPassword()
	if err != nil {
		return nil, err
	}
	// 生成的客户端密钥只写入 api_keys 列表；旧字段 api_key 仅用于兼容
	// 已有的手工配置，不再出现在新生成的文件里。
	c := &Config{
		AdminPassword: adminPassword,
		Host:          "localhost",
		Port:          11434,
		ExcludeModels: []string{"gpt-", "claude-", "gemini-"},
	}
	c.APIKeys = []ClientKeyConfig{{Name: "default", Key: apiKey}}
	c.CommandCode.BaseURL = "https://api.commandcode.ai"
	return c, nil
}

func genAPIKey() (string, error) {
	key, err := randomHex(24)
	if err != nil {
		return "", fmt.Errorf("generate api key: %w", err)
	}
	return "ccgw-" + key, nil
}

func genAdminPassword() (string, error) {
	// 12 位纯随机字符即可，不加可读前缀
	return randomPassword(12)
}

// loadConfig reads config.yaml and migrates the legacy single-key fields into
// the accounts and client-keys lists.
func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if len(cfg.CommandCode.Accounts) == 0 && cfg.CommandCode.APIKey != "" {
		cfg.CommandCode.Accounts = []AccountConfig{{Name: "default", APIKey: cfg.CommandCode.APIKey}}
	}
	if len(cfg.APIKeys) == 0 && cfg.APIKey != "" {
		cfg.APIKeys = []ClientKeyConfig{{Name: "default", Key: cfg.APIKey}}
	}
	return &cfg, nil
}

func saveConfig(path string, cfg *Config) error {
	cfg.mu.Lock()
	// Non-empty lists are the source of truth; keeping the legacy fields
	// would resurrect deleted keys on the next load.
	if len(cfg.CommandCode.Accounts) > 0 {
		cfg.CommandCode.APIKey = ""
	}
	if len(cfg.APIKeys) > 0 {
		cfg.APIKey = ""
	}
	data, err := yaml.Marshal(cfg)
	cfg.mu.Unlock()
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func writeConfigTemplate(path string, cfg *Config) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	template := "# cmdcode2api configuration\n" +
		"# See README.md for all options.\n" +
		"\n" +
		"# exclude_models is enabled by default for premium/non-open-source models\n" +
		"# (e.g., GPT, Claude, Gemini) that may be unavailable on certain plans.\n" +
		"# Remove entries below or set exclude_models: [] to make all models available.\n" +
		"\n" +
		"# commandcode.accounts holds one or more upstream API keys; requests are\n" +
		"# rotated across them. api_keys holds the local bearer keys that clients\n" +
		"# use to call this gateway; both are editable in the WebUI at /webui.\n" +
		"\n" +
		string(data)
	return os.WriteFile(path, []byte(template), 0600)
}
