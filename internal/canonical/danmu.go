package canonical

import (
	"errors"
	"regexp"
	"sort"
	"strings"
)

var (
	danmuIDRe     = regexp.MustCompile(`^\d{1,12}$`)
	danmuFormatRe = regexp.MustCompile(`^[a-z0-9._-]{1,32}$`)
)

// DanmuRoute describes a validated /v1/danmu/* request.
type DanmuRoute struct {
	UpstreamPath string
	Category     Category
	Post         bool
	Allowed      map[string]struct{}
	RequiredAll  []string
	RequiredAny  []string
}

// DanmuCanonical is the normalized form of a danmu_api relay request.
type DanmuCanonical struct {
	UpstreamPath string
	Query        string
	CacheKey     string
	Policy       Policy
	Post         bool
}

func danmuAllowed(names ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		m[n] = struct{}{}
	}
	return m
}

// ResolveDanmu validates a decoded /v1/danmu/* request path and method
// against the whitelist. The path after /v1/danmu is forwarded to the
// upstream danmu_api unchanged.
func ResolveDanmu(path, method string) (DanmuRoute, bool) {
	const prefix = "/v1/danmu/"
	if !strings.HasPrefix(path, prefix) {
		return DanmuRoute{}, false
	}
	method = strings.ToUpper(method)
	if method != "GET" && method != "POST" {
		return DanmuRoute{}, false
	}
	up := strings.TrimPrefix(path, "/v1/danmu")
	if up == "" || strings.HasSuffix(up, "/") || strings.Contains(up, "//") {
		return DanmuRoute{}, false
	}

	switch up {
	case "/api/v2/search/anime":
		if method != "GET" {
			return DanmuRoute{}, false
		}
		return DanmuRoute{
			UpstreamPath: up,
			Category:     CategoryDanmuSearch,
			Allowed:      danmuAllowed("keyword"),
			RequiredAll:  []string{"keyword"},
		}, true
	case "/api/v2/search/episodes":
		if method != "GET" {
			return DanmuRoute{}, false
		}
		return DanmuRoute{
			UpstreamPath: up,
			Category:     CategoryDanmuSearch,
			Allowed:      danmuAllowed("keyword", "anime"),
			RequiredAny:  []string{"keyword", "anime"},
		}, true
	case "/api/v2/comment":
		if method != "GET" {
			return DanmuRoute{}, false
		}
		return DanmuRoute{
			UpstreamPath: up,
			Category:     CategoryDanmuComment,
			Allowed:      danmuAllowed("url", "format", "duration", "segmentflag"),
			RequiredAll:  []string{"url"},
		}, true
	case "/api/v2/match":
		if method != "POST" {
			return DanmuRoute{}, false
		}
		return DanmuRoute{UpstreamPath: up, Category: CategoryDanmuSearch, Post: true}, true
	case "/api/v2/segmentcomment":
		if method != "POST" {
			return DanmuRoute{}, false
		}
		return DanmuRoute{
			UpstreamPath: up,
			Category:     CategoryDanmuComment,
			Post:         true,
			Allowed:      danmuAllowed("format"),
		}, true
	case "/api/v2/fongmi/danmaku":
		if method != "GET" && method != "POST" {
			return DanmuRoute{}, false
		}
		return DanmuRoute{
			UpstreamPath: up,
			Category:     CategoryDanmuComment,
			Post:         method == "POST",
			Allowed:      danmuAllowed("name", "episode", "format"),
		}, true
	}

	if method == "GET" {
		if strings.HasPrefix(up, "/api/v2/bangumi/") {
			id := strings.TrimPrefix(up, "/api/v2/bangumi/")
			if danmuIDRe.MatchString(id) {
				return DanmuRoute{UpstreamPath: up, Category: CategoryDanmuDetail}, true
			}
			return DanmuRoute{}, false
		}
		if strings.HasPrefix(up, "/api/v2/comment/") {
			id := strings.TrimPrefix(up, "/api/v2/comment/")
			if danmuIDRe.MatchString(id) {
				return DanmuRoute{
					UpstreamPath: up,
					Category:     CategoryDanmuComment,
					Allowed:      danmuAllowed("format", "duration", "segmentflag"),
				}, true
			}
		}
	}
	return DanmuRoute{}, false
}

// CanonicalizeDanmu filters and normalizes query parameters for a danmu route
// and builds its cache key and cache policy.
func CanonicalizeDanmu(r DanmuRoute, requestPath, rawQuery string) (DanmuCanonical, error) {
	pairs, err := ParseRawQuery(rawQuery)
	if err != nil {
		return DanmuCanonical{}, err
	}
	vals := make(map[string]string, len(pairs))
	for _, p := range pairs {
		vals[p.Key] = p.Value
	}
	out := make(map[string]string, len(vals))
	for k, v := range vals {
		if _, ok := r.Allowed[k]; !ok {
			continue
		}
		switch k {
		case "keyword", "anime", "name", "episode", "url":
			if v = strings.TrimSpace(v); v != "" {
				out[k] = v
			}
		case "format":
			v = strings.ToLower(strings.TrimSpace(v))
			if danmuFormatRe.MatchString(v) {
				out[k] = v
			}
		case "duration", "segmentflag":
			v = strings.ToLower(strings.TrimSpace(v))
			if v == "true" || v == "false" {
				out[k] = v
			}
		}
	}
	for _, k := range r.RequiredAll {
		if out[k] == "" {
			return DanmuCanonical{}, errors.New(k + " is required")
		}
	}
	if len(r.RequiredAny) > 0 {
		found := false
		for _, k := range r.RequiredAny {
			if out[k] != "" {
				found = true
				break
			}
		}
		if !found {
			return DanmuCanonical{}, errors.New(strings.Join(r.RequiredAny, " or ") + " is required")
		}
	}

	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(PercentEncode(k))
		b.WriteByte('=')
		b.WriteString(PercentEncode(out[k]))
	}
	q := b.String()
	key := "https://cache.kinelum.internal" + requestPath
	if q != "" {
		key += "?" + q
	}
	return DanmuCanonical{
		UpstreamPath: r.UpstreamPath,
		Query:        q,
		CacheKey:     key,
		Policy:       PolicyFor(Route{Category: r.Category}, 1),
		Post:         r.Post,
	}, nil
}
