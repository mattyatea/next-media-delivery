package config

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/highemerly/media-delivery/internal/cache/l2"
	"github.com/highemerly/media-delivery/internal/ratelimit"
)

type Config struct {
	Server   ServerConfig
	Admin    AdminConfig
	Cache    CacheConfig
	S3       S3Config
	Store    StoreConfig
	Fetch    FetchConfig
	Convert  ConvertConfig
	Fallback FallbackConfig
	Security SecurityConfig
	RateLimit RateLimitConfig
	L2        L2Config
	Log      LogConfig
}

type ServerConfig struct {
	Host           string
	Port           int
	MetricsPort    int
	RequestTimeout time.Duration
	WriteTimeout   time.Duration
	CDNName        string
}

type AdminConfig struct {
	Port int
}

type CacheConfig struct {
	Dir              string
	MaxBytes         int64
	TargetBytes      int64
	ControlSuccess   string
	Control4XX       string
	Control5XX       string
	ControlFailover  string
	ControlDeny      string
	AsyncWriteTimeout time.Duration
}

type S3Config struct {
	Enabled        bool
	Endpoint       string
	Bucket         string
	AccessKey      string
	SecretKey      string
	LifecycleDays  int
	RenewAfterDays int
}

type StoreConfig struct {
	Backend       string
	RedisAddr     string
	RedisPassword string
	RedisDB       int
}

type FetchConfig struct {
	Timeout      time.Duration
	MaxRedirects int
	MaxFileSize  int64
	// StreamMaxFileSize is the largest video / audio that is streamed to the
	// client instead of being fetched whole (STREAM_MAX_FILE_SIZE, fork
	// addition). 0 disables streaming: video / audio then go through the
	// buffered path and MAX_FILE_SIZE like before.
	StreamMaxFileSize int64
	// UserAgent overrides the outbound User-Agent (FETCH_USER_AGENT, fork
	// addition). "{version}" is replaced with the build version. Empty means
	// the built-in default.
	UserAgent string
}

// L2Config selects the L2 backend (fork addition). Backend "fs" stores L2
// on a shared filesystem (an NFS volume); "" keeps the upstream behaviour
// (S3_ENABLED, not implemented upstream yet).
type L2Config struct {
	Backend string
	FS      l2.FSConfig
}

// RateLimitConfig controls how long an origin's 429 is remembered (fork
// addition, see internal/ratelimit).
type RateLimitConfig struct {
	Default time.Duration
	Rules   []ratelimit.Rule
	// HostBackoff stops all requests to a host from its first 429 until the
	// window ends (RATELIMIT_HOST_BACKOFF, default true).
	HostBackoff bool
}

// Policy returns the ratelimit.Policy for this configuration.
func (r RateLimitConfig) Policy() ratelimit.Policy {
	return ratelimit.Policy{Default: r.Default, Rules: r.Rules}
}

type ConvertConfig struct {
	Concurrency    int
	WebPQuality    int
	PNGCompression int
	AnimQuality    int
	AVIFQuality    int
	AVIFSpeed      int
	AnimMaxSize    int64
	MaxPixels      int64
}

type FallbackConfig struct {
	Avatar  string
	Emoji   string
	Badge   string
	Default string
}

type SecurityConfig struct {
	AllowedPrivateCIDRs []string
	BlacklistDomains    []string
	BlacklistIPs        []string
	BlacklistFile       string
	// UnwrapHosts are Misskey servers whose /proxy/ redirects to this proxy
	// (UNWRAP_PROXY_HOSTS, fork addition); UnwrapMaxDepth limits nesting.
	UnwrapHosts    []string
	UnwrapMaxDepth int
	CircuitBreaker      CircuitConfig
	NegativeCache       NegCacheConfig
	DebugKey            string
}

type CircuitConfig struct {
	Enabled   bool
	Threshold int
	Timeout   time.Duration
}

type NegCacheConfig struct {
	TTL40X time.Duration
	TTL5XX time.Duration
}

type LogConfig struct {
	Level string
}

func Load() (*Config, error) {
	cfg := &Config{}

	cfg.Server.Host = getEnv("HOST", "0.0.0.0")
	cfg.Server.Port = getEnvInt("PORT", 3000)
	cfg.Server.MetricsPort = getEnvInt("METRICS_PORT", 0)
	cfg.Server.RequestTimeout = getEnvDuration("REQUEST_TIMEOUT", 60*time.Second)
	cfg.Server.WriteTimeout = getEnvDuration("WRITE_TIMEOUT", 120*time.Second)
	cfg.Server.CDNName = os.Getenv("CDN_NAME")

	cfg.Admin.Port = getEnvInt("ADMIN_PORT", 3001)

	cfg.Cache.Dir = getEnv("CACHE_DIR", "/cache")
	cfg.Cache.MaxBytes = getEnvBytes("CACHE_MAX_BYTES", 4*1024*1024*1024)   // 4GiB
	cfg.Cache.TargetBytes = getEnvBytes("CACHE_TARGET_BYTES", 3*1024*1024*1024) // 3GiB
	cfg.Cache.ControlSuccess = getEnv("CACHE_CONTROL_SUCCESS", "max-age=31536000, immutable")
	cfg.Cache.Control4XX = getEnv("CACHE_CONTROL_4XXERROR", "max-age=3600")
	cfg.Cache.Control5XX = getEnv("CACHE_CONTROL_5XXERROR", "max-age=120, must-revalidate")
	cfg.Cache.ControlFailover = getEnv("CACHE_CONTROL_FAILOVER", "max-age=86400")
	cfg.Cache.ControlDeny = getEnv("CACHE_CONTROL_DENY", "max-age=86400")
	cfg.Cache.AsyncWriteTimeout = getEnvDuration("ASYNC_WRITE_TIMEOUT", 30*time.Second)

	cfg.S3.Enabled = getEnvBool("S3_ENABLED", false)
	cfg.S3.Endpoint = os.Getenv("S3_ENDPOINT")
	cfg.S3.Bucket = os.Getenv("S3_BUCKET")
	cfg.S3.AccessKey = os.Getenv("S3_ACCESS_KEY")
	cfg.S3.SecretKey = os.Getenv("S3_SECRET_KEY")
	cfg.S3.LifecycleDays = getEnvInt("S3_LIFECYCLE_DAYS", 42)
	cfg.S3.RenewAfterDays = getEnvInt("S3_RENEW_AFTER_DAYS", 28)

	cfg.Store.Backend = getEnv("STORE_BACKEND", "memory")
	cfg.Store.RedisAddr = os.Getenv("REDIS_ADDR")
	cfg.Store.RedisPassword = os.Getenv("REDIS_PASSWORD")
	cfg.Store.RedisDB = getEnvInt("REDIS_DB", 0)

	cfg.Fetch.Timeout = getEnvDuration("FETCH_TIMEOUT", 30*time.Second)
	cfg.Fetch.MaxRedirects = getEnvInt("FETCH_MAX_REDIRECTS", 3)
	cfg.Fetch.MaxFileSize = getEnvBytes("MAX_FILE_SIZE", 250*1024*1024) // 250MiB
	cfg.Fetch.StreamMaxFileSize = getEnvBytes("STREAM_MAX_FILE_SIZE", 4*1024*1024*1024) // 4GiB
	cfg.Fetch.UserAgent = os.Getenv("FETCH_USER_AGENT")

	cfg.L2.Backend = os.Getenv("L2_BACKEND")
	cfg.L2.FS = l2.FSConfig{
		Dir:            os.Getenv("L2_FS_DIR"),
		MaxBytes:       getEnvBytes("L2_FS_MAX_BYTES", 10*1024*1024*1024),
		TargetBytes:    getEnvBytes("L2_FS_TARGET_BYTES", 0),
		TTL:            getEnvDuration("L2_FS_TTL", 90*24*time.Hour),
		TouchAfter:     getEnvDuration("L2_FS_TOUCH_AFTER", 24*time.Hour),
		ReadTimeout:    getEnvDuration("L2_FS_READ_TIMEOUT", 2*time.Second),
		WriteTimeout:   getEnvDuration("L2_FS_WRITE_TIMEOUT", 10*time.Second),
		MaxInflight:    getEnvInt("L2_FS_MAX_INFLIGHT", 16),
		MaxObjectBytes: getEnvBytes("L2_FS_MAX_OBJECT_BYTES", 32*1024*1024),
		CleanInterval:  getEnvDuration("L2_FS_CLEAN_INTERVAL", time.Hour),
	}

	cfg.RateLimit.Default = getEnvDuration("RATELIMIT_RETRY_DEFAULT", 60*time.Second)
	rules, err := ratelimit.ParseRules(os.Getenv("RATELIMIT_RETRY_HOSTS"))
	if err != nil {
		return nil, fmt.Errorf("RATELIMIT_RETRY_HOSTS: %w", err)
	}
	cfg.RateLimit.Rules = rules
	cfg.RateLimit.HostBackoff = getEnvBool("RATELIMIT_HOST_BACKOFF", true)

	cfg.Convert.Concurrency = getEnvInt("CONVERT_CONCURRENCY", runtime.NumCPU())
	cfg.Convert.WebPQuality = getEnvInt("CONVERT_WEBP_QUALITY", 80)
	cfg.Convert.PNGCompression = getEnvInt("CONVERT_PNG_COMPRESSION", 6)
	cfg.Convert.AnimQuality = getEnvInt("CONVERT_ANIM_QUALITY", 75)
	cfg.Convert.AnimMaxSize = getEnvBytes("CONVERT_ANIM_MAX_SIZE", 8*1024*1024) // 8MiB
	cfg.Convert.AVIFQuality = getEnvInt("CONVERT_AVIF_QUALITY", 60)
	cfg.Convert.AVIFSpeed = getEnvInt("CONVERT_AVIF_SPEED", 6)
	cfg.Convert.MaxPixels = int64(getEnvInt("CONVERT_MAX_PIXELS", 100_000_000))

	cfg.Fallback.Avatar = os.Getenv("FALLBACK_AVATAR")
	cfg.Fallback.Emoji = os.Getenv("FALLBACK_EMOJI")
	cfg.Fallback.Badge = os.Getenv("FALLBACK_BADGE")
	cfg.Fallback.Default = os.Getenv("FALLBACK_DEFAULT")

	allowedNets := os.Getenv("ORIGIN_ALLOWED_PRIVATE_NETWORKS")
	if allowedNets != "" {
		cfg.Security.AllowedPrivateCIDRs = splitComma(allowedNets)
	}
	blacklistDomains := os.Getenv("ORIGIN_BLACKLIST_DOMAINS")
	if blacklistDomains != "" {
		cfg.Security.BlacklistDomains = splitComma(blacklistDomains)
	}
	blacklistIPs := os.Getenv("ORIGIN_BLACKLIST_IPS")
	if blacklistIPs != "" {
		cfg.Security.BlacklistIPs = splitComma(blacklistIPs)
	}
	cfg.Security.BlacklistFile = os.Getenv("ORIGIN_BLACKLIST_FILE")
	if v := os.Getenv("UNWRAP_PROXY_HOSTS"); v != "" {
		cfg.Security.UnwrapHosts = splitComma(v)
	}
	cfg.Security.UnwrapMaxDepth = getEnvInt("UNWRAP_MAX_DEPTH", 5)

	cfg.Security.CircuitBreaker.Enabled = getEnvBool("CIRCUIT_BREAKER_ENABLED", true)
	cfg.Security.CircuitBreaker.Threshold = getEnvInt("CIRCUIT_BREAKER_THRESHOLD", 5)
	cfg.Security.CircuitBreaker.Timeout = getEnvDuration("CIRCUIT_BREAKER_TIMEOUT", 5*time.Minute)

	cfg.Security.NegativeCache.TTL40X = getEnvDuration("NEGATIVE_CACHE_TTL_40X", 24*time.Hour)
	cfg.Security.NegativeCache.TTL5XX = getEnvDuration("NEGATIVE_CACHE_TTL_5XX", 5*time.Minute)
	cfg.Security.DebugKey = os.Getenv("DEBUG_KEY")

	cfg.Log.Level = getEnv("LOG_LEVEL", "INFO")

	return cfg, cfg.validate()
}

func (c *Config) validate() error {
	if p := c.Server.MetricsPort; p != 0 && (p < 1 || p > 65535 || p == c.Server.Port || p == c.Admin.Port) {
		return fmt.Errorf("METRICS_PORT must be 0 or a distinct port in 1..65535")
	}
	if c.Server.WriteTimeout > 0 && c.Server.WriteTimeout <= c.Server.RequestTimeout {
		return fmt.Errorf("WRITE_TIMEOUT (%s) must be greater than REQUEST_TIMEOUT (%s)",
			c.Server.WriteTimeout, c.Server.RequestTimeout)
	}
	if c.S3.Enabled {
		if c.S3.RenewAfterDays >= c.S3.LifecycleDays {
			return fmt.Errorf("S3_RENEW_AFTER_DAYS (%d) must be less than S3_LIFECYCLE_DAYS (%d)",
				c.S3.RenewAfterDays, c.S3.LifecycleDays)
		}
		if c.S3.Endpoint == "" {
			return fmt.Errorf("S3_ENDPOINT is required when S3_ENABLED=true")
		}
		if c.S3.Bucket == "" {
			return fmt.Errorf("S3_BUCKET is required when S3_ENABLED=true")
		}
	}
	switch c.L2.Backend {
	case "":
	case "fs":
		if c.L2.FS.Dir == "" {
			return fmt.Errorf("L2_FS_DIR is required when L2_BACKEND=fs")
		}
		if c.L2.FS.MaxBytes <= 0 {
			return fmt.Errorf("L2_FS_MAX_BYTES must be positive")
		}
	default:
		return fmt.Errorf("L2_BACKEND %q: want \"fs\" or empty", c.L2.Backend)
	}
	if c.RateLimit.Default < ratelimit.MinRetry {
		return fmt.Errorf("RATELIMIT_RETRY_DEFAULT (%s) must be at least %s", c.RateLimit.Default, ratelimit.MinRetry)
	}
	if c.Store.Backend == "redis" && c.Store.RedisAddr == "" {
		return fmt.Errorf("REDIS_ADDR is required when STORE_BACKEND=redis")
	}
	return nil
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func getEnvBool(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func getEnvDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

// getEnvBytes parses byte sizes. Supports plain integers and GiB/MiB/KiB suffixes.
func getEnvBytes(key string, def int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	multipliers := map[string]int64{
		"GiB": 1024 * 1024 * 1024,
		"MiB": 1024 * 1024,
		"KiB": 1024,
		"GB":  1000 * 1000 * 1000,
		"MB":  1000 * 1000,
		"KB":  1000,
	}
	for suffix, mult := range multipliers {
		if strings.HasSuffix(v, suffix) {
			n, err := strconv.ParseInt(strings.TrimSuffix(v, suffix), 10, 64)
			if err != nil {
				return def
			}
			return n * mult
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return def
	}
	return n
}

func splitComma(s string) []string {
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			result = append(result, t)
		}
	}
	return result
}
