// Package config provides configuration loading for the nri-net-path integration.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config holds the integration configuration loaded from environment variables.
type Config struct {
	// TargetsFile is the path to the YAML file containing target definitions.
	TargetsFile string

	// Trace settings
	MaxHops     int
	Retries     int
	Timeout     time.Duration
	NextHopWait time.Duration
	MaxUnreply  int
	Concurrency int

	// GeoIP settings
	GeoIPEnabled bool

	// Multipath is the default for targets that don't set multipath (env MULTIPATH).
	Multipath bool

	// ASNDatabase is a local MaxMind GeoLite2-ASN file for hop and destination ASNs (env ASN_DB).
	ASNDatabase string

	// Loaded targets
	Targets []Target
}

// Target represents a single target to monitor for network path performance.
type Target struct {
	// Host is the IP address or domain name to monitor.
	Host string `yaml:"host"`

	// Name is an optional friendly name for this target (defaults to Host if not specified).
	Name string `yaml:"name,omitempty"`

	// Protocol specifies the probe protocol: "icmp", "tcp", or "udp".
	// Defaults to "icmp" if not specified.
	Protocol string `yaml:"protocol,omitempty"`

	// Port is the destination port for TCP/UDP probes.
	// Required for TCP/UDP protocols.
	Port int `yaml:"port,omitempty"`

	// MaxHops is the maximum number of hops to trace (overrides global).
	MaxHops int `yaml:"max_hops,omitempty"`

	// Retries is the number of retry attempts per hop (overrides global).
	Retries int `yaml:"retries,omitempty"`

	// Multipath adds a UDP pass with many flows to find load-balanced (ECMP) paths (overrides MULTIPATH).
	Multipath *bool `yaml:"multipath,omitempty"`

	// Tags are custom key-value pairs to add to metrics for this target.
	Tags map[string]string `yaml:"tags,omitempty"`

	// Enabled allows disabling a target without removing it from config.
	// Defaults to true.
	Enabled *bool `yaml:"enabled,omitempty"`
}

// TargetsFile represents the structure of the targets YAML file.
type TargetsFile struct {
	Targets []Target `yaml:"targets"`
}

// LoadFromEnv loads configuration from environment variables.
func LoadFromEnv() *Config {
	return &Config{
		TargetsFile:  getEnvOrDefault("TARGETS_FILE", "/etc/newrelic-infra/integrations.d/targets.yml"),
		MaxHops:      getEnvInt("MAX_HOPS", 30),
		Retries:      getEnvInt("RETRIES", 3),
		Timeout:      getEnvDuration("PROBE_TIMEOUT", 5*time.Second),
		NextHopWait:  getEnvDuration("NEXT_HOP_WAIT", 100*time.Millisecond),
		MaxUnreply:   getEnvInt("MAX_UNREPLY", 8),
		Concurrency:  getEnvInt("MAX_CONCURRENCY", 10),
		GeoIPEnabled: getEnvBool("GEOIP_ENABLE", true),
		Multipath:    getEnvBool("MULTIPATH", false),
		ASNDatabase:  os.Getenv("ASN_DB"),
		Targets:      []Target{},
	}
}

// LoadTargets loads targets from the configured targets file.
func (c *Config) LoadTargets() error {
	if c.TargetsFile == "" {
		return &ConfigError{
			Field:   "TARGETS_FILE",
			Message: "targets file path is required",
		}
	}

	data, err := os.ReadFile(c.TargetsFile)
	if err != nil {
		return &ConfigError{
			Field:   "TARGETS_FILE",
			Message: fmt.Sprintf("failed to read targets file: %v", err),
		}
	}

	var targetsFile TargetsFile
	if err := yaml.Unmarshal(data, &targetsFile); err != nil {
		return &ConfigError{
			Field:   "TARGETS_FILE",
			Message: fmt.Sprintf("failed to parse targets file: %v", err),
		}
	}

	c.Targets = targetsFile.Targets
	return nil
}

// Validate checks if the configuration is valid.
func (c *Config) Validate() error {
	if c.MaxHops < 1 || c.MaxHops > 255 {
		return &ConfigError{
			Field:   "MAX_HOPS",
			Message: "MAX_HOPS must be between 1 and 255",
		}
	}

	if c.Retries < 1 {
		return &ConfigError{
			Field:   "RETRIES",
			Message: "RETRIES must be at least 1",
		}
	}

	if c.Concurrency < 1 {
		return &ConfigError{
			Field:   "MAX_CONCURRENCY",
			Message: "MAX_CONCURRENCY must be at least 1",
		}
	}

	if len(c.Targets) == 0 {
		return &ConfigError{
			Field:   "TARGETS_FILE",
			Message: "at least one target must be configured",
		}
	}

	// Validate each target
	for i, target := range c.Targets {
		if target.Host == "" {
			return &ConfigError{
				Field:   fmt.Sprintf("targets[%d].host", i),
				Message: "target host is required",
			}
		}

		protocol := target.GetProtocol()
		if protocol != "icmp" && protocol != "tcp" && protocol != "udp" {
			return &ConfigError{
				Field:   fmt.Sprintf("targets[%d].protocol", i),
				Message: fmt.Sprintf("invalid protocol %q, must be icmp, tcp, or udp", protocol),
			}
		}

		if (protocol == "tcp" || protocol == "udp") && target.Port == 0 {
			return &ConfigError{
				Field:   fmt.Sprintf("targets[%d].port", i),
				Message: fmt.Sprintf("port is required for %s protocol", protocol),
			}
		}

		if target.Port < 0 || target.Port > 65535 {
			return &ConfigError{
				Field:   fmt.Sprintf("targets[%d].port", i),
				Message: "port must be between 0 and 65535",
			}
		}
	}

	return nil
}

// GetEffectiveMaxHops returns the max hops for a target, clamped to [1, 255].
func (c *Config) GetEffectiveMaxHops(target *Target) uint8 {
	v := c.MaxHops
	if target.MaxHops > 0 {
		v = target.MaxHops
	}
	if v < 1 {
		return 1
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

// MultipathEnabled reports whether a target gets the multipath (ECMP) pass.
func (c *Config) MultipathEnabled(target *Target) bool {
	if target.Multipath != nil {
		return *target.Multipath
	}
	return c.Multipath
}

// GetEffectiveRetries returns the retries for a target, falling back to global.
func (c *Config) GetEffectiveRetries(target *Target) int {
	if target.Retries > 0 {
		return target.Retries
	}
	return c.Retries
}

// IsEnabled returns whether the target is enabled.
func (t *Target) IsEnabled() bool {
	if t.Enabled == nil {
		return true
	}
	return *t.Enabled
}

// GetName returns the display name for the target.
func (t *Target) GetName() string {
	if t.Name != "" {
		return t.Name
	}
	return t.Host
}

// GetProtocol returns the protocol, defaulting to "icmp".
func (t *Target) GetProtocol() string {
	if t.Protocol == "" {
		return "icmp"
	}
	return strings.ToLower(t.Protocol)
}

// ConfigError represents a configuration error.
type ConfigError struct {
	Field   string
	Message string
}

func (e *ConfigError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// Helper functions for environment variable parsing

func getEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) int {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	if i, err := strconv.Atoi(value); err == nil {
		return i
	}
	return defaultValue
}

func getEnvBool(key string, defaultValue bool) bool {
	value := strings.ToLower(os.Getenv(key))
	if value == "" {
		return defaultValue
	}
	return value == "true" || value == "1" || value == "yes"
}

func getEnvDuration(key string, defaultValue time.Duration) time.Duration {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	// Try parsing as a duration string first (e.g., "60s", "1m", "100ms")
	if d, err := time.ParseDuration(value); err == nil {
		return d
	}
	// Fall back to treating it as seconds for integer values
	if seconds, err := strconv.Atoi(value); err == nil {
		return time.Duration(seconds) * time.Second
	}
	return defaultValue
}
