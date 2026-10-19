package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds all configuration for the application
type Config struct {
	// ClickHouse configuration
	ClickHouseHost string
	ClickHousePort int
	ClickHouseDB   string
	ClickHouseUser string
	ClickHousePass string

	// Log directories
	LogDirs     []string // Paths to event log directories (журнал регистрации)
	TechLogDirs []string // Paths to tech log directories (технологический журнал)

	InitialOffsetMode  string
	InitialOffsetRoots []string

	// Parser settings
	LogRetentionDays    int  // TTL in days
	ReadOnly            bool // Technical mode: read logs but don't write to ClickHouse
	EnableDeduplication bool // Enable deduplication check (slower but prevents duplicates)
	MaxWorkers          int  // Max parallel workers for file processing (default: 4)
	MaxGlobalWorkers    int  // Global limit across readers/tailers (<=0 uses MaxWorkers)
	BatchSize           int  // Batch size for ClickHouse inserts (default: 5000)
	BatchFlushTimeout   int  // Batch flush timeout in milliseconds (default: 1000)

	// MCP settings
	MCPPort          int
	ClusterMapPath   string // Path to cluster_map.yaml (used only by MCP server, not parser)
	SourcesFile      string
	TechLogConfigDir string // Directory for logcfg.xml file (mounted from host)

	// Retry settings
	RetryMaxAttempts  int     // Maximum retry attempts (default: 3)
	RetryInitialDelay int     // Initial retry delay in milliseconds (default: 100)
	RetryMaxDelay     int     // Maximum retry delay in milliseconds (default: 5000)
	RetryMultiplier   float64 // Exponential backoff multiplier (default: 2.0)

	// Observability
	LogLevel       string // debug = debug file, info/warn/error = service logs to file (default: error)
	TracingEnabled bool
	OTLPEndpoint   string // OTLP endpoint (e.g., "localhost:4317" for gRPC, "http://localhost:4318" for HTTP)
	OTLPProtocol   string // "grpc" or "http" (default: "grpc")
	ServiceName    string // Service name for OpenTelemetry (default: "1c-log-checker")
	ServiceVersion string // Service version (default: "0.1.0")

	// Internal (computed)
	IsInDocker bool // Auto-detected based on CLICKHOUSE_HOST
}

// Load loads configuration from environment variables
func Load() (*Config, error) {
	cfg := &Config{
		InitialOffsetMode:  getEnv("INITIAL_OFFSET_MODE", "beginning"),
		InitialOffsetRoots: parsePathList(getEnv("INITIAL_OFFSET_ROOTS", "")),
		ClickHouseHost:     getEnv("CLICKHOUSE_HOST", "localhost"),
		ClickHousePort:     getEnvInt("CLICKHOUSE_PORT", 9000),
		ClickHouseDB:       getEnv("CLICKHOUSE_DB", "logs"),
		ClickHouseUser:     getEnv("CLICKHOUSE_USER", "default"),
		ClickHousePass:     getEnv("CLICKHOUSE_PASSWORD", ""),

		LogDirs:     parsePathList(getEnv("LOG_DIRS", "")),
		TechLogDirs: parsePathList(getEnv("TECHLOG_DIRS", "")),

		LogRetentionDays:    getEnvInt("LOG_RETENTION_DAYS", 30),
		ReadOnly:            getEnvBool("READ_ONLY", false),
		EnableDeduplication: getEnvBool("ENABLE_DEDUPLICATION", false),
		MaxWorkers:          getEnvInt("MAX_WORKERS", 4),
		MaxGlobalWorkers:    getEnvInt("MAX_GLOBAL_WORKERS", 0),
		BatchSize:           getEnvInt("BATCH_SIZE", 5000),
		BatchFlushTimeout:   getEnvInt("BATCH_FLUSH_TIMEOUT", 1000),

		MCPPort:          getEnvInt("MCP_PORT", 8080),
		SourcesFile:      getEnv("ONEC_SOURCES_FILE", ""),
		ClusterMapPath:   getEnv("CLUSTER_MAP_PATH", "configs/cluster_map.yaml"),
		TechLogConfigDir: getEnv("TECHLOG_CONFIG_DIR", "/app/configs/techlog"), // Default inside container

		RetryMaxAttempts:  getEnvInt("RETRY_MAX_ATTEMPTS", 3),
		RetryInitialDelay: getEnvInt("RETRY_INITIAL_DELAY", 100), // milliseconds
		RetryMaxDelay:     getEnvInt("RETRY_MAX_DELAY", 5000),    // milliseconds
		RetryMultiplier:   getEnvFloat("RETRY_MULTIPLIER", 2.0),

		LogLevel:       getEnv("LOG_LEVEL", "error"), // Default: error (logs to file enabled)
		TracingEnabled: getEnvBool("TRACING_ENABLED", false),
		OTLPEndpoint:   getEnv("OTLP_ENDPOINT", ""),
		OTLPProtocol:   getEnv("OTLP_PROTOCOL", "grpc"),
		ServiceName:    getEnv("SERVICE_NAME", "1c-log-checker"),
		ServiceVersion: getEnv("SERVICE_VERSION", "0.1.0"),

		IsInDocker: getEnv("CLICKHOUSE_HOST", "localhost") != "localhost",
	}

	if err := cfg.validateInitialOffsets(); err != nil {
		return nil, err
	}

	// Validate configuration
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}

	return cfg, nil
}

// Validate checks if the configuration is valid
func (c *Config) Validate() error {
	if c.ClickHouseHost == "" {
		return fmt.Errorf("CLICKHOUSE_HOST is required")
	}
	if c.ClickHousePort <= 0 || c.ClickHousePort > 65535 {
		return fmt.Errorf("CLICKHOUSE_PORT must be between 1 and 65535")
	}
	if c.ClickHouseDB == "" {
		return fmt.Errorf("CLICKHOUSE_DB is required")
	}
	// Note: LOG_DIRS and TECHLOG_DIRS are optional
	// They are required only for parser service, not for MCP server
	if c.LogRetentionDays < 1 {
		return fmt.Errorf("LOG_RETENTION_DAYS must be at least 1")
	}
	if c.MCPPort <= 0 || c.MCPPort > 65535 {
		return fmt.Errorf("MCP_PORT must be between 1 and 65535")
	}

	return nil
}

// getEnv gets an environment variable or returns a default value
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// getEnvInt gets an integer environment variable or returns a default value
func getEnvInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if intValue, err := strconv.Atoi(value); err == nil {
			return intValue
		}
	}
	return defaultValue
}

// getEnvBool gets a boolean environment variable or returns a default value
func getEnvBool(key string, defaultValue bool) bool {
	if value := os.Getenv(key); value != "" {
		if boolValue, err := strconv.ParseBool(value); err == nil {
			return boolValue
		}
	}
	return defaultValue
}

// getEnvFloat gets a float environment variable or returns a default value
func getEnvFloat(key string, defaultValue float64) float64 {
	if value := os.Getenv(key); value != "" {
		if floatValue, err := strconv.ParseFloat(value, 64); err == nil {
			return floatValue
		}
	}
	return defaultValue
}

// parsePathList parses a semicolon-separated list of paths
func parsePathList(pathsStr string) []string {
	if pathsStr == "" {
		return nil
	}

	paths := strings.Split(pathsStr, ";")
	result := make([]string, 0, len(paths))

	for _, path := range paths {
		trimmed := strings.TrimSpace(path)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}

	return result
}
