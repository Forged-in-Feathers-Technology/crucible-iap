// SPDX-License-Identifier: AGPL-3.0-or-later
package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/spf13/viper"
)

var (
	reMemLimit = regexp.MustCompile(`^(\d+)([mMgG])$`)
)

type Config struct {
	Env        string `mapstructure:"CRUCIBLE_ENV"`
	BaseURL    string `mapstructure:"CRUCIBLE_BASE_URL"`
	UIBaseURL  string `mapstructure:"CRUCIBLE_UI_BASE_URL"` // defaults to BaseURL
	ListenAddr string `mapstructure:"CRUCIBLE_LISTEN_ADDR"`
	SecretKey  string `mapstructure:"CRUCIBLE_SECRET_KEY"`

	// Database
	DatabaseURLRaw   string `mapstructure:"DATABASE_URL"`
	PostgresSSLMode  string `mapstructure:"POSTGRES_SSLMODE"`
	PostgresHost     string `mapstructure:"POSTGRES_HOST"`
	PostgresPort     int    `mapstructure:"POSTGRES_PORT"`
	PostgresDB       string `mapstructure:"POSTGRES_DB"`
	PostgresUser     string `mapstructure:"POSTGRES_USER"`
	PostgresPassword string `mapstructure:"POSTGRES_PASSWORD"`

	// Object storage
	MinioEndpoint                string `mapstructure:"MINIO_ENDPOINT"`
	MinioAccessKey               string `mapstructure:"MINIO_ACCESS_KEY"`
	MinioSecretKey               string `mapstructure:"MINIO_SECRET_KEY"`
	MinioBucketState             string `mapstructure:"MINIO_BUCKET_STATE"`
	MinioBucketArtifacts         string `mapstructure:"MINIO_BUCKET_ARTIFACTS"`
	MinioUseSSL                  bool   `mapstructure:"MINIO_USE_SSL"`
	MinioMigrationSourceEndpoint string `mapstructure:"MINIO_MIGRATION_SOURCE_ENDPOINT"`
	MinioMigrationSourceUseSSL   bool   `mapstructure:"MINIO_MIGRATION_SOURCE_USE_SSL"`

	// OIDC
	OIDCIssuerURL    string `mapstructure:"OIDC_ISSUER_URL"`
	OIDCClientID     string `mapstructure:"OIDC_CLIENT_ID"`
	OIDCClientSecret string `mapstructure:"OIDC_CLIENT_SECRET"`
	OIDCRedirectURL  string `mapstructure:"OIDC_REDIRECT_URL"`
	// Accept sign-ins whose email_verified claim is false. Only safe when users cannot set their own email at the provider.
	OIDCAllowUnverifiedEmail bool `mapstructure:"OIDC_ALLOW_UNVERIFIED_EMAIL"`

	// Local auth (simple email/password, for deployments without an IdP)
	LocalAuthEnabled  bool   `mapstructure:"LOCAL_AUTH_ENABLED"`
	LocalAuthEmail    string `mapstructure:"LOCAL_AUTH_EMAIL"`
	LocalAuthPassword string `mapstructure:"LOCAL_AUTH_PASSWORD"`

	// Runner
	RunnerDefaultImage      string `mapstructure:"RUNNER_DEFAULT_IMAGE"`
	RunnerMaxConcurrent     int    `mapstructure:"RUNNER_MAX_CONCURRENT"`
	RunnerJobTimeoutMinutes int    `mapstructure:"RUNNER_JOB_TIMEOUT_MINUTES"`
	RunnerMemoryLimit       string `mapstructure:"RUNNER_MEMORY_LIMIT"`
	RunnerCPULimit          string `mapstructure:"RUNNER_CPU_LIMIT"`
	RunnerNetwork           string `mapstructure:"RUNNER_NETWORK"`
	// RunnerAPIURL is the URL runner containers use to call back to the Crucible
	// API (state backend, status callbacks). Set this to the internal Docker
	// service URL (e.g. http://crucible-api:8080) so runners on the isolated
	// crucible-runner network don't need to traverse the public internet.
	// If empty, falls back to the URL derived from the incoming HTTP request.
	RunnerAPIURL string `mapstructure:"RUNNER_API_URL"`

	// TrustedProxies is a comma-separated list of CIDRs of the reverse proxies
	// whose X-Forwarded-For header is trusted when deriving the client IP.
	// Empty means loopback, link-local, RFC1918 and ULA ranges. Setting it
	// replaces that default, so only the listed ranges are trusted.
	TrustedProxies string `mapstructure:"TRUSTED_PROXIES"`

	// AI run troubleshooting. AI_PROVIDER: "anthropic" (default) or "openai".
	// ANTHROPIC_API_KEY kept for backward-compat; AI_API_KEY takes precedence.
	AnthropicAPIKey string `mapstructure:"ANTHROPIC_API_KEY"`
	AIAPIKey        string `mapstructure:"AI_API_KEY"`
	AIProvider      string `mapstructure:"AI_PROVIDER"`
	AIModel         string `mapstructure:"AI_MODEL"`
	AIBaseURL       string `mapstructure:"AI_BASE_URL"`

	// Multi-org
	// CRUCIBLE_INSTANCE_ADMIN_EMAIL: on first login the matching user gets is_instance_admin=true.
	// CRUCIBLE_DISABLE_PERSONAL_ORGS: skip auto-creating a personal workspace on login (MSP mode).
	InstanceAdminEmail  string `mapstructure:"CRUCIBLE_INSTANCE_ADMIN_EMAIL"`
	DisablePersonalOrgs bool   `mapstructure:"CRUCIBLE_DISABLE_PERSONAL_ORGS"`
}

func Load() (*Config, error) {
	v := viper.New()

	// Defaults
	// Core
	v.SetDefault("CRUCIBLE_ENV", "production")
	v.SetDefault("CRUCIBLE_BASE_URL", "")
	v.SetDefault("CRUCIBLE_UI_BASE_URL", "")
	v.SetDefault("CRUCIBLE_LISTEN_ADDR", "0.0.0.0:8080")
	v.SetDefault("CRUCIBLE_SECRET_KEY", "")

	// OIDC
	v.SetDefault("OIDC_ISSUER_URL", "")
	v.SetDefault("OIDC_CLIENT_ID", "")
	v.SetDefault("OIDC_CLIENT_SECRET", "")
	v.SetDefault("OIDC_REDIRECT_URL", "")
	v.SetDefault("OIDC_ALLOW_UNVERIFIED_EMAIL", false)

	// Local auth
	v.SetDefault("LOCAL_AUTH_ENABLED", false)
	v.SetDefault("LOCAL_AUTH_EMAIL", "")
	v.SetDefault("LOCAL_AUTH_PASSWORD", "")
	v.SetDefault("DATABASE_URL", "")
	v.SetDefault("POSTGRES_SSLMODE", "disable")
	v.SetDefault("POSTGRES_HOST", "localhost")
	v.SetDefault("POSTGRES_PORT", 5432)
	v.SetDefault("POSTGRES_DB", "crucible")
	v.SetDefault("POSTGRES_USER", "")
	v.SetDefault("POSTGRES_PASSWORD", "")
	v.SetDefault("MINIO_ENDPOINT", "")
	v.SetDefault("MINIO_ACCESS_KEY", "")
	v.SetDefault("MINIO_SECRET_KEY", "")
	v.SetDefault("MINIO_BUCKET_STATE", "crucible-state")
	v.SetDefault("MINIO_BUCKET_ARTIFACTS", "crucible-artifacts")
	v.SetDefault("MINIO_USE_SSL", false)
	v.SetDefault("MINIO_MIGRATION_SOURCE_ENDPOINT", "minio-migration-source:9000")
	v.SetDefault("MINIO_MIGRATION_SOURCE_USE_SSL", false)
	v.SetDefault("RUNNER_DEFAULT_IMAGE", "ghcr.io/forged-in-feathers-technology/crucible-iap-runner:latest")
	v.SetDefault("RUNNER_MAX_CONCURRENT", 5)
	v.SetDefault("RUNNER_JOB_TIMEOUT_MINUTES", 60)
	v.SetDefault("RUNNER_MEMORY_LIMIT", "2g")
	v.SetDefault("RUNNER_CPU_LIMIT", "1.0")
	v.SetDefault("RUNNER_NETWORK", "crucible-runner")
	v.SetDefault("RUNNER_API_URL", "")
	v.SetDefault("TRUSTED_PROXIES", "")
	v.SetDefault("CRUCIBLE_INSTANCE_ADMIN_EMAIL", "")
	v.SetDefault("CRUCIBLE_DISABLE_PERSONAL_ORGS", false)

	v.AutomaticEnv()

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}

	return &cfg, nil
}

// ValidateServe runs additional checks that are only required when running the
// server (not for migrate or version subcommands).
func (c *Config) ValidateServe() error {
	if c.SecretKey == "" {
		return fmt.Errorf("CRUCIBLE_SECRET_KEY is required")
	}
	if len(c.SecretKey) < 32 {
		return fmt.Errorf("CRUCIBLE_SECRET_KEY must be at least 32 characters (got %d)", len(c.SecretKey))
	}
	if c.OIDCIssuerURL == "" && !c.LocalAuthEnabled {
		return fmt.Errorf("at least one auth method must be configured: set OIDC_ISSUER_URL or LOCAL_AUTH_ENABLED=true")
	}
	if c.LocalAuthEnabled && (c.LocalAuthEmail == "" || c.LocalAuthPassword == "") {
		return fmt.Errorf("LOCAL_AUTH_EMAIL and LOCAL_AUTH_PASSWORD are required when LOCAL_AUTH_ENABLED=true")
	}

	if err := validateRunnerLimits(c.RunnerMemoryLimit, c.RunnerCPULimit); err != nil {
		return err
	}

	if _, err := ParseTrustedProxies(c.TrustedProxies); err != nil {
		return fmt.Errorf("TRUSTED_PROXIES: %w", err)
	}

	// Warn on known-default values that signal an operator forgot to customise .env.
	for _, pair := range [][2]string{
		{"POSTGRES_PASSWORD", c.PostgresPassword},
		{"MINIO_SECRET_KEY", c.MinioSecretKey},
	} {
		if pair[1] == "change-me" || pair[1] == "changeme" || pair[1] == "password" || pair[1] == "secret" {
			slog.Warn("insecure default detected — change this before exposing to the network", "var", pair[0])
		}
	}

	return nil
}

// ParseTrustedProxies parses the TRUSTED_PROXIES value: comma-separated CIDRs.
// Whitespace and empty entries are ignored, host bits are masked (10.1.2.3/8
// becomes 10.0.0.0/8). The error names the first bad entry; a single address
// must be written with a prefix length (a.b.c.d/32).
func ParseTrustedProxies(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		p, err := netip.ParsePrefix(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid entry %q: expected a CIDR such as 10.0.0.0/8 (write a single address as a.b.c.d/32): %w", entry, err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func validateRunnerLimits(memLimit, cpuLimit string) error {
	if memLimit != "" {
		m := reMemLimit.FindStringSubmatch(memLimit)
		if m == nil {
			return fmt.Errorf("RUNNER_MEMORY_LIMIT %q is invalid — expected format: 512m or 2g", memLimit)
		}
		val, _ := strconv.ParseInt(m[1], 10, 64)
		unit := m[2]
		var mb int64
		if unit == "g" || unit == "G" {
			mb = val * 1024
		} else {
			mb = val
		}
		if mb < 128 {
			return fmt.Errorf("RUNNER_MEMORY_LIMIT must be at least 128m")
		}
	}
	if cpuLimit != "" {
		f, err := strconv.ParseFloat(cpuLimit, 64)
		if err != nil || f <= 0 {
			return fmt.Errorf("RUNNER_CPU_LIMIT %q is invalid — expected a positive number (e.g. 1.0)", cpuLimit)
		}
	}
	return nil
}

// DatabaseURL preserves an explicit pgx DSN, including multi-host and pool options.
func (c *Config) DatabaseURL() string {
	if c.DatabaseURLRaw != "" {
		return c.DatabaseURLRaw
	}
	mode := c.PostgresSSLMode
	if mode == "" {
		mode = "disable"
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(c.PostgresUser, c.PostgresPassword),
		Host:     net.JoinHostPort(c.PostgresHost, strconv.Itoa(c.PostgresPort)),
		Path:     "/" + c.PostgresDB,
		RawQuery: url.Values{"sslmode": {mode}}.Encode(),
	}
	return u.String()
}

// DatabaseSource is safe to log; it never returns the DSN or credentials.
func (c *Config) DatabaseSource() string {
	if c.DatabaseURLRaw != "" {
		return "DATABASE_URL"
	}
	return "POSTGRES_*"
}

func (c *Config) IsDev() bool {
	return c.Env == "development"
}
