# danmu_api 多上游中继实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 为 KinelumRelay 增加 `/v1/danmu/*` 中继，可配置多个 `danmu_api` 上游并按主备顺序故障切换，复用现有缓存、限流与 HMAC 签名体系。

**Architecture:** 新增 `internal/danmu` 上游客户端（token 注入、主备切换、冷却）；`internal/relay` 的 `Upstream` 抽象为 `Fetcher` 接口使 TMDB 与 danmu 共享缓存/SWR/单飞/Stale-If-Error 编排；`internal/canonical` 新增 `/v1/danmu/*` 白名单与规范化；`internal/httpapi` 接入 GET/POST 管线；`cmd/relay` 组装第二个 `relay.Service` 共享同一 `cache.Store`。

**Tech Stack:** Go 标准库（零第三方依赖），`go test ./...`，`httptest`。

**Spec:** `docs/superpowers/specs/2026-12-29-danmu-relay-design.md`

## Global Constraints

- 仅使用 Go 标准库，不引入任何外部模块（`go.mod` 无 `require`）。
- 请求管线顺序不变：公开路由 → 方法检查 → URL 超长 `414` → 白名单 `403` → 限流 `429` → 鉴权 `401` → 缓存/回源；仅 `/v1/danmu/*` 额外允许 `POST`。
- 签名规范串不变：`METHOD\nPATH\nSORTED_QUERY\nTIMESTAMP\nNONCE\nCLIENT_ID`；POST 请求体不参与签名。
- 日志严禁输出 `danmu_api` token、`TMDB_READ_ACCESS_TOKEN`、`SIGNING_SECRET_*`、`Authorization` 头。
- 缓存键与鉴权解耦，虚拟域名固定 `https://cache.kinelum.internal`。
- 诊断响应头：`X-Kinelum-Cache`（`HIT-MEM`/`HIT-DISK`/`STALE`/`MISS`/`BYPASS`）、`X-Kinelum-Server-Time`、`X-Kinelum-Request-Id`。
- 提交信息使用中文 Conventional Commits；提交前至少运行 `make check`。
- 测试与代码同包，时间通过注入 `Now func() time.Time` 控制。

---

### Task 1: 配置项 `DANMU_API_*`

**Files:**
- Modify: `internal/config/config.go`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `type DanmuUpstream struct { BaseURL string; Token string }`
  - `Config.DanmuAPIUpstreams []DanmuUpstream`
  - `Config.DanmuAPITimeoutSeconds int64`
  - `parseDanmuUpstreams(raw, defaultToken string) ([]DanmuUpstream, error)`（包内私有）

- [ ] **Step 1: 写失败测试**

在 `internal/config/config_test.go` 的 `TestFromLookupDefaultsAndRequired` 末尾追加：

```go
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
		"TMDB_READ_ACCESS_TOKEN":  "tok",
		"SIGNING_SECRET_CURRENT":  "sec",
		"DANMU_API_TOKEN":         "fallback-tok",
		"DANMU_API_TIMEOUT_SECONDS": "45",
		"DANMU_API_UPSTREAMS":     "https://danmu-a.vercel.app/, https://danmu-b.example.com|tokenB, https://danmu-a.vercel.app|dup",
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
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/config/ -run TestFromLookupDefaultsAndRequired -v`
Expected: 编译失败（`cfg.DanmuAPIUpstreams`、`cfg.DanmuAPITimeoutSeconds` 不存在）。

- [ ] **Step 3: 实现配置解析**

在 `internal/config/config.go` 增加 `net/url`、`regexp` 导入，并在 `Config` 结构体末尾添加字段与类型：

```go
// DanmuUpstream is one configured danmu_api service address.
type DanmuUpstream struct {
	BaseURL string
	Token   string
}
```

```go
	DanmuAPIUpstreams      []DanmuUpstream
	DanmuAPITimeoutSeconds int64
```

在 `FromLookup` 中 `cfg := Config{...}` 之后、`if cfg.TMDBToken == ""` 之前加入：

```go
	danmuUpstreams, err := parseDanmuUpstreams(get("DANMU_API_UPSTREAMS", ""), get("DANMU_API_TOKEN", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.DanmuAPIUpstreams = danmuUpstreams
```

在 `IMDB_RATINGS_REFRESH_HOURS` 解析之后加入：

```go
	if cfg.DanmuAPITimeoutSeconds, err = getInt("DANMU_API_TIMEOUT_SECONDS", 30); err != nil {
		return Config{}, err
	}
```

在文件末尾（`LoadEnvFile` 之后）添加：

```go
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
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/config/ -v`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/config/config.go internal/config/config_test.go
git commit -m "feat: 新增 danmu_api 上游配置解析"
```

---

### Task 2: 路由白名单与规范化 `internal/canonical`

**Files:**
- Modify: `internal/canonical/canonical.go`（`Category` 常量与 `PolicyFor`）
- Create: `internal/canonical/danmu.go`
- Test: `internal/canonical/danmu_test.go`

**Interfaces:**
- Consumes: `Pair`、`ParseRawQuery`、`PercentEncode`、`Policy`、`Category`
- Produces:
  - `CategoryDanmuSearch`、`CategoryDanmuDetail`、`CategoryDanmuComment`
  - `type DanmuRoute struct { UpstreamPath string; Category Category; Post bool; Allowed map[string]struct{}; RequiredAll []string; RequiredAny []string }`
  - `ResolveDanmu(path, method string) (DanmuRoute, bool)`
  - `type DanmuCanonical struct { UpstreamPath, Query, CacheKey string; Policy Policy; Post bool }`
  - `CanonicalizeDanmu(r DanmuRoute, requestPath, rawQuery string) (DanmuCanonical, error)`

- [ ] **Step 1: 写失败测试**

创建 `internal/canonical/danmu_test.go`：

```go
package canonical

import "testing"

func TestResolveDanmu(t *testing.T) {
	valid := []struct {
		path   string
		method string
		up     string
		cat    Category
		post   bool
	}{
		{"/v1/danmu/api/v2/search/anime", "GET", "/api/v2/search/anime", CategoryDanmuSearch, false},
		{"/v1/danmu/api/v2/search/episodes", "GET", "/api/v2/search/episodes", CategoryDanmuSearch, false},
		{"/v1/danmu/api/v2/bangumi/6220814", "GET", "/api/v2/bangumi/6220814", CategoryDanmuDetail, false},
		{"/v1/danmu/api/v2/comment/13002", "GET", "/api/v2/comment/13002", CategoryDanmuComment, false},
		{"/v1/danmu/api/v2/comment", "GET", "/api/v2/comment", CategoryDanmuComment, false},
		{"/v1/danmu/api/v2/fongmi/danmaku", "GET", "/api/v2/fongmi/danmaku", CategoryDanmuComment, false},
		{"/v1/danmu/api/v2/fongmi/danmaku", "POST", "/api/v2/fongmi/danmaku", CategoryDanmuComment, true},
		{"/v1/danmu/api/v2/match", "POST", "/api/v2/match", CategoryDanmuSearch, true},
		{"/v1/danmu/api/v2/segmentcomment", "POST", "/api/v2/segmentcomment", CategoryDanmuComment, true},
	}
	for _, tc := range valid {
		r, ok := ResolveDanmu(tc.path, tc.method)
		if !ok {
			t.Errorf("%s %s: expected valid", tc.method, tc.path)
			continue
		}
		if r.UpstreamPath != tc.up || r.Category != tc.cat || r.Post != tc.post {
			t.Errorf("%s %s => %+v", tc.method, tc.path, r)
		}
	}

	invalid := []struct{ path, method string }{
		{"/v1/danmu/", "GET"},
		{"/v1/danmu/api/v2/search/anime", "POST"},
		{"/v1/danmu/api/v2/match", "GET"},
		{"/v1/danmu/api/v2/bangumi/abc", "GET"},
		{"/v1/danmu/api/v2/bangumi/1234567890123", "GET"},
		{"/v1/danmu/api/v2/comment/abc", "GET"},
		{"/v1/danmu/api/v2/logs", "GET"},
		{"/v1/danmu/api/v2/favorite/list", "GET"},
		{"/v1/danmu/api/v2/local-danmu/list", "GET"},
		{"/v1/danmu/api/v2/bangumi/1/extra", "GET"},
		{"/v1/danmu//api/v2/search/anime", "GET"},
		{"/v2/danmu/api/v2/search/anime", "GET"},
	}
	for _, tc := range invalid {
		if _, ok := ResolveDanmu(tc.path, tc.method); ok {
			t.Errorf("%s %s: expected invalid", tc.method, tc.path)
		}
	}
}

func TestCanonicalizeDanmu(t *testing.T) {
	r, _ := ResolveDanmu("/v1/danmu/api/v2/search/anime", "GET")
	c, err := CanonicalizeDanmu(r, "/v1/danmu/api/v2/search/anime", "keyword=%20%E7%81%AB%E5%BD%B1%E5%BF%8D%E8%80%85%20&_=x&page=3")
	if err != nil {
		t.Fatal(err)
	}
	if c.Query != "keyword=%E7%81%AB%E5%BD%B1%E5%BF%8D%E8%80%85" {
		t.Fatalf("query = %q", c.Query)
	}
	if c.CacheKey != "https://cache.kinelum.internal/v1/danmu/api/v2/search/anime?keyword=%E7%81%AB%E5%BD%B1%E5%BF%8D%E8%80%85" {
		t.Fatalf("cache key = %q", c.CacheKey)
	}
	if c.Policy.Persist || c.Policy.FreshSeconds != 900 || c.Policy.StaleSeconds != 1500 {
		t.Fatalf("search policy = %+v", c.Policy)
	}

	// Reordered/duplicated params share one cache key; invalid format dropped.
	a, _ := CanonicalizeDanmu(r, "/v1/danmu/api/v2/search/anime", "keyword=%E7%81%AB%E5%BD%B1&page=9")
	b, _ := CanonicalizeDanmu(r, "/v1/danmu/api/v2/search/anime", "page=1&keyword=%E7%81%AB%E5%BD%B1&keyword=%E7%81%AB%E5%BD%B1")
	if a.CacheKey != b.CacheKey {
		t.Fatalf("cache keys differ:\n%q\n%q", a.CacheKey, b.CacheKey)
	}

	// Detail policy.
	dr, _ := ResolveDanmu("/v1/danmu/api/v2/bangumi/6220814", "GET")
	dc, err := CanonicalizeDanmu(dr, "/v1/danmu/api/v2/bangumi/6220814", "")
	if err != nil {
		t.Fatal(err)
	}
	if !dc.Policy.Persist || dc.Policy.FreshSeconds != 12*3600 || dc.Policy.StaleSeconds != 3*86400 {
		t.Fatalf("detail policy = %+v", dc.Policy)
	}

	// Comment policy and parameter normalization.
	cr, _ := ResolveDanmu("/v1/danmu/api/v2/comment/13002", "GET")
	cc, err := CanonicalizeDanmu(cr, "/v1/danmu/api/v2/comment/13002", "format=JSON&duration=TRUE&segmentflag=yes")
	if err != nil {
		t.Fatal(err)
	}
	if cc.Query != "duration=true&format=json" {
		t.Fatalf("comment query = %q", cc.Query)
	}
	if !cc.Policy.Persist || cc.Policy.FreshSeconds != 6*3600 || cc.Policy.StaleSeconds != 24*3600 {
		t.Fatalf("comment policy = %+v", cc.Policy)
	}

	// Required parameters.
	checks := []struct {
		path  string
		query string
	}{
		{"/v1/danmu/api/v2/search/anime", ""},
		{"/v1/danmu/api/v2/search/anime", "keyword=%20%20"},
		{"/v1/danmu/api/v2/search/episodes", ""},
		{"/v1/danmu/api/v2/comment", "format=json"},
	}
	for _, tc := range checks {
		rr, _ := ResolveDanmu(tc.path, "GET")
		if _, err := CanonicalizeDanmu(rr, tc.path, tc.query); err == nil {
			t.Errorf("%s?%s should fail", tc.path, tc.query)
		}
	}

	// search/episodes accepts either keyword or anime.
	er, _ := ResolveDanmu("/v1/danmu/api/v2/search/episodes", "GET")
	ec, err := CanonicalizeDanmu(er, "/v1/danmu/api/v2/search/episodes", "anime=%E7%81%AB%E5%BD%B1")
	if err != nil || ec.Query != "anime=%E7%81%AB%E5%BD%B1" {
		t.Fatalf("episodes: %q err=%v", ec.Query, err)
	}

	// comment?url= required.
	ur, _ := ResolveDanmu("/v1/danmu/api/v2/comment", "GET")
	uc, err := CanonicalizeDanmu(ur, "/v1/danmu/api/v2/comment", "url=https%3A%2F%2Fv.qq.com%2Fx%2Fcover%2Fabc.html&format=xml")
	if err != nil || uc.Query != "format=xml&url=https%3A%2F%2Fv.qq.com%2Fx%2Fcover%2Fabc.html" {
		t.Fatalf("comment url: %q err=%v", uc.Query, err)
	}

	// Invalid query escape.
	if _, err := CanonicalizeDanmu(r, "/v1/danmu/api/v2/search/anime", "keyword=%zz"); err == nil {
		t.Fatal("expected invalid escape error")
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/canonical/ -run TestResolveDanmu -v`
Expected: 编译失败（`ResolveDanmu`、`CategoryDanmuSearch` 未定义）。

- [ ] **Step 3: 实现**

修改 `internal/canonical/canonical.go` 的 `Category` 常量块，追加：

```go
	CategoryDanmuSearch
	CategoryDanmuDetail
	CategoryDanmuComment
```

在 `PolicyFor` 的 `switch r.Category` 中追加：

```go
	case CategoryDanmuSearch:
		return Policy{FreshSeconds: 15 * min, StaleSeconds: 25 * min, Persist: false}
	case CategoryDanmuDetail:
		return Policy{FreshSeconds: 12 * hour, StaleSeconds: 3 * day, Persist: true}
	case CategoryDanmuComment:
		return Policy{FreshSeconds: 6 * hour, StaleSeconds: day, Persist: true}
```

创建 `internal/canonical/danmu.go`：

```go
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
		Policy:       PolicyFor(r, 1),
		Post:         r.Post,
	}, nil
}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/canonical/ -v`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/canonical/canonical.go internal/canonical/danmu.go internal/canonical/danmu_test.go
git commit -m "feat: 新增 danmu_api 路由白名单与缓存规范化"
```

---

### Task 3: `internal/relay` 抽象 `Fetcher` 接口

**Files:**
- Modify: `internal/relay/relay.go`

**Interfaces:**
- Produces:
  - `type Fetcher interface { FetchJSON(ctx context.Context, path, query string) (*upstream.JSONResponse, error) }`
  - `relay.Config.Upstream` 类型由 `*upstream.Client` 改为 `Fetcher`
- Consumes: `upstream.Client.FetchJSON` 已有签名 `FetchJSON(ctx context.Context, path, query string) (*JSONResponse, error)`，天然实现该接口。

- [ ] **Step 1: 写失败测试（编译期断言）**

在 `internal/relay/relay_test.go` 追加：

```go
func TestUpstreamClientImplementsFetcher(t *testing.T) {
	var _ Fetcher = (*upstream.Client)(nil)
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/relay/ -run TestUpstreamClientImplementsFetcher -v`
Expected: 编译失败（`Fetcher` 未定义）。

- [ ] **Step 3: 实现接口**

在 `internal/relay/relay.go` 的 `ServiceError` 之后添加：

```go
// Fetcher fetches a JSON resource from an upstream. Both the TMDB client and
// the danmu_api multi-upstream client implement it.
type Fetcher interface {
	FetchJSON(ctx context.Context, path, query string) (*upstream.JSONResponse, error)
}
```

将 `Config.Upstream` 与 `Service.upstream` 的类型从 `*upstream.Client` 改为 `Fetcher`：

```go
type Config struct {
	Cache           *cache.Store
	Upstream        Fetcher
	Now             func() time.Time
	PersistEnabled  bool
	UpstreamTimeout time.Duration
}
```

```go
type Service struct {
	cache           *cache.Store
	upstream        Fetcher
	now             func() time.Time
	persistEnabled  bool
	upstreamTimeout time.Duration

	sf         sfGroup
	refreshMu  sync.Mutex
	refreshing map[string]struct{}
}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/relay/ ./internal/httpapi/ -v`
Expected: 全部 PASS（TMDB 行为不变）。

- [ ] **Step 5: 提交**

```bash
git add internal/relay/relay.go internal/relay/relay_test.go
git commit -m "refactor: 将 relay 上游依赖抽象为 Fetcher 接口"
```

---

### Task 4: 多上游客户端 `internal/danmu`

**Files:**
- Create: `internal/danmu/danmu.go`
- Test: `internal/danmu/danmu_test.go`

**Interfaces:**
- Consumes: `upstream.JSONResponse`、`upstream.IsTimeout`
- Produces:
  - `type Upstream struct { BaseURL, Token string }`
  - `type Config struct { Upstreams []Upstream; Timeout, Cooldown time.Duration; Now func() time.Time; Logger *slog.Logger }`
  - `type Kind int`；`KindOK`、`KindNotFound`、`KindRateLimited`、`KindUnavailable`
  - `type Response struct { Status int; Body []byte; ContentType string; RetryAfter int }`
  - `type Result struct { Kind Kind; Response *Response; TimedOut bool }`
  - `func New(cfg Config) *Client`
  - `func (c *Client) UpstreamCount() int`
  - `func (c *Client) Fetch(ctx context.Context, method, path, query string, body []byte, contentType string) Result`
  - `func (c *Client) FetchJSON(ctx context.Context, path, query string) (*upstream.JSONResponse, error)`（实现 `relay.Fetcher`）

- [ ] **Step 1: 写失败测试**

创建 `internal/danmu/danmu_test.go`：

```go
package danmu

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newClient(t *testing.T, now *time.Time, logOut io.Writer, ups ...Upstream) *Client {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if logOut != nil {
		logger = slog.New(slog.NewTextHandler(logOut, nil))
	}
	return New(Config{
		Upstreams: ups,
		Timeout:   300 * time.Millisecond,
		Cooldown:  30 * time.Second,
		Now:       func() time.Time { return *now },
		Logger:    logger,
	})
}

func TestFetchTokenInjectionAndQuery(t *testing.T) {
	var gotPath, gotQuery, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	now := time.Unix(10000, 0)
	c := newClient(t, &now, nil, Upstream{BaseURL: srv.URL, Token: "tokA"})

	res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/search/anime", "keyword=x", nil, "")
	if res.Kind != KindOK || res.Response.Status != 200 || string(res.Response.Body) != `{"ok":true}` {
		t.Fatalf("unexpected result: %+v", res)
	}
	if gotPath != "/tokA/api/v2/search/anime" || gotQuery != "keyword=x" {
		t.Fatalf("upstream path=%q query=%q", gotPath, gotQuery)
	}
	if !strings.Contains(gotAccept, "application/json") {
		t.Fatalf("accept = %q", gotAccept)
	}
}

func TestFailoverOnErrorAndStatus(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"500", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }},
		{"401", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }},
		{"403", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls1, calls2 atomic.Int32
			s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls1.Add(1)
				tc.handler(w, r)
			}))
			defer s1.Close()
			s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls2.Add(1)
				w.Write([]byte(`{"from":"second"}`))
			}))
			defer s2.Close()
			now := time.Unix(10000, 0)
			c := newClient(t, &now, nil,
				Upstream{BaseURL: s1.URL, Token: "t1"},
				Upstream{BaseURL: s2.URL, Token: "t2"},
			)
			res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/1", "", nil, "")
			if res.Kind != KindOK || string(res.Response.Body) != `{"from":"second"}` {
				t.Fatalf("result = %+v", res)
			}
			if calls1.Load() != 1 || calls2.Load() != 1 {
				t.Fatalf("calls = %d/%d", calls1.Load(), calls2.Load())
			}
		})
	}
}

func TestFailoverOnTimeout(t *testing.T) {
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
	}))
	defer s1.Close()
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	}))
	defer s2.Close()
	now := time.Unix(10000, 0)
	c := newClient(t, &now, nil,
		Upstream{BaseURL: s1.URL, Token: "t1"},
		Upstream{BaseURL: s2.URL, Token: "t2"},
	)
	res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/1", "", nil, "")
	if res.Kind != KindOK {
		t.Fatalf("expected failover success, got %+v", res)
	}
}

func TestCooldownSkipsFailedUpstream(t *testing.T) {
	var calls1, calls2 atomic.Int32
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls1.Add(1)
		w.WriteHeader(500)
	}))
	defer s1.Close()
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls2.Add(1)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer s2.Close()
	now := time.Unix(10000, 0)
	c := newClient(t, &now, nil,
		Upstream{BaseURL: s1.URL, Token: "t1"},
		Upstream{BaseURL: s2.URL, Token: "t2"},
	)
	if res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/1", "", nil, ""); res.Kind != KindOK {
		t.Fatalf("first: %+v", res)
	}
	if res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/2", "", nil, ""); res.Kind != KindOK {
		t.Fatalf("second: %+v", res)
	}
	if calls1.Load() != 1 || calls2.Load() != 2 {
		t.Fatalf("during cooldown calls = %d/%d, want 1/2", calls1.Load(), calls2.Load())
	}
	// After cooldown expires, the primary is tried again.
	now = now.Add(31 * time.Second)
	if res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/3", "", nil, ""); res.Kind != KindOK {
		t.Fatalf("after cooldown: %+v", res)
	}
	if calls1.Load() != 2 {
		t.Fatalf("primary calls after cooldown = %d, want 2", calls1.Load())
	}
}

func TestAllCoolingStillTriesAll(t *testing.T) {
	var calls1 atomic.Int32
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls1.Add(1)
		w.WriteHeader(500)
	}))
	defer s1.Close()
	now := time.Unix(10000, 0)
	c := newClient(t, &now, nil, Upstream{BaseURL: s1.URL, Token: "t1"})
	if res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/1", "", nil, ""); res.Kind != KindUnavailable {
		t.Fatalf("first: %+v", res)
	}
	if res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/2", "", nil, ""); res.Kind != KindUnavailable {
		t.Fatalf("second: %+v", res)
	}
	if calls1.Load() != 2 {
		t.Fatalf("all-cooling calls = %d, want 2", calls1.Load())
	}
}

func TestNotFoundRateLimitedAndAllTimeout(t *testing.T) {
	s404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	}))
	defer s404.Close()
	now := time.Unix(10000, 0)
	c := newClient(t, &now, nil, Upstream{BaseURL: s404.URL, Token: "t"})
	if res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/1", "", nil, ""); res.Kind != KindNotFound {
		t.Fatalf("404 result = %+v", res)
	}

	var calls2 atomic.Int32
	s429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls2.Add(1)
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(429)
	}))
	defer s429.Close()
	now = time.Unix(20000, 0)
	c = newClient(t, &now, nil, Upstream{BaseURL: s429.URL, Token: "t"})
	res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/1", "", nil, "")
	if res.Kind != KindRateLimited || res.Response.RetryAfter != 7 {
		t.Fatalf("429 result = %+v", res)
	}

	sSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
	}))
	defer sSlow.Close()
	now = time.Unix(30000, 0)
	c = newClient(t, &now, nil, Upstream{BaseURL: sSlow.URL, Token: "t"})
	res = c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/1", "", nil, "")
	if res.Kind != KindUnavailable || !res.TimedOut {
		t.Fatalf("timeout result = %+v", res)
	}
}

func TestFetchPOSTBodyAndNoTokenInLogs(t *testing.T) {
	var gotMethod, gotBody, gotCT string
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer s1.Close()
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotCT = r.Header.Get("Content-Type")
		w.Write([]byte(`{"isMatched":true}`))
	}))
	defer s2.Close()
	var logBuf bytes.Buffer
	now := time.Unix(10000, 0)
	c := newClient(t, &now, &logBuf,
		Upstream{BaseURL: s1.URL, Token: "super-secret-token"},
		Upstream{BaseURL: s2.URL, Token: "super-secret-token-2"},
	)
	res := c.Fetch(context.Background(), http.MethodPost, "/api/v2/match", "", []byte(`{"fileName":"x"}`), "application/json")
	if res.Kind != KindOK || string(res.Response.Body) != `{"isMatched":true}` {
		t.Fatalf("result = %+v", res)
	}
	if gotMethod != "POST" || gotBody != `{"fileName":"x"}` || gotCT != "application/json" {
		t.Fatalf("upstream got method=%q body=%q ct=%q", gotMethod, gotBody, gotCT)
	}
	if strings.Contains(logBuf.String(), "super-secret-token") {
		t.Fatalf("token leaked into logs: %s", logBuf.String())
	}
}

func TestFetchJSONMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	now := time.Unix(10000, 0)
	c := newClient(t, &now, nil, Upstream{BaseURL: srv.URL, Token: "t"})
	resp, err := c.FetchJSON(context.Background(), "/api/v2/bangumi/1", "")
	if err != nil || resp.Status != 200 || string(resp.Body) != `{"ok":true}` {
		t.Fatalf("FetchJSON: %+v err=%v", resp, err)
	}

	sSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
	}))
	defer sSlow.Close()
	now = time.Unix(20000, 0)
	c = newClient(t, &now, nil, Upstream{BaseURL: sSlow.URL, Token: "t"})
	if _, err := c.FetchJSON(context.Background(), "/api/v2/bangumi/1", ""); err == nil {
		t.Fatal("expected timeout error")
	} else if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("timeout error = %v", err)
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/danmu/ -v`
Expected: 编译失败（包不存在 / 符号未定义）。

- [ ] **Step 3: 实现 `internal/danmu/danmu.go`**

```go
// Package danmu relays requests to one or more danmu_api upstreams with
// ordered primary/backup failover, short failure cooldown and token injection.
package danmu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"kinelumrelay/internal/upstream"
)

const maxBodyBytes = 16 << 20

// Upstream is one configured danmu_api service.
type Upstream struct {
	BaseURL string
	Token   string
}

// Config configures a Client.
type Config struct {
	Upstreams []Upstream
	Timeout   time.Duration
	Cooldown  time.Duration
	Now       func() time.Time
	Logger    *slog.Logger
}

// Response is a completed upstream response.
type Response struct {
	Status      int
	Body        []byte
	ContentType string
	RetryAfter  int
}

// Kind classifies the outcome of Fetch.
type Kind int

const (
	KindOK Kind = iota
	KindNotFound
	KindRateLimited
	KindUnavailable
)

// Result is the outcome of Fetch.
type Result struct {
	Kind     Kind
	Response *Response
	TimedOut bool
}

// Client forwards requests across configured danmu_api upstreams.
type Client struct {
	upstreams []Upstream
	http      *http.Client
	timeout   time.Duration
	cooldown  time.Duration
	now       func() time.Time
	logger    *slog.Logger
	mu        sync.Mutex
	cooling   []int64
}

// New creates a Client.
func New(cfg Config) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cooldown := cfg.Cooldown
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 100
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	return &Client{
		upstreams: cfg.Upstreams,
		http: &http.Client{
			Timeout:   timeout,
			Transport: transport,
		},
		timeout:  timeout,
		cooldown: cooldown,
		now:      now,
		logger:   logger,
		cooling:  make([]int64, len(cfg.Upstreams)),
	}
}

// UpstreamCount returns the number of configured upstreams.
func (c *Client) UpstreamCount() int { return len(c.upstreams) }

func (c *Client) markFailed(i int) {
	c.mu.Lock()
	c.cooling[i] = c.now().Add(c.cooldown).UnixNano()
	c.mu.Unlock()
}

func (c *Client) markOK(i int) {
	c.mu.Lock()
	c.cooling[i] = 0
	c.mu.Unlock()
}

// order returns upstream indices to try. Upstreams in cooldown are skipped
// unless every upstream is cooling, in which case all are tried in order.
func (c *Client) order() []int {
	nowNano := c.now().UnixNano()
	c.mu.Lock()
	var ready, cooling []int
	for i := range c.upstreams {
		if c.cooling[i] <= nowNano {
			ready = append(ready, i)
		} else {
			cooling = append(cooling, i)
		}
	}
	c.mu.Unlock()
	if len(ready) == 0 {
		return cooling
	}
	return ready
}

// Fetch sends one request to the upstreams in order until one succeeds.
func (c *Client) Fetch(ctx context.Context, method, path, query string, body []byte, contentType string) Result {
	var (
		rateSeen    bool
		rateRetry   int
		allTimeouts = true
		tried       int
	)
	for _, idx := range c.order() {
		u := c.upstreams[idx]
		tried++
		target := u.BaseURL + "/" + url.PathEscape(u.Token) + path
		if query != "" {
			target += "?" + query
		}
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, rdr)
		if err != nil {
			c.markFailed(idx)
			allTimeouts = false
			c.logger.Warn("danmu upstream request build failed", "index", idx, "host", hostOf(u.BaseURL))
			continue
		}
		req.Header.Set("Accept", "application/json, application/xml, text/xml, */*")
		if body != nil {
			if contentType == "" {
				contentType = "application/json"
			}
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			c.markFailed(idx)
			timedOut := upstream.IsTimeout(err)
			if !timedOut {
				allTimeouts = false
			}
			reason := "network"
			if timedOut {
				reason = "timeout"
			}
			c.logger.Warn("danmu upstream failed", "index", idx, "host", hostOf(u.BaseURL), "reason", reason)
			continue
		}
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
		resp.Body.Close()
		if readErr != nil || len(respBody) > maxBodyBytes {
			c.markFailed(idx)
			allTimeouts = false
			c.logger.Warn("danmu upstream body error", "index", idx, "host", hostOf(u.BaseURL))
			continue
		}
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = "application/json; charset=utf-8"
		}
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			c.markOK(idx)
			return Result{
				Kind: KindOK,
				Response: &Response{
					Status:      resp.StatusCode,
					Body:        respBody,
					ContentType: ct,
				},
			}
		case resp.StatusCode == http.StatusNotFound:
			c.markOK(idx)
			return Result{Kind: KindNotFound, Response: &Response{Status: http.StatusNotFound}}
		case resp.StatusCode == http.StatusTooManyRequests:
			c.markFailed(idx)
			rateSeen = true
			if ra := parseRetryAfter(resp.Header.Get("Retry-After")); ra > 0 {
				rateRetry = ra
			}
			c.logger.Warn("danmu upstream rate limited", "index", idx, "host", hostOf(u.BaseURL))
			continue
		default:
			c.markFailed(idx)
			allTimeouts = false
			c.logger.Warn("danmu upstream bad status", "index", idx, "host", hostOf(u.BaseURL), "status", resp.StatusCode)
			continue
		}
	}
	if rateSeen {
		return Result{Kind: KindRateLimited, Response: &Response{Status: http.StatusTooManyRequests, RetryAfter: rateRetry}}
	}
	if tried == 0 {
		allTimeouts = false
	}
	return Result{Kind: KindUnavailable, TimedOut: allTimeouts}
}

// FetchJSON implements relay.Fetcher for GET requests routed through the JSON
// cache orchestration.
func (c *Client) FetchJSON(ctx context.Context, path, query string) (*upstream.JSONResponse, error) {
	res := c.Fetch(ctx, http.MethodGet, path, query, nil, "")
	switch res.Kind {
	case KindOK:
		return &upstream.JSONResponse{
			Status:      http.StatusOK,
			Body:        res.Response.Body,
			ContentType: res.Response.ContentType,
			RetryAfter:  res.Response.RetryAfter,
		}, nil
	case KindNotFound:
		return &upstream.JSONResponse{Status: http.StatusNotFound}, nil
	case KindRateLimited:
		return &upstream.JSONResponse{Status: http.StatusTooManyRequests, RetryAfter: res.Response.RetryAfter}, nil
	default:
		if res.TimedOut {
			return nil, fmt.Errorf("danmu upstream timeout: %w", context.DeadlineExceeded)
		}
		return nil, errors.New("danmu upstream unavailable")
	}
}

func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return u.Host
}

func parseRetryAfter(v string) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	return 0
}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/danmu/ -v`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/danmu/danmu.go internal/danmu/danmu_test.go
git commit -m "feat: 新增 danmu_api 多上游客户端与主备切换"
```

---

### Task 5: HTTP 管线接入 `/v1/danmu/*`

**Files:**
- Modify: `internal/httpapi/server.go`
- Test: `internal/httpapi/server_test.go`

**Interfaces:**
- Consumes:
  - `canonical.ResolveDanmu(path, method) (canonical.DanmuRoute, bool)`
  - `canonical.CanonicalizeDanmu(route, requestPath, rawQuery) (canonical.DanmuCanonical, error)`
  - `danmu.Client.Fetch(ctx, method, path, query, body, contentType) danmu.Result`
  - `danmu.Client.FetchJSON` / `UpstreamCount`；`*relay.Service`
- Produces:
  - `httpapi.Config.Danmu *danmu.Client`
  - `httpapi.Config.DanmuRelay *relay.Service`
  - 常量 `CodeDanmuUnavailable = "ERR_DANMU_UNAVAILABLE"`

- [ ] **Step 1: 写失败测试**

在 `internal/httpapi/server_test.go` 的 import 块加入 `"kinelumrelay/internal/danmu"`，并追加以下辅助函数与测试：

```go
func newDanmuEnv(t *testing.T, logOut io.Writer, handlers ...http.HandlerFunc) *testEnv {
	t.Helper()
	ups := make([]danmu.Upstream, 0, len(handlers))
	for _, h := range handlers {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		ups = append(ups, danmu.Upstream{BaseURL: srv.URL, Token: "dtok"})
	}
	now := time.Unix(1798115000, 0)
	clock := func() time.Time { return now }
	store, err := cache.New(cache.Config{MemMaxBytes: 4 << 20, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	if logOut == nil {
		logOut = io.Discard
	}
	logger := slog.New(slog.NewTextHandler(logOut, nil))
	timeout := 2 * time.Second
	client := danmu.New(danmu.Config{
		Upstreams: ups,
		Timeout:   timeout,
		Cooldown:  30 * time.Second,
		Now:       clock,
		Logger:    logger,
	})
	danmuRelay := relay.New(relay.Config{
		Cache:           store,
		Upstream:        client,
		Now:             clock,
		PersistEnabled:  true,
		UpstreamTimeout: timeout,
	})
	authn := auth.New(auth.Config{
		Keys:           []auth.Key{{ID: "v1", Secret: testSecret}},
		MaxSkewSeconds: 60,
		Now:            clock,
	})
	srv := New(Config{
		Now:        clock,
		Auth:       authn,
		APILimiter: ratelimit.New(1000, 60, clock),
		IMGLimiter: ratelimit.New(1000, 60, clock),
		Danmu:      client,
		DanmuRelay: danmuRelay,
		Logger:     logger,
	})
	return &testEnv{
		handler:  srv.Handler(),
		now:      &now,
		clientID: "2c1a9f00-1122-4333-8444-5566778899aa",
	}
}

func (e *testEnv) post(target, contentType string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	e.sign(r, *e.now, "")
	return e.do(r)
}

func TestDanmuSearchCacheAndUpstreamPath(t *testing.T) {
	var calls atomic.Int32
	var gotPath, gotQuery string
	env := newDanmuEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"errorCode":0,"success":true,"animes":[]}`))
	})

	w := env.get("/v1/danmu/api/v2/search/anime?keyword=%E7%81%AB%E5%BD%B1%E5%BF%8D%E8%80%85&_=x&page=2")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("first request: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	if gotPath != "/dtok/api/v2/search/anime" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	if gotQuery != "keyword=%E7%81%AB%E5%BD%B1%E5%BF%8D%E8%80%85" {
		t.Fatalf("upstream query = %q", gotQuery)
	}
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}

	w = env.get("/v1/danmu/api/v2/search/anime?keyword=%E7%81%AB%E5%BD%B1%E5%BF%8D%E8%80%85")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitMem || calls.Load() != 1 {
		t.Fatalf("second request: %d cache=%s calls=%d", w.Code, w.Header().Get("X-Kinelum-Cache"), calls.Load())
	}
}

func TestDanmuFailoverAndCooldown(t *testing.T) {
	var calls1, calls2 atomic.Int32
	env := newDanmuEnv(t, nil,
		func(w http.ResponseWriter, r *http.Request) {
			calls1.Add(1)
			w.WriteHeader(500)
		},
		func(w http.ResponseWriter, r *http.Request) {
			calls2.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"errorCode":0,"success":true}`))
		},
	)

	w := env.get("/v1/danmu/api/v2/bangumi/6220814")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("failover request: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	if calls1.Load() != 1 || calls2.Load() != 1 {
		t.Fatalf("calls = %d/%d, want 1/1", calls1.Load(), calls2.Load())
	}

	// Second request (different id) skips the cooling primary.
	w = env.get("/v1/danmu/api/v2/bangumi/123")
	if w.Code != 200 || calls1.Load() != 1 || calls2.Load() != 2 {
		t.Fatalf("cooling request: code=%d calls=%d/%d", w.Code, calls1.Load(), calls2.Load())
	}

	// After cooldown expires, primary is tried again.
	*env.now = env.now.Add(31 * time.Second)
	w = env.get("/v1/danmu/api/v2/bangumi/456")
	if w.Code != 200 || calls1.Load() != 2 {
		t.Fatalf("after cooldown: code=%d calls=%d/%d", w.Code, calls1.Load(), calls2.Load())
	}
}

func TestDanmuPOSTMatchAndBodyLimit(t *testing.T) {
	var gotMethod, gotPath, gotBody, gotCT string
	env := newDanmuEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotCT = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"errorCode":0,"success":true,"isMatched":true}`))
	})

	w := env.post("/v1/danmu/api/v2/match", "application/json", []byte(`{"fileName":"火影忍者 S01E01"}`))
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheBypass {
		t.Fatalf("match: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	if gotMethod != "POST" || gotPath != "/dtok/api/v2/match" || gotBody != `{"fileName":"火影忍者 S01E01"}` || gotCT != "application/json" {
		t.Fatalf("upstream got method=%q path=%q body=%q ct=%q", gotMethod, gotPath, gotBody, gotCT)
	}

	// Request body over 1 MiB -> 400.
	big := bytes.Repeat([]byte("a"), (1<<20)+1)
	w = env.post("/v1/danmu/api/v2/match", "application/json", big)
	if w.Code != 400 || decodeError(t, w).Error.Code != CodeBadRequest {
		t.Fatalf("oversized body: %d %s", w.Code, w.Body.String())
	}
}

func TestDanmuValidationAuthAndUnavailable(t *testing.T) {
	env := newDanmuEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must not be called")
	})

	for _, target := range []string{
		"/v1/danmu/api/v2/search/anime",
		"/v1/danmu/api/v2/search/episodes",
		"/v1/danmu/api/v2/comment?format=json",
	} {
		w := env.get(target)
		if w.Code != 400 || decodeError(t, w).Error.Code != CodeBadRequest {
			t.Fatalf("%q should 400: %d %s", target, w.Code, w.Body.String())
		}
	}

	w := env.get("/v1/danmu/api/v2/unknown")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("unknown path should 403: %d %s", w.Code, w.Body.String())
	}
	w = env.post("/v1/danmu/api/v2/search/anime", "application/json", []byte(`{}`))
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("POST to GET route should 403: %d %s", w.Code, w.Body.String())
	}
	w = env.get("/v1/danmu/api/v2/match")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("GET to POST route should 403: %d %s", w.Code, w.Body.String())
	}

	// POST to a non-danmu path remains 405.
	r := httptest.NewRequest(http.MethodPost, "/v1/tmdb/configuration", nil)
	w = env.do(r)
	if w.Code != 405 || w.Header().Get("Allow") != "GET" {
		t.Fatalf("POST tmdb should 405 Allow=GET: %d allow=%q", w.Code, w.Header().Get("Allow"))
	}

	// Unsigned request -> 401.
	r = httptest.NewRequest(http.MethodGet, "/v1/danmu/api/v2/bangumi/1", nil)
	w = env.do(r)
	if w.Code != 401 || decodeError(t, w).Error.Code != auth.CodeInvalidSignature {
		t.Fatalf("unsigned should 401: %d %s", w.Code, w.Body.String())
	}

	// No danmu configured -> 503 ERR_DANMU_UNAVAILABLE.
	off := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must not be called")
	}, envOptions{})
	w = off.get("/v1/danmu/api/v2/bangumi/1")
	if w.Code != 503 || decodeError(t, w).Error.Code != CodeDanmuUnavailable || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("disabled: %d retry=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}

	// Health reports danmu state.
	hw := env.get("/health")
	var h struct {
		Danmu struct {
			Enabled   bool `json:"enabled"`
			Upstreams int  `json:"upstreams"`
		} `json:"danmu"`
	}
	if err := json.Unmarshal(hw.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if !h.Danmu.Enabled || h.Danmu.Upstreams != 1 {
		t.Fatalf("health danmu = %+v", h.Danmu)
	}
	hw = off.get("/health")
	if err := json.Unmarshal(hw.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h.Danmu.Enabled || h.Danmu.Upstreams != 0 {
		t.Fatalf("disabled health danmu = %+v", h.Danmu)
	}
}

func TestDanmuUpstreamErrorsAndTokenLogSafety(t *testing.T) {
	var logBuf bytes.Buffer
	env := newDanmuEnv(t, &logBuf,
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
	)
	w := env.get("/v1/danmu/api/v2/bangumi/1")
	if w.Code != 502 || decodeError(t, w).Error.Code != CodeUpstreamUnavailable {
		t.Fatalf("all 500 should 502: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(logBuf.String(), "dtok") {
		t.Fatalf("token leaked into logs: %s", logBuf.String())
	}

	var rateEnv = newDanmuEnv(t, nil,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(429)
		},
	)
	w = rateEnv.get("/v1/danmu/api/v2/bangumi/2")
	if w.Code != 429 || decodeError(t, w).Error.Code != CodeRateLimited || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("429: %d retry=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}

	var notFoundEnv = newDanmuEnv(t, nil,
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) },
	)
	w = notFoundEnv.get("/v1/danmu/api/v2/bangumi/3")
	if w.Code != 404 || decodeError(t, w).Error.Code != CodeNotFound {
		t.Fatalf("404: %d %s", w.Code, w.Body.String())
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/httpapi/ -run TestDanmu -v`
Expected: 编译失败（`Config.Danmu`、`CodeDanmuUnavailable` 等未定义）。

- [ ] **Step 3: 实现 `internal/httpapi/server.go` 改动**

1. import 块加入 `"kinelumrelay/internal/danmu"`。
2. 错误码常量加入：

```go
	CodeDanmuUnavailable = "ERR_DANMU_UNAVAILABLE"
```

3. `Config` 加入：

```go
	Danmu        *danmu.Client
	DanmuRelay   *relay.Service
```

4. `/health` 响应在 `body["imdb"] = ...` 之后加入：

```go
			danmuEnabled := s.cfg.Danmu != nil
			danmuUpstreams := 0
			if danmuEnabled {
				danmuUpstreams = s.cfg.Danmu.UpstreamCount()
			}
			body["danmu"] = map[string]any{
				"enabled":   danmuEnabled,
				"upstreams": danmuUpstreams,
			}
```

5. `route` 中公开路由的 `s.methodNotAllowed(w)` 调用改为 `s.methodNotAllowed(w, false)`。

6. API 路径方法检查改为：

```go
	isDanmuPath := strings.HasPrefix(path, "/v1/danmu/")
	if r.Method != http.MethodGet && !(isDanmuPath && r.Method == http.MethodPost) {
		s.methodNotAllowed(w, isDanmuPath)
		return
	}
```

7. 白名单判定与解析改为：

```go
	isImage := strings.HasPrefix(path, "/v1/img/")
	isTMDB := strings.HasPrefix(path, "/v1/tmdb/")
	isIMDB := strings.HasPrefix(path, "/v1/imdb/")
	isDanmu := strings.HasPrefix(path, "/v1/danmu/")
	if !isImage && !isTMDB && !isIMDB && !isDanmu {
		s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
		return
	}

	var (
		route      canonical.Route
		imdbRoute  canonical.IMDBRoute
		danmuRoute canonical.DanmuRoute
		imgSize    string
		imgFile    string
	)
	if isImage {
		size, file, ok := parseImagePath(path)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Image path or size is not allowed", 0)
			return
		}
		imgSize, imgFile = size, file
	} else if isTMDB {
		var ok bool
		route, ok = canonical.ResolveTMDB(path)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
			return
		}
	} else if isIMDB {
		var ok bool
		imdbRoute, ok = canonical.ResolveIMDB(path)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
			return
		}
	} else {
		var ok bool
		danmuRoute, ok = canonical.ResolveDanmu(path, r.Method)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
			return
		}
	}
```

8. 管线末尾分发改为：

```go
	if isImage {
		s.serveImage(w, r, imgSize, imgFile)
		return
	}
	if isIMDB {
		s.serveIMDB(w, r, imdbRoute)
		return
	}
	if isDanmu {
		s.serveDanmu(w, r, danmuRoute)
		return
	}
	s.serveTMDB(w, r, route)
```

9. 新增常量与处理函数（放在 `serveIMDB` 之后）：

```go
const maxDanmuBody = 1 << 20

func (s *Server) serveDanmu(w http.ResponseWriter, r *http.Request, route canonical.DanmuRoute) {
	if s.cfg.Danmu == nil || s.cfg.DanmuRelay == nil {
		s.writeError(w, http.StatusServiceUnavailable, CodeDanmuUnavailable, "danmu_api relay is not configured", 60)
		return
	}
	dc, err := canonical.CanonicalizeDanmu(route, r.URL.Path, r.URL.RawQuery)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error(), 0)
		return
	}
	if route.Post {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDanmuBody))
		if err != nil {
			s.writeError(w, http.StatusBadRequest, CodeBadRequest, "Request body is too large or unreadable", 0)
			return
		}
		res := s.cfg.Danmu.Fetch(r.Context(), http.MethodPost, dc.UpstreamPath, dc.Query, body, r.Header.Get("Content-Type"))
		s.writeDanmuResult(w, res)
		return
	}
	res, serr := s.cfg.DanmuRelay.GetJSON(canonical.CanonicalRequest{
		UpstreamPath: dc.UpstreamPath,
		Query:        dc.Query,
		CacheKey:     dc.CacheKey,
		Policy:       dc.Policy,
	})
	if serr != nil {
		s.writeError(w, serr.Status, serr.Code, serr.Message, serr.RetryAfter)
		return
	}
	w.Header().Set("X-Kinelum-Cache", res.CacheStatus)
	if res.Entry.Status == http.StatusNotFound {
		s.writeError(w, http.StatusNotFound, CodeNotFound, "Resource not found on upstream", 0)
		return
	}
	ct := res.Entry.ContentType
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.Entry.Body)
}

func (s *Server) writeDanmuResult(w http.ResponseWriter, res danmu.Result) {
	switch res.Kind {
	case danmu.KindOK:
		w.Header().Set("X-Kinelum-Cache", relay.CacheBypass)
		w.Header().Set("Content-Type", res.Response.ContentType)
		w.WriteHeader(res.Response.Status)
		_, _ = w.Write(res.Response.Body)
	case danmu.KindNotFound:
		s.writeError(w, http.StatusNotFound, CodeNotFound, "Resource not found on upstream", 0)
	case danmu.KindRateLimited:
		s.writeError(w, http.StatusTooManyRequests, CodeRateLimited, "Upstream danmu_api rate limited", res.Response.RetryAfter)
	default:
		if res.TimedOut {
			s.writeError(w, http.StatusGatewayTimeout, CodeUpstreamUnavailable, "Upstream danmu_api timed out", 0)
		} else {
			s.writeError(w, http.StatusBadGateway, CodeUpstreamUnavailable, "Upstream danmu_api unavailable", 0)
		}
	}
}
```

10. `methodNotAllowed` 改为：

```go
func (s *Server) methodNotAllowed(w http.ResponseWriter, allowPost bool) {
	allow := "GET"
	if allowPost {
		allow = "GET, POST"
	}
	w.Header().Set("Allow", allow)
	s.writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "Method not allowed", 0)
}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/httpapi/ -v`
Expected: 全部 PASS（含既有 TMDB / IMDb / 图片测试）。

- [ ] **Step 5: 提交**

```bash
git add internal/httpapi/server.go internal/httpapi/server_test.go
git commit -m "feat: HTTP 管线接入 danmu_api 中继路由"
```

---

### Task 6: 主程序接线、文档与门户同步

**Files:**
- Modify: `cmd/relay/main.go`
- Modify: `.env.example`
- Modify: `README.md`
- Modify: `docs/CLIENT_INTEGRATION.md`
- Modify: `web/index.html`
- Modify: `AGENTS.md`

**Interfaces:**
- Consumes: `config.DanmuUpstream`、`danmu.New`、`danmu.Config`、`relay.Config{Upstream: Fetcher}`、`httpapi.Config{Danmu, DanmuRelay}`

- [ ] **Step 1: 修改 `cmd/relay/main.go`**

import 块加入 `"kinelumrelay/internal/danmu"`。在 `var imdbMgr *imdb.Manager` 块之前加入：

```go
	var danmuClient *danmu.Client
	var danmuRelay *relay.Service
	if len(cfg.DanmuAPIUpstreams) > 0 {
		ups := make([]danmu.Upstream, 0, len(cfg.DanmuAPIUpstreams))
		for _, u := range cfg.DanmuAPIUpstreams {
			ups = append(ups, danmu.Upstream{BaseURL: u.BaseURL, Token: u.Token})
		}
		danmuTimeout := time.Duration(cfg.DanmuAPITimeoutSeconds) * time.Second
		danmuClient = danmu.New(danmu.Config{
			Upstreams: ups,
			Timeout:   danmuTimeout,
			Logger:    logger,
		})
		danmuRelay = relay.New(relay.Config{
			Cache:           store,
			Upstream:        danmuClient,
			PersistEnabled:  cfg.KVCacheEnabled,
			UpstreamTimeout: danmuTimeout,
		})
	}
```

在 `httpapi.New(httpapi.Config{...})` 中加入：

```go
		Danmu:        danmuClient,
		DanmuRelay:   danmuRelay,
```

启动日志 `logger.Info("server starting", ...)` 增加：

```go
			"danmu_api_upstreams", len(cfg.DanmuAPIUpstreams),
```

- [ ] **Step 2: 更新 `.env.example`**

在 IMDb 配置段之后追加：

```dotenv
# ---- danmu_api 中继（/v1/danmu/*）----
# 逗号分隔的上游列表，按顺序主备切换；每项为 baseURL 或 baseURL|token。
# 条目未写 token 时回退到 DANMU_API_TOKEN；留空则关闭 danmu_api 中继（返回 503）。
# 示例：DANMU_API_UPSTREAMS=https://danmu-a.vercel.app|tokenA,https://danmu-b.example.com|tokenB
DANMU_API_UPSTREAMS=
DANMU_API_TOKEN=
DANMU_API_TIMEOUT_SECONDS=30
```

- [ ] **Step 3: 更新 `README.md`**

- 配置项表追加三行：

```markdown
| `DANMU_API_UPSTREAMS` | 空 | danmu_api 上游列表（逗号分隔，`baseURL` 或 `baseURL\|token`，按顺序主备切换）；留空关闭 |
| `DANMU_API_TOKEN` | 空 | 上游条目未携带 token 时的默认 danmu_api token |
| `DANMU_API_TIMEOUT_SECONDS` | `30` | 单次 danmu_api 上游请求超时（秒） |
```

- 接口概览追加：

```markdown
- danmu_api 中继：`/v1/danmu/api/v2/*`（GET：`search/anime`、`search/episodes`、`bangumi/{id}`、`comment/{id}`、`comment?url=`、`fongmi/danmaku`；POST：`match`、`segmentcomment`、`fongmi/danmaku`），路径原样透传到上游，多上游主备切换
```

- 代码结构追加 `internal/danmu/       danmu_api 多上游客户端、主备切换与 token 注入`。

- [ ] **Step 4: 更新 `docs/CLIENT_INTEGRATION.md`**

- 第 2.1 节请求头说明改为覆盖 `/v1/danmu/*`。
- 错误码表追加：

```markdown
| `503` | `ERR_DANMU_UNAVAILABLE` | 未配置 danmu_api 上游（功能关闭） | 按 `Retry-After` 退避；其余接口不受影响 |
```

- 新增章节（放在 IMDb 章节之后）：

```markdown
## 7. danmu_api 中继

所有 `/v1/danmu/*` 请求使用与 `/v1/tmdb/*` 相同的签名协议（时间窗 + HMAC-SHA256 + 一次性 Nonce）与限流。`danmu_api` 的 `TOKEN` 由中继在服务端按上游注入，客户端无需携带。

| 方法与路由 | 说明 |
| --- | --- |
| `GET /v1/danmu/api/v2/search/anime?keyword=...` | 关键词搜索动漫 |
| `GET /v1/danmu/api/v2/search/episodes?keyword=...`（或 `anime=...`） | 搜索剧集 |
| `GET /v1/danmu/api/v2/bangumi/{animeId}` | 动漫详情 |
| `GET /v1/danmu/api/v2/comment/{commentId}?format=json&duration=true` | 获取弹幕 |
| `GET /v1/danmu/api/v2/comment?url=...&format=json` | 通过视频 URL 获取弹幕 |
| `GET /v1/danmu/api/v2/fongmi/danmaku?name=...&episode=...` | FengMi 弹幕接口 |
| `POST /v1/danmu/api/v2/match` | 自动匹配（JSON 请求体） |
| `POST /v1/danmu/api/v2/segmentcomment?format=json` | 分片弹幕（JSON 请求体） |
| `POST /v1/danmu/api/v2/fongmi/danmaku` | FengMi 弹幕接口 POST 形式 |

- 路径剥离 `/v1/danmu` 前缀后原样透传到上游 `danmu_api`；未在白名单内的路径返回 `403 ERR_PATH_NOT_ALLOWED`。
- 签名规范串的 `HTTP_METHOD` 使用实际方法（`GET` 或 `POST`）；POST 请求体不参与签名，请求体上限 1 MiB。
- GET 响应经中继缓存（搜索 15 分钟、详情 12 小时、弹幕 6 小时），POST 不缓存（`X-Kinelum-Cache: BYPASS`）。
- 多上游按配置顺序主备切换；全部失败返回 `502`/`504 ERR_UPSTREAM_UNAVAILABLE`，上游限流返回 `429 ERR_RATE_LIMITED`。
```

- [ ] **Step 5: 更新 `web/index.html`**

- 第 93 行附近签名说明补充 `/v1/danmu/*`。
- 接口目录表格在 IMDb 行后追加：

```html
            <tr><td><code>GET /v1/danmu/api/v2/search/anime</code></td><td>danmu_api 上游</td><td>关键词搜索动漫</td></tr>
            <tr><td><code>GET /v1/danmu/api/v2/bangumi/{id}</code></td><td>danmu_api 上游</td><td>动漫详情</td></tr>
            <tr><td><code>GET /v1/danmu/api/v2/comment/{id}</code></td><td>danmu_api 上游</td><td>获取弹幕</td></tr>
            <tr><td><code>POST /v1/danmu/api/v2/match</code></td><td>danmu_api 上游</td><td>自动匹配（POST）</td></tr>
```

- 接口目录说明文字更新为“除 `/v1/danmu/*` 支持白名单内 `POST` 外，其余仅开放 `GET`”。
- 错误码表追加 `503 ERR_DANMU_UNAVAILABLE` 行。

- [ ] **Step 6: 更新 `AGENTS.md`**

- 代码结构加入 `internal/danmu/` 说明。
- 管线顺序说明补充“仅 `/v1/danmu/*` 额外允许 POST”。
- 修改指引新增 danmu 路由修改位置（`internal/canonical/danmu.go`、`internal/danmu/`、`internal/httpapi/server.go` 的 `serveDanmu`）。

- [ ] **Step 7: 全量检查与提交**

Run: `make check && make test-race`
Expected: 全部 PASS。

```bash
git add cmd/relay/main.go .env.example README.md docs/CLIENT_INTEGRATION.md web/index.html AGENTS.md
git commit -m "feat: 接线 danmu_api 中继并同步文档与门户"
```
