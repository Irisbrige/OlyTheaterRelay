// Package config loads KinelumRelay configuration from environment variables
// and optional dotenv-style files.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// DanmuUpstream is one configured danmu_api service address.
type DanmuUpstream struct {
	BaseURL string
	Token   string
}

// Config holds all runtime settings.
type Config struct {
	ListenAddr              string
	DataDir                 string
	Environment             string
	TMDBToken               string
	TMDBAPIBase             string
	TMDBImageBase           string
	SigningKeyIDCurrent     string
	SigningSecretCurrent    string
	SigningKeyIDPrevious    string
	SigningSecretPrevious   string
	ImgTokenSecret          string
	MaxTimestampSkewSeconds int64
	KVCacheEnabled          bool
	CacheMaxBytes           int64
	DiskJSONCacheMaxBytes   int64
	ImageCacheMaxBytes      int64
	RateLimitAPI            int
	RateLimitIMG            int
	RateLimitWindowSeconds  int64
	UpstreamTimeoutSeconds  int64
	MaxURLLength            int
	TrustProxy              bool
	IMDBRatingsEnabled      bool
	IMDBRatingsURL          string
	IMDBRatingsFile         string
	IMDBRatingsRefreshHours int64
	DanmuAPIUpstreams       []DanmuUpstream
	DanmuAPITimeoutSeconds  int64
}

// LookupFunc matches os.LookupEnv.
type LookupFunc func(string) (string, bool)

// Load reads configuration from the process environment.
func Load() (Config, error) {
	return FromLookup(os.LookupEnv)
}

// FromLookup builds a Config from an arbitrary environment lookup function.
func FromLookup(lookup LookupFunc) (Config, error) {
	get := func(key, def string) string {
		if v, ok := lookup(key); ok && v != "" {
			return v
		}
		return def
	}
	getInt := func(key string, def int64) (int64, error) {
		v, ok := lookup(key)
		if !ok || v == "" {
			return def, nil
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("%s must be a positive integer", key)
		}
		return n, nil
	}
	getBool := func(key string, def bool) (bool, error) {
		v, ok := lookup(key)
		if !ok || v == "" {
			return def, nil
		}
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return false, fmt.Errorf("%s must be a boolean", key)
		}
		return b, nil
	}

	cfg := Config{
		ListenAddr:            get("LISTEN_ADDR", ":8787"),
		DataDir:               get("DATA_DIR", "./data"),
		Environment:           get("ENVIRONMENT", "production"),
		TMDBToken:             get("TMDB_READ_ACCESS_TOKEN", ""),
		TMDBAPIBase:           strings.TrimRight(get("TMDB_API_BASE", "https://api.themoviedb.org/3"), "/"),
		TMDBImageBase:         strings.TrimRight(get("TMDB_IMAGE_BASE", "https://image.tmdb.org/t/p"), "/"),
		SigningKeyIDCurrent:   get("SIGNING_KEY_ID_CURRENT", "v1"),
		SigningSecretCurrent:  get("SIGNING_SECRET_CURRENT", ""),
		SigningKeyIDPrevious:  get("SIGNING_KEY_ID_PREVIOUS", ""),
		SigningSecretPrevious: get("SIGNING_SECRET_PREVIOUS", ""),
		ImgTokenSecret:        get("IMG_TOKEN_SECRET", ""),
		MaxURLLength:          2048,
		IMDBRatingsURL:        get("IMDB_RATINGS_URL", "https://datasets.imdbws.com/title.ratings.tsv.gz"),
		IMDBRatingsFile:       get("IMDB_RATINGS_FILE", ""),
	}
	danmuUpstreams, err := parseDanmuUpstreams(get("DANMU_API_UPSTREAMS", ""), get("DANMU_API_TOKEN", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.DanmuAPIUpstreams = danmuUpstreams
	if cfg.TMDBToken == "" {
		return Config{}, errors.New("TMDB_READ_ACCESS_TOKEN is required")
	}
	if cfg.SigningSecretCurrent == "" {
		return Config{}, errors.New("SIGNING_SECRET_CURRENT is required")
	}
	if cfg.SigningSecretPrevious != "" && cfg.SigningKeyIDPrevious == "" {
		cfg.SigningKeyIDPrevious = "v0"
	}
	if cfg.SigningSecretPrevious != "" && cfg.SigningKeyIDPrevious == cfg.SigningKeyIDCurrent {
		return Config{}, errors.New("SIGNING_KEY_ID_PREVIOUS must differ from SIGNING_KEY_ID_CURRENT")
	}

	if cfg.MaxTimestampSkewSeconds, err = getInt("MAX_TIMESTAMP_SKEW_SECONDS", 60); err != nil {
		return Config{}, err
	}
	if cfg.KVCacheEnabled, err = getBool("KV_CACHE_ENABLED", true); err != nil {
		return Config{}, err
	}
	if cfg.CacheMaxBytes, err = getInt("CACHE_MAX_BYTES", 256<<20); err != nil {
		return Config{}, err
	}
	if cfg.DiskJSONCacheMaxBytes, err = getInt("DISK_JSON_CACHE_MAX_BYTES", 512<<20); err != nil {
		return Config{}, err
	}
	if cfg.ImageCacheMaxBytes, err = getInt("IMAGE_CACHE_MAX_BYTES", 2<<30); err != nil {
		return Config{}, err
	}
	rlAPI, err := getInt("RATE_LIMIT_API", 120)
	if err != nil {
		return Config{}, err
	}
	rlIMG, err := getInt("RATE_LIMIT_IMG", 300)
	if err != nil {
		return Config{}, err
	}
	cfg.RateLimitAPI, cfg.RateLimitIMG = int(rlAPI), int(rlIMG)
	if cfg.RateLimitWindowSeconds, err = getInt("RATE_LIMIT_WINDOW_SECONDS", 60); err != nil {
		return Config{}, err
	}
	if cfg.UpstreamTimeoutSeconds, err = getInt("UPSTREAM_TIMEOUT_SECONDS", 10); err != nil {
		return Config{}, err
	}
	maxURL, err := getInt("MAX_URL_LENGTH", 2048)
	if err != nil {
		return Config{}, err
	}
	cfg.MaxURLLength = int(maxURL)
	if cfg.TrustProxy, err = getBool("TRUST_PROXY", false); err != nil {
		return Config{}, err
	}
	if cfg.IMDBRatingsEnabled, err = getBool("IMDB_RATINGS_ENABLED", true); err != nil {
		return Config{}, err
	}
	if cfg.IMDBRatingsRefreshHours, err = getInt("IMDB_RATINGS_REFRESH_HOURS", 24); err != nil {
		return Config{}, err
	}
	if cfg.DanmuAPITimeoutSeconds, err = getInt("DANMU_API_TIMEOUT_SECONDS", 30); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadEnvFile reads KEY=VALUE lines from path into the process environment.
// Existing environment variables are never overridden. Missing files are ignored.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		if _, exists := os.LookupEnv(key); !exists {
			os.Setenv(key, val)
		}
	}
	return sc.Err()
}

var danmuTokenRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// parseDanmuUpstreams parses the comma-separated DANMU_API_UPSTREAMS value.
// Each entry is "baseURL" or "baseURL|token"; entries without a token fall
// back to defaultToken. Order is preserved and duplicate base URLs keep the
// first occurrence.
func parseDanmuUpstreams(raw, defaultToken string) ([]DanmuUpstream, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	seen := make(map[string]struct{})
	var out []DanmuUpstream
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		base, token, hasToken := strings.Cut(item, "|")
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		u, err := url.Parse(base)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("DANMU_API_UPSTREAMS entry %q must be an http(s) base URL", base)
		}
		if hasToken {
			token = strings.TrimSpace(token)
		} else {
			token = ""
		}
		if token == "" {
			token = defaultToken
		}
		if token == "" {
			return nil, fmt.Errorf("DANMU_API_UPSTREAMS entry %q requires a token", base)
		}
		if !danmuTokenRe.MatchString(token) {
			return nil, fmt.Errorf("DANMU_API_UPSTREAMS token for %q is invalid", base)
		}
		if _, dup := seen[base]; dup {
			continue
		}
		seen[base] = struct{}{}
		out = append(out, DanmuUpstream{BaseURL: base, Token: token})
	}
	return out, nil
}
