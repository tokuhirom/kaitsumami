package config

import "testing"

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("KT_AI_API_KEY", "k")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Transcribe.APIKey != "k" || cfg.LatestEpisodes != 3 || cfg.MaxEpisodeMinutes != 240 || cfg.SummaryLines != 30 {
		t.Errorf("cfg = %+v", cfg)
	}
	want := Prices{AudioKnown: true, ChatKnown: true, YenPerMinute: 0.5, YenPer10kInput: 0.15, YenPer10kOutput: 0.75}
	if cfg.Prices != want {
		t.Errorf("prices = %+v", cfg.Prices)
	}
}

func TestLoad_AnotherTranscriberNeverGetsTheChatKey(t *testing.T) {
	t.Setenv("KT_AI_API_KEY", "k")
	t.Setenv("KT_TRANSCRIBE_BASE_URL", "http://localhost:9000/v1")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Transcribe.APIKey != "" {
		t.Error("the chat key would be sent to another host")
	}
	if cfg.Prices.AudioKnown || cfg.Prices.YenPerMinute != 0 {
		t.Errorf("Sakura's price applied to another provider: %+v", cfg.Prices)
	}
}

func TestLoad_Rejects(t *testing.T) {
	for _, kv := range [][2]string{
		{"KT_CHUNK_MINUTES", "30"}, {"KT_LATEST_EPISODES", "x"}, {"KT_BASE_URL", "example.com"},
		{"KT_BACKUP_REMOTE_ENDPOINT", "https://s3.example.com"}, {"KT_PRICE_AUDIO_PER_MINUTE", "-1"}, {"KT_SCAN_INTERVAL", "1s"},
		{"KT_ADMIN_USER", "a:b"},
	} {
		t.Run(kv[0], func(t *testing.T) {
			t.Setenv(kv[0], kv[1])
			if _, err := Load(); err == nil {
				t.Errorf("%s=%s was accepted", kv[0], kv[1])
			}
		})
	}
}
