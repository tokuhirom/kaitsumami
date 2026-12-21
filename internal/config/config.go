// Package config loads kaitsumami's runtime configuration from environment
// variables, per the KT_* variables documented in README.md.
package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// SakuraAIBaseURL is the default OpenAI-compatible endpoint.
const SakuraAIBaseURL = "https://api.ai.sakura.ad.jp/v1"

// Config holds every KT_* environment variable kaitsumami understands.
type Config struct {
	Listen    string
	BaseURL   string // public origin used in feed links; "" derives it from each request
	DBPath    string
	WorkDir   string // where audio is downloaded and split; emptied after each episode
	UserAgent string
	// AdminUser and AdminPassword guard the pages that change anything (HTTP
	// Basic auth). Without a password those pages stay closed.
	AdminUser     string
	AdminPassword string
	// AllowPrivateNetworks disables the SSRF guard on feed/audio fetches.
	// Only meant for local testing.
	AllowPrivateNetworks bool

	ScanInterval time.Duration

	// Cost controls.
	LatestEpisodes    int // per show, how many of the newest episodes are processed automatically
	MaxEpisodeMinutes int // longer episodes wait for a manual go-ahead; <= 0 disables
	MonthlyBudgetYen  int // processing pauses until next month beyond this estimate; <= 0 disables
	MaxAudioMB        int

	ChunkMinutes int // audio is split into pieces this long per transcription request
	SummaryLines int
	SectionChars int

	Transcribe Transcribe
	Chat       Chat
	Prices     Prices
	Directory  Directory

	BackupDir         string
	BackupGenerations int
	BackupRemote      BackupRemote
}

// Transcribe points at an OpenAI-compatible /audio/transcriptions endpoint.
type Transcribe struct {
	BaseURL        string
	APIKey         string
	Model          string
	ResponseFormat string // e.g. verbose_json, for providers that return timestamps; "" sends nothing
}

// Chat points at an OpenAI-compatible /chat/completions endpoint.
type Chat struct {
	BaseURL         string
	APIKey          string
	Model           string
	ReasoningEffort string // "" sends nothing
}

// Prices are the unit prices used for the cost estimate.
type Prices struct {
	AudioKnown, ChatKnown bool // false: no default for this provider/model and none configured
	YenPerMinute          float64
	YenPer10kInput        float64
	YenPer10kOutput       float64
}

// Sakura AI Engine list prices, tax included, as published on
// https://ai.sakura.ad.jp/sakura-ai/ai-engine/ (read 2026-12-21).
var (
	sakuraAudioPrices = map[string]float64{"whisper-large-v3-turbo": 0.5}
	sakuraChatPrices  = map[string][2]float64{
		"gpt-oss-120b":              {0.15, 0.75},
		"llm-jp-3.1-8x13b-instruct": {0.15, 0.75},
	}
)

// Directory configures the podcast directory search.
type Directory struct {
	BaseURL string
	Country string
}

// BackupRemote mirrors feedla's FR_BACKUP_REMOTE_* settings.
type BackupRemote struct {
	Endpoint    string
	Region      string
	Bucket      string
	AccessKey   string
	SecretKey   string
	Prefix      string
	Generations int
}

// Load reads configuration from the environment, applying the defaults
// documented in README.md for anything unset.
func Load() (Config, error) {
	cfg := Config{
		Listen:    getEnv("KT_LISTEN", "127.0.0.1:8090"),
		BaseURL:   strings.TrimRight(getEnv("KT_BASE_URL", ""), "/"),
		DBPath:    getEnv("KT_DB_PATH", "kaitsumami.db"),
		WorkDir:   getEnv("KT_WORK_DIR", "work"),
		UserAgent: getEnv("KT_USER_AGENT", "kaitsumami/0.1"),
		AdminUser: getEnv("KT_ADMIN_USER", "admin"), AdminPassword: getEnv("KT_ADMIN_PASSWORD", ""),
		Directory: Directory{
			BaseURL: strings.TrimRight(getEnv("KT_DIRECTORY_BASE_URL", "https://itunes.apple.com"), "/"),
			Country: getEnv("KT_DIRECTORY_COUNTRY", "JP"),
		},
		BackupDir: getEnv("KT_BACKUP_DIR", ""),
		BackupRemote: BackupRemote{
			Endpoint:  getEnv("KT_BACKUP_REMOTE_ENDPOINT", ""),
			Region:    getEnv("KT_BACKUP_REMOTE_REGION", "jp-north-1"),
			Bucket:    getEnv("KT_BACKUP_REMOTE_BUCKET", ""),
			AccessKey: getEnv("KT_BACKUP_REMOTE_ACCESS_KEY", ""),
			SecretKey: getEnv("KT_BACKUP_REMOTE_SECRET_KEY", ""),
			Prefix:    getEnv("KT_BACKUP_REMOTE_PREFIX", "kaitsumami/"),
		},
	}

	cfg.Chat = Chat{
		BaseURL:         strings.TrimRight(getEnv("KT_AI_BASE_URL", SakuraAIBaseURL), "/"),
		APIKey:          getEnv("KT_AI_API_KEY", ""),
		Model:           getEnv("KT_CHAT_MODEL", "gpt-oss-120b"),
		ReasoningEffort: getEnv("KT_CHAT_REASONING_EFFORT", "low"),
	}
	if cfg.Chat.ReasoningEffort == "off" {
		cfg.Chat.ReasoningEffort = ""
	}
	cfg.Transcribe = Transcribe{
		BaseURL:        strings.TrimRight(getEnv("KT_TRANSCRIBE_BASE_URL", cfg.Chat.BaseURL), "/"),
		APIKey:         getEnv("KT_TRANSCRIBE_API_KEY", ""),
		Model:          getEnv("KT_TRANSCRIBE_MODEL", "whisper-large-v3-turbo"),
		ResponseFormat: getEnv("KT_TRANSCRIBE_RESPONSE_FORMAT", ""),
	}
	// The chat key is only reused for the same endpoint, so pointing
	// transcription at another host never hands that host the Sakura key.
	if cfg.Transcribe.APIKey == "" && cfg.Transcribe.BaseURL == cfg.Chat.BaseURL {
		cfg.Transcribe.APIKey = cfg.Chat.APIKey
	}

	var err error
	if cfg.Prices, err = loadPrices(cfg.Transcribe, cfg.Chat); err != nil {
		return Config{}, err
	}

	for _, v := range []struct {
		key string
		dst *int
		def int
	}{
		{"KT_LATEST_EPISODES", &cfg.LatestEpisodes, 3},
		{"KT_MAX_EPISODE_MINUTES", &cfg.MaxEpisodeMinutes, 180},
		{"KT_MONTHLY_BUDGET_YEN", &cfg.MonthlyBudgetYen, 1500},
		{"KT_MAX_AUDIO_MB", &cfg.MaxAudioMB, 500},
		{"KT_CHUNK_MINUTES", &cfg.ChunkMinutes, 25},
		{"KT_SUMMARY_LINES", &cfg.SummaryLines, 30},
		{"KT_SECTION_CHARS", &cfg.SectionChars, 8000},
		{"KT_BACKUP_GENERATIONS", &cfg.BackupGenerations, 7},
		{"KT_BACKUP_REMOTE_GENERATIONS", &cfg.BackupRemote.Generations, 5},
	} {
		n, err := getEnvInt(v.key, v.def)
		if err != nil {
			return Config{}, err
		}
		*v.dst = n
	}
	if cfg.ScanInterval, err = getEnvDuration("KT_SCAN_INTERVAL", time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.AllowPrivateNetworks, err = getEnvBool("KT_ALLOW_PRIVATE_NETWORKS", false); err != nil {
		return Config{}, err
	}

	// Sakura AI Engine accepts up to 30 minutes per file; stay under it.
	if cfg.ChunkMinutes < 1 || cfg.ChunkMinutes > 29 {
		return Config{}, fmt.Errorf("config: KT_CHUNK_MINUTES: %d is out of range (1-29)", cfg.ChunkMinutes)
	}
	if cfg.LatestEpisodes < 0 || cfg.MaxAudioMB < 1 || cfg.SummaryLines < 1 || cfg.SectionChars < 500 {
		return Config{}, fmt.Errorf("config: KT_LATEST_EPISODES >= 0, KT_MAX_AUDIO_MB >= 1, KT_SUMMARY_LINES >= 1 and KT_SECTION_CHARS >= 500 are required")
	}
	if strings.Contains(cfg.AdminUser, ":") {
		return Config{}, fmt.Errorf("config: KT_ADMIN_USER must not contain a colon (HTTP Basic auth can't carry it)")
	}
	if cfg.ScanInterval < time.Minute {
		return Config{}, fmt.Errorf("config: KT_SCAN_INTERVAL must be at least 1m")
	}
	if cfg.BaseURL != "" {
		u, err := url.Parse(cfg.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("config: KT_BASE_URL: want an http(s) origin such as https://kaitsumami.example.com")
		}
	}
	if cfg.BackupRemote.Endpoint != "" {
		if cfg.BackupDir == "" {
			return Config{}, fmt.Errorf("config: KT_BACKUP_REMOTE_ENDPOINT requires KT_BACKUP_DIR to also be set (it uploads the daily local backup)")
		}
		if cfg.BackupRemote.Bucket == "" || cfg.BackupRemote.AccessKey == "" || cfg.BackupRemote.SecretKey == "" {
			return Config{}, fmt.Errorf("config: KT_BACKUP_REMOTE_ENDPOINT requires KT_BACKUP_REMOTE_BUCKET, KT_BACKUP_REMOTE_ACCESS_KEY, and KT_BACKUP_REMOTE_SECRET_KEY to also be set")
		}
	}
	return cfg, nil
}

// loadPrices starts from Sakura's list prices when that is the endpoint in
// use, and lets KT_PRICE_* override them.
func loadPrices(tr Transcribe, ch Chat) (Prices, error) {
	var p Prices
	if tr.BaseURL == SakuraAIBaseURL {
		p.YenPerMinute, p.AudioKnown = sakuraAudioPrices[tr.Model]
	}
	if ch.BaseURL == SakuraAIBaseURL {
		v, ok := sakuraChatPrices[ch.Model]
		p.YenPer10kInput, p.YenPer10kOutput, p.ChatKnown = v[0], v[1], ok
	}
	for _, v := range []struct {
		key   string
		dst   *float64
		known *bool
	}{
		{"KT_PRICE_AUDIO_PER_MINUTE", &p.YenPerMinute, &p.AudioKnown},
		{"KT_PRICE_CHAT_INPUT_PER_10K", &p.YenPer10kInput, &p.ChatKnown},
		{"KT_PRICE_CHAT_OUTPUT_PER_10K", &p.YenPer10kOutput, &p.ChatKnown},
	} {
		s := getEnv(v.key, "")
		if s == "" {
			continue
		}
		n, err := strconv.ParseFloat(s, 64)
		if err != nil || !(n >= 0 && n < 1e6) {
			return Prices{}, fmt.Errorf("config: %s: invalid price %q", v.key, s)
		}
		*v.dst, *v.known = n, true
	}
	return p, nil
}

func getEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) (int, error) {
	v := getEnv(key, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("config: %s: invalid int %q: %w", key, v, err)
	}
	return n, nil
}

func getEnvBool(key string, def bool) (bool, error) {
	v := getEnv(key, "")
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("config: %s: invalid bool %q: %w", key, v, err)
	}
	return b, nil
}

func getEnvDuration(key string, def time.Duration) (time.Duration, error) {
	v := getEnv(key, "")
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("config: %s: invalid duration %q: %w", key, v, err)
	}
	return d, nil
}
