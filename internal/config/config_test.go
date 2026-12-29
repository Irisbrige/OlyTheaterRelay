package config

import (
	"os"
	"path/filepath"
	"testing"
)

func lookupFrom(m map[string]string) LookupFunc {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestFromLookupDefaultsAndRequired(t *testing.T) {
	_, err := FromLookup(lookupFrom(map[string]string{}))
	if err == nil {
		t.Fatal("expected error when required secrets missing")
	}

	cfg, err := FromLookup(lookupFrom(map[string]string{
		"TMDB_READ_ACCESS_TOKEN": "tok",
		"SIGNING_SECRET_CURRENT": "sec",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8787" || cfg.DataDir != "./data" || cfg.SigningKeyIDCurrent != "v1" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.MaxTimestampSkewSeconds != 60 || cfg.RateLimitAPI != 120 || cfg.RateLimitIMG != 300 {
		t.Fatalf("unexpected numeric defaults: %+v", cfg)
	}
	if cfg.KVCacheEnabled != true || cfg.ImageCacheMaxBytes != 2<<30 {
		t.Fatalf("unexpected cache defaults: %+v", cfg)
	}
	if !cfg.IMDBRatingsEnabled || cfg.IMDBRatingsURL != "https://datasets.imdbws.com/title.ratings.tsv.gz" ||
		cfg.IMDBRatingsFile != "" || cfg.IMDBRatingsRefreshHours != 24 {
		t.Fatalf("unexpected imdb defaults: %+v", cfg)
	}

	cfg, err = FromLookup(lookupFrom(map[string]string{
		"TMDB_READ_ACCESS_TOKEN":     "tok",
		"SIGNING_SECRET_CURRENT":     "sec",
		"SIGNING_SECRET_PREVIOUS":    "old",
		"KV_CACHE_ENABLED":           "false",
		"TRUST_PROXY":                "true",
		"RATE_LIMIT_API":             "50",
		"IMDB_RATINGS_ENABLED":       "false",
		"IMDB_RATINGS_FILE":          "/tmp/ratings.tsv.gz",
		"IMDB_RATINGS_REFRESH_HOURS": "6",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SigningKeyIDPrevious != "v0" || cfg.KVCacheEnabled || !cfg.TrustProxy || cfg.RateLimitAPI != 50 {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}
	if cfg.IMDBRatingsEnabled || cfg.IMDBRatingsFile != "/tmp/ratings.tsv.gz" || cfg.IMDBRatingsRefreshHours != 6 {
		t.Fatalf("unexpected imdb overrides: %+v", cfg)
	}
	for _, bad := range []map[string]string{
		{"TMDB_READ_ACCESS_TOKEN": "tok", "SIGNING_SECRET_CURRENT": "sec", "IMDB_RATINGS_ENABLED": "maybe"},
		{"TMDB_READ_ACCESS_TOKEN": "tok", "SIGNING_SECRET_CURRENT": "sec", "IMDB_RATINGS_REFRESH_HOURS": "0"},
		{"TMDB_READ_ACCESS_TOKEN": "tok", "SIGNING_SECRET_CURRENT": "sec", "IMDB_RATINGS_REFRESH_HOURS": "abc"},
	} {
		if _, err := FromLookup(lookupFrom(bad)); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}

	if _, err := FromLookup(lookupFrom(map[string]string{
		"TMDB_READ_ACCESS_TOKEN":  "tok",
		"SIGNING_SECRET_CURRENT":  "sec",
		"SIGNING_SECRET_PREVIOUS": "old",
		"SIGNING_KEY_ID_PREVIOUS": "v1",
	})); err == nil {
		t.Fatal("expected error when previous key id equals current")
	}

	cfg, err = FromLookup(lookupFrom(map[string]string{
		"TMDB_READ_ACCESS_TOKEN": "tok",
		"SIGNING_SECRET_CURRENT": "sec",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.DanmuAPIUpstreams) != 0 || cfg.DanmuAPITimeoutSeconds != 30 {
		t.Fatalf("unexpected danmu defaults: %+v", cfg)
	}

	cfg, err = FromLookup(lookupFrom(map[string]string{
		"TMDB_READ_ACCESS_TOKEN":    "tok",
		"SIGNING_SECRET_CURRENT":    "sec",
		"DANMU_API_TOKEN":           "fallback-tok",
		"DANMU_API_TIMEOUT_SECONDS": "45",
		"DANMU_API_UPSTREAMS":       "https://danmu-a.vercel.app/, https://danmu-b.example.com|tokenB, https://danmu-a.vercel.app|dup",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DanmuAPITimeoutSeconds != 45 {
		t.Fatalf("danmu timeout = %d", cfg.DanmuAPITimeoutSeconds)
	}
	if len(cfg.DanmuAPIUpstreams) != 2 {
		t.Fatalf("danmu upstreams = %+v", cfg.DanmuAPIUpstreams)
	}
	if cfg.DanmuAPIUpstreams[0].BaseURL != "https://danmu-a.vercel.app" || cfg.DanmuAPIUpstreams[0].Token != "fallback-tok" {
		t.Fatalf("upstream[0] = %+v", cfg.DanmuAPIUpstreams[0])
	}
	if cfg.DanmuAPIUpstreams[1].BaseURL != "https://danmu-b.example.com" || cfg.DanmuAPIUpstreams[1].Token != "tokenB" {
		t.Fatalf("upstream[1] = %+v", cfg.DanmuAPIUpstreams[1])
	}

	for _, bad := range []map[string]string{
		{"TMDB_READ_ACCESS_TOKEN": "tok", "SIGNING_SECRET_CURRENT": "sec", "DANMU_API_UPSTREAMS": "ftp://x.example.com|tok"},
		{"TMDB_READ_ACCESS_TOKEN": "tok", "SIGNING_SECRET_CURRENT": "sec", "DANMU_API_UPSTREAMS": "https://x.example.com"},
		{"TMDB_READ_ACCESS_TOKEN": "tok", "SIGNING_SECRET_CURRENT": "sec", "DANMU_API_UPSTREAMS": "https://x.example.com|bad token"},
		{"TMDB_READ_ACCESS_TOKEN": "tok", "SIGNING_SECRET_CURRENT": "sec", "DANMU_API_UPSTREAMS": "https://x.example.com|tok", "DANMU_API_TIMEOUT_SECONDS": "0"},
		{"TMDB_READ_ACCESS_TOKEN": "tok", "SIGNING_SECRET_CURRENT": "sec", "DANMU_API_UPSTREAMS": "https://x.example.com|tok", "DANMU_API_TIMEOUT_SECONDS": "abc"},
	} {
		if _, err := FromLookup(lookupFrom(bad)); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}
}

func TestLoadEnvFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".env")
	content := "# comment\nexport FOO_TEST=\"bar baz\"\nQUOTED_TEST='single'\nPLAIN_TEST=plain\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAIN_TEST", "preexisting")
	if err := LoadEnvFile(p); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("FOO_TEST"); got != "bar baz" {
		t.Fatalf("FOO_TEST = %q", got)
	}
	if got := os.Getenv("QUOTED_TEST"); got != "single" {
		t.Fatalf("QUOTED_TEST = %q", got)
	}
	if got := os.Getenv("PLAIN_TEST"); got != "preexisting" {
		t.Fatalf("PLAIN_TEST must not be overridden, got %q", got)
	}
	if err := LoadEnvFile(filepath.Join(dir, "missing.env")); err != nil {
		t.Fatalf("missing file should be ignored: %v", err)
	}
}
