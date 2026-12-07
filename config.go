package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// settings are the operational values an operator may override through the environment.
type settings struct {
	configDir string
	apiBase   string
	oauthBase string
	userAgent string
	// oauthUserAgent goes to the token endpoint; Claude Code issues those calls through axios.
	oauthUserAgent string
	cacheTTL       time.Duration
	debug          bool
	// claudeCredentials and claudeConfig are the two files Claude Code keeps its own login in.
	claudeCredentials string
	claudeConfig      string
	// loginsDir holds the saved Claude Code logins that `switch` swaps between.
	loginsDir string
}

func loadSettings() (settings, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return settings{}, fmt.Errorf("resolve home dir: %w", err)
	}
	// Claude Code moves both files under CLAUDE_CONFIG_DIR when it is set, so this follows the same rule.
	claudeDir, claudeConfigDir := filepath.Join(home, ".claude"), home
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		claudeDir, claudeConfigDir = dir, dir
	}
	cfg := settings{
		claudeCredentials: filepath.Join(claudeDir, ".credentials.json"),
		claudeConfig:      filepath.Join(claudeConfigDir, ".claude.json"),
		loginsDir:         envOr("CLAUDE_USAGE_LOGINS_DIR", filepath.Join(home, ".claude-accounts")),
		configDir:         os.Getenv("CLAUDE_USAGE_CONFIG_DIR"),
		apiBase:           envOr("CLAUDE_USAGE_API_BASE", "https://api.anthropic.com"),
		oauthBase:         envOr("CLAUDE_USAGE_OAUTH_BASE", "https://platform.claude.com"),
		// The usage endpoint rate-limits by User-Agent and only Claude Code's own UA gets a usable budget.
		userAgent:      envOr("CLAUDE_USAGE_USER_AGENT", "claude-code/2.1.285"),
		oauthUserAgent: envOr("CLAUDE_USAGE_OAUTH_USER_AGENT", "axios/1.15.2"),
		debug:          os.Getenv("CLAUDE_USAGE_DEBUG") != "",
	}
	ttl, err := time.ParseDuration(envOr("CLAUDE_USAGE_CACHE_TTL", "60s"))
	if err != nil {
		return settings{}, fmt.Errorf("parse CLAUDE_USAGE_CACHE_TTL: %w", err)
	}
	cfg.cacheTTL = ttl
	if cfg.configDir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return settings{}, fmt.Errorf("resolve user config dir: %w", err)
		}
		cfg.configDir = filepath.Join(base, "claude-usage")
	}
	return cfg, nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
