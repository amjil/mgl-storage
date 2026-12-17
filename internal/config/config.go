package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	AppEnv  string
	AppHost string
	AppPort int

	DatabaseURL string

	AmjilIDBaseURL      string
	AmjilIDJWKSURL      string
	AmjilIDClientID     string
	AmjilIDClientSecret string
	// AmjilIDClientAppMap: OAuth client_id -> app_name（如 xamt）。
	// 格式: clientUUID:xamt,otherUUID:nomio
	AmjilIDClientAppMap map[string]string

	// InternalServiceTokens: service_name -> shared secret for X-Service-Name/X-Service-Token.
	// Format: serviceA:secretA,serviceB:secretB
	InternalServiceTokens map[string]string
	// GrantSecret is the HMAC key used to verify short-lived storage grant tokens.
	GrantSecret string
	// CORSAllowedOrigins lists browser origins allowed for CORS (empty = deny cross-origin).
	CORSAllowedOrigins []string

	S3Endpoint              string
	S3Region                string
	S3Bucket                string
	S3AccessKey             string
	S3SecretKey             string
	S3UsePathStyle          bool
	S3ChecksumWhenRequired  bool
	S3ConnectTimeout        time.Duration
	S3ResponseHeaderTimeout time.Duration

	MaxFileSize                  int64
	MaxImageFileSize             int64
	MaxImagePixels               int64
	MediumMaxEdge                int
	ThumbnailMaxEdge             int
	MaxConcurrentUploads         int
	MaxConcurrentImageProcessing int
	KeepOriginalImage            bool

	TempDir string

	CleanupInterval      time.Duration
	CleanupBatchSize     int
	CleanupMaxRetryDelay time.Duration

	EventBusEnabled  bool
	EventBusURL      string
	EventBusUser     string
	EventBusPassword string
	EventBusToken    string
	EventBusTLSCA    string

	// PurgeKeepReferenced controls account-deletion cleanup:
	// true (default) keeps objects still referenced by other services (e.g. messaging);
	// false erases all owned objects and emits mgl.storage.object.deleted.
	PurgeKeepReferenced bool
}

func (c *Config) ListenAddr() string {
	return fmt.Sprintf("%s:%d", c.AppHost, c.AppPort)
}

func Load() (*Config, error) {
	cfg := &Config{
		AppEnv:                       getEnv("APP_ENV", "production"),
		AppHost:                      getEnv("APP_HOST", "127.0.0.1"),
		AppPort:                      getEnvInt("APP_PORT", 5000),
		DatabaseURL:                  strings.TrimSpace(os.Getenv("DATABASE_URL")),
		AmjilIDBaseURL:               strings.TrimRight(getEnv("AMJIL_ID_BASE_URL", "https://id.amjil.net"), "/"),
		AmjilIDJWKSURL:               strings.TrimSpace(os.Getenv("AMJIL_ID_JWKS_URL")),
		AmjilIDClientID:              strings.TrimSpace(os.Getenv("AMJIL_ID_CLIENT_ID")),
		AmjilIDClientSecret:          strings.TrimSpace(os.Getenv("AMJIL_ID_CLIENT_SECRET")),
		AmjilIDClientAppMap:          parseClientAppMap(os.Getenv("AMJIL_ID_CLIENT_APP_MAP")),
		InternalServiceTokens:        parseServiceTokenMap(os.Getenv("INTERNAL_SERVICE_TOKENS")),
		GrantSecret:                  strings.TrimSpace(os.Getenv("STORAGE_GRANT_SECRET")),
		CORSAllowedOrigins:           parseCSVList(os.Getenv("CORS_ALLOWED_ORIGINS")),
		S3Endpoint:                   strings.TrimRight(strings.TrimSpace(os.Getenv("S3_ENDPOINT")), "/"),
		S3Region:                     getEnv("S3_REGION", "us-east-1"),
		S3Bucket:                     strings.TrimSpace(os.Getenv("S3_BUCKET")),
		S3AccessKey:                  strings.TrimSpace(os.Getenv("S3_ACCESS_KEY")),
		S3SecretKey:                  strings.TrimSpace(os.Getenv("S3_SECRET_KEY")),
		S3UsePathStyle:               getEnvBool("S3_USE_PATH_STYLE", true),
		S3ChecksumWhenRequired:       getEnvBool("S3_CHECKSUM_WHEN_REQUIRED", false),
		S3ConnectTimeout:             getEnvDuration("S3_CONNECT_TIMEOUT", 5*time.Second),
		S3ResponseHeaderTimeout:      getEnvDuration("S3_RESPONSE_HEADER_TIMEOUT", 30*time.Second),
		MaxFileSize:                  getEnvInt64("MAX_FILE_SIZE", 10*1024*1024),
		MaxImageFileSize:             getEnvInt64("MAX_IMAGE_FILE_SIZE", 10*1024*1024),
		MaxImagePixels:               getEnvInt64("MAX_IMAGE_PIXELS", 20_000_000),
		MediumMaxEdge:                getEnvInt("MEDIUM_MAX_EDGE", 1024),
		ThumbnailMaxEdge:             getEnvInt("THUMBNAIL_MAX_EDGE", 320),
		MaxConcurrentUploads:         getEnvInt("MAX_CONCURRENT_UPLOADS", 10),
		MaxConcurrentImageProcessing: getEnvInt("MAX_CONCURRENT_IMAGE_PROCESSING", 2),
		KeepOriginalImage:            getEnvBool("KEEP_ORIGINAL_IMAGE", false),
		TempDir:                      getEnv("TEMP_DIR", "/tmp/mgl-storage"),
		CleanupInterval:              getEnvDuration("CLEANUP_INTERVAL", 30*time.Second),
		CleanupBatchSize:             getEnvInt("CLEANUP_BATCH_SIZE", 50),
		CleanupMaxRetryDelay:         getEnvDuration("CLEANUP_MAX_RETRY_DELAY", time.Hour),
		EventBusEnabled:              getEnvBool("EVENT_BUS_ENABLED", false),
		EventBusURL:                  getEnv("MGL_EVENT_BUS_ENDPOINT", "nats://127.0.0.1:4222"),
		EventBusUser:                 getEnv("MGL_EVENT_BUS_USER", "mgl-storage"),
		EventBusPassword:             strings.TrimSpace(os.Getenv("MGL_EVENT_BUS_PASSWORD")),
		EventBusToken:                strings.TrimSpace(os.Getenv("MGL_EVENT_BUS_TOKEN")),
		EventBusTLSCA:                strings.TrimSpace(os.Getenv("MGL_EVENT_BUS_TLS_CA")),
		PurgeKeepReferenced:          getEnvBool("STORAGE_PURGE_KEEP_REFERENCED", true),
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	required := map[string]string{
		"DATABASE_URL":  c.DatabaseURL,
		"S3_ENDPOINT":   c.S3Endpoint,
		"S3_BUCKET":     c.S3Bucket,
		"S3_ACCESS_KEY": c.S3AccessKey,
		"S3_SECRET_KEY": c.S3SecretKey,
	}
	for k, v := range required {
		if v == "" {
			return fmt.Errorf("missing required env: %s", k)
		}
	}
	if c.MaxFileSize <= 0 ||
		c.MaxImageFileSize <= 0 ||
		c.MaxImagePixels <= 0 ||
		c.MediumMaxEdge <= 0 ||
		c.ThumbnailMaxEdge <= 0 ||
		c.MaxConcurrentUploads <= 0 ||
		c.MaxConcurrentImageProcessing <= 0 ||
		c.CleanupBatchSize <= 0 {
		return fmt.Errorf("limits, image edges, concurrency, and batch sizes must be positive")
	}
	return nil
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvInt64(key string, fallback int64) int64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvBool(key string, fallback bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}

// parseClientAppMap 解析 "clientID:app,clientID:app" 映射表。
func parseClientAppMap(raw string) map[string]string {
	out := make(map[string]string)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		clientID, app, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		clientID = strings.TrimSpace(clientID)
		app = strings.ToLower(strings.TrimSpace(app))
		if clientID == "" || app == "" {
			continue
		}
		out[clientID] = app
	}
	return out
}

// parseServiceTokenMap parses "serviceA:secretA,serviceB:secretB".
func parseServiceTokenMap(raw string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(strings.TrimSpace(raw), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, token, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		token = strings.TrimSpace(token)
		if name != "" && token != "" {
			out[name] = token
		}
	}
	return out
}

// parseCSVList splits a comma-separated environment value into trimmed non-empty entries.
func parseCSVList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, strings.TrimRight(v, "/"))
		}
	}
	return out
}
