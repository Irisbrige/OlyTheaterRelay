package httpapi

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinelumrelay/internal/auth"
	"kinelumrelay/internal/cache"
	"kinelumrelay/internal/canonical"
	"kinelumrelay/internal/danmu"
	"kinelumrelay/internal/imagecache"
	"kinelumrelay/internal/imdb"
	"kinelumrelay/internal/ratelimit"
	"kinelumrelay/internal/relay"
	"kinelumrelay/internal/upstream"
)

var (
	testSecret = []byte("{{SECRET_6m4n2c5x}}")
	nonceSeq   atomic.Int64
)

func nextNonce() string {
	n := nonceSeq.Add(1)
	return fmt.Sprintf("7f4c9a12-3b6e-4d8a-9c21-%012x", n)
}

type envOptions struct {
	apiLimit        int
	imgLimit        int
	maxURL          int
	upstreamTimeout time.Duration
	imdb            *imdb.Manager
}

type testEnv struct {
	handler  http.Handler
	now      *time.Time
	clientID string
}

func newEnv(t *testing.T, upstreamHandler http.HandlerFunc, opt envOptions) *testEnv {
	t.Helper()
	upSrv := httptest.NewServer(upstreamHandler)
	t.Cleanup(upSrv.Close)

	now := time.Unix(1798115000, 0)
	clock := func() time.Time { return now }

	store, err := cache.New(cache.Config{MemMaxBytes: 1 << 20, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	timeout := opt.upstreamTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	up := upstream.New(upSrv.URL, upSrv.URL+"/t/p", "test-token", timeout)
	relaySvc := relay.New(relay.Config{
		Cache:           store,
		Upstream:        up,
		Now:             clock,
		PersistEnabled:  true,
		UpstreamTimeout: timeout,
	})
	imgCache, err := imagecache.New(t.TempDir(), 1<<20, clock)
	if err != nil {
		t.Fatal(err)
	}
	authn := auth.New(auth.Config{
		Keys:           []auth.Key{{ID: "v1", Secret: testSecret}},
		MaxSkewSeconds: 60,
		Now:            clock,
	})
	apiLimit := opt.apiLimit
	if apiLimit == 0 {
		apiLimit = 1000
	}
	imgLimit := opt.imgLimit
	if imgLimit == 0 {
		imgLimit = 1000
	}
	srv := New(Config{
		MaxURLLength: opt.maxURL,
		Now:          clock,
		Auth:         authn,
		APILimiter:   ratelimit.New(apiLimit, 60, clock),
		IMGLimiter:   ratelimit.New(imgLimit, 60, clock),
		Relay:        relaySvc,
		ImageCache:   imgCache,
		Upstream:     up,
		IMDB:         opt.imdb,
	})
	return &testEnv{
		handler:  srv.Handler(),
		now:      &now,
		clientID: "2c1a9f00-1122-4333-8444-5566778899aa",
	}
}

func (e *testEnv) sign(r *http.Request, ts time.Time, nonce string) {
	if nonce == "" {
		nonce = nextNonce()
	}
	tsStr := strconv.FormatInt(ts.Unix(), 10)
	pairs, _ := canonical.ParseRawQuery(r.URL.RawQuery)
	sig := auth.Sign(testSecret, auth.CanonicalString(r.Method, r.URL.EscapedPath(), canonical.SignatureQuery(pairs), tsStr, nonce, e.clientID))
	r.Header.Set(auth.HeaderKeyID, "v1")
	r.Header.Set(auth.HeaderTimestamp, tsStr)
	r.Header.Set(auth.HeaderNonce, nonce)
	r.Header.Set(auth.HeaderClientID, e.clientID)
	r.Header.Set(auth.HeaderSignature, sig)
}

func (e *testEnv) get(target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	e.sign(r, *e.now, "")
	return e.do(r)
}

func (e *testEnv) do(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, r)
	return w
}

type errorEnvelope struct {
	Error struct {
		Code       string `json:"code"`
		Message    string `json:"message"`
		ServerTime int64  `json:"serverTime"`
	} `json:"error"`
}

func decodeError(t *testing.T, w *httptest.ResponseRecorder) errorEnvelope {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid error JSON %q: %v", w.Body.String(), err)
	}
	return env
}

func TestHealthPortalAndAssets(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) { t.Fatal("upstream must not be called") }, envOptions{})

	w := env.get("/health")
	if w.Code != 200 {
		t.Fatalf("health status = %d", w.Code)
	}
	var h map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h["status"] != "ok" || int64(h["ts"].(float64)) != env.now.Unix() {
		t.Fatalf("unexpected health body: %v", h)
	}
	if w.Header().Get("X-Kinelum-Server-Time") != strconv.FormatInt(env.now.Unix(), 10) {
		t.Fatalf("missing server time header: %v", w.Header())
	}
	if w.Header().Get("X-Kinelum-Request-Id") == "" || w.Header().Get("X-Kinelum-Cache") != relay.CacheBypass {
		t.Fatalf("missing diagnostic headers: %v", w.Header())
	}

	w = env.get("/")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "KinelumRelay") ||
		!strings.Contains(w.Body.String(), "This product uses the TMDB API") {
		t.Fatalf("portal response invalid: code=%d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("portal content type = %q", ct)
	}

	w = env.get("/assets/style.css")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("css asset failed: code=%d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	w = env.get("/assets/app.js")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("js asset failed: code=%d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	w = env.get("/assets/../server.go")
	if w.Code != 404 {
		t.Fatalf("unexpected asset should 404, got %d", w.Code)
	}
}

func TestMethodAndPathWhitelist(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) { t.Fatal("upstream must not be called") }, envOptions{maxURL: 64})

	r := httptest.NewRequest(http.MethodPost, "/v1/tmdb/configuration", nil)
	w := env.do(r)
	if w.Code != 405 || w.Header().Get("Allow") != "GET" {
		t.Fatalf("POST should 405, got %d allow=%q", w.Code, w.Header().Get("Allow"))
	}

	w = env.get("/v1/unknown")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("unknown path should 403, got %d %s", w.Code, w.Body.String())
	}

	w = env.get("/v1/tmdb/movie/abc")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("invalid id should 403, got %d %s", w.Code, w.Body.String())
	}

	w = env.get("/v1/img/original/abcdefghij1234.jpg")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("original size should 403, got %d %s", w.Code, w.Body.String())
	}
	w = env.get("/v1/img/w342/../abcdefghij1234.jpg")
	if w.Code != 403 {
		t.Fatalf("traversal image path should 403, got %d", w.Code)
	}

	w = env.get("/v1/tmdb/movie/693134?query=" + strings.Repeat("a", 80))
	if w.Code != 414 || decodeError(t, w).Error.Code != CodeURLTooLong {
		t.Fatalf("long URL should 414, got %d %s", w.Code, w.Body.String())
	}
}

func TestAuthErrors(t *testing.T) {
	var calls atomic.Int32
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"ok":true}`))
	}, envOptions{})

	// Missing auth headers.
	r := httptest.NewRequest(http.MethodGet, "/v1/tmdb/configuration", nil)
	w := env.do(r)
	if w.Code != 401 || decodeError(t, w).Error.Code != auth.CodeInvalidSignature {
		t.Fatalf("missing auth should 401, got %d %s", w.Code, w.Body.String())
	}

	// Expired timestamp returns serverTime.
	r = httptest.NewRequest(http.MethodGet, "/v1/tmdb/configuration", nil)
	env.sign(r, env.now.Add(-61*time.Second), "")
	w = env.do(r)
	e := decodeError(t, w)
	if w.Code != 401 || e.Error.Code != auth.CodeTimestampExpired || e.Error.ServerTime != env.now.Unix() {
		t.Fatalf("expired timestamp: %d %+v", w.Code, e)
	}
	if w.Header().Get("X-Kinelum-Server-Time") != strconv.FormatInt(env.now.Unix(), 10) {
		t.Fatal("missing X-Kinelum-Server-Time on auth error")
	}

	// Replay: same nonce twice.
	nonce := nextNonce()
	r = httptest.NewRequest(http.MethodGet, "/v1/tmdb/configuration", nil)
	env.sign(r, *env.now, nonce)
	w = env.do(r)
	if w.Code != 200 {
		t.Fatalf("first signed request failed: %d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest(http.MethodGet, "/v1/tmdb/configuration", nil)
	env.sign(r, *env.now, nonce)
	w = env.do(r)
	if w.Code != 401 || decodeError(t, w).Error.Code != auth.CodeNonceReplayed {
		t.Fatalf("replay should 401, got %d %s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d", calls.Load())
	}
}

func TestTMDBCacheHitAndLanguageBucketing(t *testing.T) {
	var calls atomic.Int32
	var gotPath, gotQuery, gotAuth string
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":693134,"title":"沙丘2"}`))
	}, envOptions{})

	w := env.get("/v1/tmdb/movie/693134?language=zh-Hans-CN&append_to_response=videos,credits&_=rand")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("first request: %d %s cache=%s", w.Code, w.Body.String(), w.Header().Get("X-Kinelum-Cache"))
	}
	if gotPath != "/movie/693134" || gotAuth != "Bearer test-token" {
		t.Fatalf("upstream path=%q auth=%q", gotPath, gotAuth)
	}
	if gotQuery != "append_to_response=credits%2Cvideos&language=zh-CN" {
		t.Fatalf("upstream canonical query = %q", gotQuery)
	}
	if !strings.Contains(w.Body.String(), "沙丘2") {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}

	// Different language variant, parameter order and random param -> same cache key.
	w = env.get("/v1/tmdb/movie/693134?language=zh-CN&append_to_response=credits,videos&_=other")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitMem {
		t.Fatalf("second request should hit cache: %d cache=%s", w.Code, w.Header().Get("X-Kinelum-Cache"))
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
}

func TestPersonDetailsAndCombinedCredits(t *testing.T) {
	var calls atomic.Int32
	var lastPath, lastQuery string
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/person/17419/combined_credits" {
			w.Write([]byte(`{"id":17419,"cast":[{"id":1396,"media_type":"tv"},{"id":49026,"media_type":"movie"}],"crew":[]}`))
			return
		}
		w.Write([]byte(`{"id":525,"combined_credits":{"cast":[{"id":1,"media_type":"movie"},{"id":2,"media_type":"tv"}],"crew":[]}}`))
	}, envOptions{})

	// Person detail with combined_credits.
	w := env.get("/v1/tmdb/person/17419?language=zh-CN&append_to_response=combined_credits")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("person 17419 failed: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	if lastPath != "/person/17419" || lastQuery != "append_to_response=combined_credits&language=zh-CN" {
		t.Fatalf("upstream got path=%q query=%q", lastPath, lastQuery)
	}

	// Person detail with credits,combined_credits -> normalized & cached across order variations.
	w = env.get("/v1/tmdb/person/525?language=zh-CN&append_to_response=credits,combined_credits")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("person 525 failed: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	if lastPath != "/person/525" || lastQuery != "append_to_response=combined_credits%2Ccredits&language=zh-CN" {
		t.Fatalf("upstream got path=%q query=%q", lastPath, lastQuery)
	}

	w = env.get("/v1/tmdb/person/525?append_to_response=combined_credits,credits,combined_credits&language=zh-Hans-CN")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitMem {
		t.Fatalf("person 525 second request should hit cache: %d cache=%s", w.Code, w.Header().Get("X-Kinelum-Cache"))
	}

	// Dedicated /person/{id}/combined_credits route.
	w = env.get("/v1/tmdb/person/17419/combined_credits?language=zh-CN")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("person combined_credits failed: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	if lastPath != "/person/17419/combined_credits" || lastQuery != "language=zh-CN" {
		t.Fatalf("upstream got path=%q query=%q", lastPath, lastQuery)
	}
	if !strings.Contains(w.Body.String(), `"media_type":"tv"`) || !strings.Contains(w.Body.String(), `"media_type":"movie"`) {
		t.Fatalf("unexpected combined_credits body: %s", w.Body.String())
	}

	w = env.get("/v1/tmdb/person/17419/combined_credits?language=zh-Hans")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitMem {
		t.Fatalf("person combined_credits second request should hit cache: %d cache=%s", w.Code, w.Header().Get("X-Kinelum-Cache"))
	}
	if calls.Load() != 3 {
		t.Fatalf("upstream calls = %d, want 3", calls.Load())
	}

	// Disallowed person sub-route still returns 403.
	w = env.get("/v1/tmdb/person/17419/unknown")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("disallowed person sub-route should 403, got %d %s", w.Code, w.Body.String())
	}
}

func TestTMDBErrorsAndNegativeCache(t *testing.T) {
	var status atomic.Int32
	var calls atomic.Int32
	status.Store(404)
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if st := status.Load(); st == 429 {
			w.Header().Set("Retry-After", "12")
		}
		w.WriteHeader(int(status.Load()))
		w.Write([]byte(`{"status_code":34}`))
	}, envOptions{})

	w := env.get("/v1/tmdb/movie/999")
	if w.Code != 404 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("404 miss: %d cache=%s", w.Code, w.Header().Get("X-Kinelum-Cache"))
	}
	if e := decodeError(t, w); e.Error.Code != CodeNotFound {
		t.Fatalf("expected ERR_NOT_FOUND, got %+v", e)
	}
	w = env.get("/v1/tmdb/movie/999")
	if w.Code != 404 || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitMem || calls.Load() != 1 {
		t.Fatalf("negative cache: %d cache=%s calls=%d", w.Code, w.Header().Get("X-Kinelum-Cache"), calls.Load())
	}

	// Upstream 429 -> 429 ERR_RATE_LIMITED + Retry-After.
	status.Store(429)
	w = env.get("/v1/tmdb/movie/1000")
	if w.Code != 429 || w.Header().Get("Retry-After") != "12" {
		t.Fatalf("429: code=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
	}
	if e := decodeError(t, w); e.Error.Code != CodeRateLimited {
		t.Fatalf("expected ERR_RATE_LIMITED, got %+v", e)
	}

	// Upstream 500 -> 502 ERR_UPSTREAM_UNAVAILABLE.
	status.Store(500)
	w = env.get("/v1/tmdb/movie/1001")
	if w.Code != 502 || decodeError(t, w).Error.Code != CodeUpstreamUnavailable {
		t.Fatalf("500: %d %s", w.Code, w.Body.String())
	}
}

func TestRateLimit(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	}, envOptions{apiLimit: 2})

	for i := 0; i < 2; i++ {
		w := env.get("/v1/tmdb/configuration")
		if w.Code != 200 {
			t.Fatalf("request %d should pass, got %d %s", i, w.Code, w.Body.String())
		}
	}
	w := env.get("/v1/tmdb/configuration")
	if w.Code != 429 || decodeError(t, w).Error.Code != CodeRateLimited {
		t.Fatalf("3rd request should be limited, got %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After header")
	}
}

func TestImageProxyCacheAndConditional(t *testing.T) {
	imgBytes := []byte("fake-image-payload-0123456789")
	var calls atomic.Int32
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/t/p/w342/abcdefghij1234.jpg" {
			w.WriteHeader(404)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(imgBytes)
	}, envOptions{})

	w := env.get("/v1/img/w342/abcdefghij1234.jpg")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("image miss: %d cache=%s", w.Code, w.Header().Get("X-Kinelum-Cache"))
	}
	if w.Body.String() != string(imgBytes) {
		t.Fatalf("image body mismatch: %q", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "public, max-age=2592000, immutable" {
		t.Fatalf("cache-control = %q", w.Header().Get("Cache-Control"))
	}
	if w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("content-type = %q", w.Header().Get("Content-Type"))
	}
	etag := w.Header().Get("ETag")

	// Second request hits the disk cache; images skip nonce replay checks.
	r := httptest.NewRequest(http.MethodGet, "/v1/img/w342/abcdefghij1234.jpg", nil)
	env.sign(r, *env.now, nextNonce())
	w = env.do(r)
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitDisk || calls.Load() != 1 {
		t.Fatalf("image hit: %d cache=%s calls=%d", w.Code, w.Header().Get("X-Kinelum-Cache"), calls.Load())
	}

	// Conditional request returns 304.
	r = httptest.NewRequest(http.MethodGet, "/v1/img/w342/abcdefghij1234.jpg", nil)
	r.Header.Set("If-None-Match", etag)
	env.sign(r, *env.now, nextNonce())
	w = env.do(r)
	if w.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", w.Code)
	}

	// Missing image on upstream -> 404 JSON.
	w = env.get("/v1/img/w342/zzzzzzzzzz1234.jpg")
	if w.Code != 404 || decodeError(t, w).Error.Code != CodeNotFound {
		t.Fatalf("image 404: %d %s", w.Code, w.Body.String())
	}
}

func newIMDBManager(t *testing.T) *imdb.Manager {
	t.Helper()
	p := filepath.Join(t.TempDir(), "title.ratings.tsv.gz")
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte("tconst\taverageRating\tnumVotes\ntt0111161\t9.3\t2900000\ntt0068646\t9.2\t2000000\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	m := imdb.New(imdb.Config{LocalFile: p, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if !m.LoadLocal() {
		t.Fatal("failed to load imdb dataset")
	}
	return m
}

func imdbIDs(n int) string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("tt%07d", i+1)
	}
	return strings.Join(ids, ",")
}

func TestIMDBRatingsSingleAndBatch(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must not be called")
	}, envOptions{imdb: newIMDBManager(t)})

	w := env.get("/v1/imdb/ratings/tt0111161")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitMem {
		t.Fatalf("single hit: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	var single struct {
		ID            string  `json:"id"`
		AverageRating float64 `json:"averageRating"`
		NumVotes      int64   `json:"numVotes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &single); err != nil {
		t.Fatal(err)
	}
	if single.ID != "tt0111161" || single.AverageRating != 9.3 || single.NumVotes != 2900000 {
		t.Fatalf("single body = %+v", single)
	}

	w = env.get("/v1/imdb/ratings/tt9999999")
	if w.Code != 404 || decodeError(t, w).Error.Code != CodeNotFound || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitMem {
		t.Fatalf("single miss: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}

	w = env.get("/v1/imdb/ratings?ids=tt0111161,tt0068646,tt9999999")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheHitMem {
		t.Fatalf("batch: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	var batch struct {
		Ratings map[string]struct {
			AverageRating float64 `json:"averageRating"`
			NumVotes      int64   `json:"numVotes"`
		} `json:"ratings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Ratings) != 2 {
		t.Fatalf("batch ratings = %+v", batch.Ratings)
	}
	if got := batch.Ratings["tt0068646"]; got.AverageRating != 9.2 || got.NumVotes != 2000000 {
		t.Fatalf("batch tt0068646 = %+v", got)
	}
	if _, ok := batch.Ratings["tt9999999"]; ok {
		t.Fatal("missing id must be omitted from batch response")
	}

	w = env.get("/v1/imdb/ratings?ids=tt9999999")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ratings":{}`) {
		t.Fatalf("all-missing batch: %d %s", w.Code, w.Body.String())
	}
}

func TestIMDBRatingsValidationAuthAndUnavailable(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must not be called")
	}, envOptions{imdb: newIMDBManager(t)})

	w := env.get("/v1/imdb/ratings/abc")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("bad tconst should 403: %d %s", w.Code, w.Body.String())
	}
	w = env.get("/v1/imdb/unknown")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("unknown imdb path should 403: %d %s", w.Code, w.Body.String())
	}
	for _, target := range []string{
		"/v1/imdb/ratings",
		"/v1/imdb/ratings?ids=",
		"/v1/imdb/ratings?ids=tt0111161,bad",
		"/v1/imdb/ratings?ids=" + imdbIDs(101),
	} {
		w = env.get(target)
		if w.Code != 400 || decodeError(t, w).Error.Code != CodeBadRequest {
			t.Fatalf("%q should 400: %d %s", target, w.Code, w.Body.String())
		}
	}
	w = env.get("/v1/imdb/ratings?ids=" + imdbIDs(100))
	if w.Code != 200 {
		t.Fatalf("100 ids should pass: %d %s", w.Code, w.Body.String())
	}

	r := httptest.NewRequest(http.MethodGet, "/v1/imdb/ratings/tt0111161", nil)
	w = env.do(r)
	if w.Code != 401 || decodeError(t, w).Error.Code != auth.CodeInvalidSignature {
		t.Fatalf("unsigned should 401: %d %s", w.Code, w.Body.String())
	}

	nonce := nextNonce()
	r = httptest.NewRequest(http.MethodGet, "/v1/imdb/ratings/tt0111161", nil)
	env.sign(r, *env.now, nonce)
	if w = env.do(r); w.Code != 200 {
		t.Fatalf("first signed request failed: %d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest(http.MethodGet, "/v1/imdb/ratings/tt0111161", nil)
	env.sign(r, *env.now, nonce)
	if w = env.do(r); w.Code != 401 || decodeError(t, w).Error.Code != auth.CodeNonceReplayed {
		t.Fatalf("replay should 401: %d %s", w.Code, w.Body.String())
	}

	unavailable := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must not be called")
	}, envOptions{})
	w = unavailable.get("/v1/imdb/ratings/tt0111161")
	if w.Code != 503 || decodeError(t, w).Error.Code != CodeIMDBUnavailable || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("unavailable: %d retry=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	w = unavailable.get("/v1/imdb/ratings?ids=tt0111161")
	if w.Code != 503 || decodeError(t, w).Error.Code != CodeIMDBUnavailable {
		t.Fatalf("batch unavailable: %d %s", w.Code, w.Body.String())
	}
}

func TestHealthIMDBStatus(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {}, envOptions{imdb: newIMDBManager(t)})
	w := env.get("/health")
	var h struct {
		IMDB struct {
			Ready     bool  `json:"ready"`
			Titles    int   `json:"titles"`
			UpdatedAt int64 `json:"updatedAt"`
		} `json:"imdb"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if !h.IMDB.Ready || h.IMDB.Titles != 2 || h.IMDB.UpdatedAt == 0 {
		t.Fatalf("health imdb = %+v", h.IMDB)
	}

	off := newEnv(t, func(w http.ResponseWriter, r *http.Request) {}, envOptions{})
	w = off.get("/health")
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h.IMDB.Ready || h.IMDB.Titles != 0 || h.IMDB.UpdatedAt != 0 {
		t.Fatalf("disabled health imdb = %+v", h.IMDB)
	}
}

type danmuEnvOptions struct {
	clientTimeout time.Duration
	relayTimeout  time.Duration
	upstreamName  string
}

func newDanmuEnv(t *testing.T, logOut io.Writer, handlers ...http.HandlerFunc) *testEnv {
	t.Helper()
	return newDanmuEnvWithOptions(t, logOut, danmuEnvOptions{}, handlers...)
}

func newDanmuEnvWithOptions(t *testing.T, logOut io.Writer, opt danmuEnvOptions, handlers ...http.HandlerFunc) *testEnv {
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
	clientTimeout := opt.clientTimeout
	if clientTimeout <= 0 {
		clientTimeout = 2 * time.Second
	}
	relayTimeout := opt.relayTimeout
	if relayTimeout <= 0 {
		relayTimeout = clientTimeout
	}
	upstreamName := opt.upstreamName
	if upstreamName == "" {
		upstreamName = "danmu_api"
	}
	client := danmu.New(danmu.Config{
		Upstreams: ups,
		Timeout:   clientTimeout,
		Cooldown:  30 * time.Second,
		Now:       clock,
		Logger:    logger,
	})
	danmuRelay := relay.New(relay.Config{
		Cache:           store,
		Upstream:        client,
		UpstreamName:    upstreamName,
		Now:             clock,
		PersistEnabled:  true,
		UpstreamTimeout: relayTimeout,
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

func TestDanmuTimeoutFailoverAndCooldown(t *testing.T) {
	var calls1, calls2 atomic.Int32
	env := newDanmuEnvWithOptions(t, nil, danmuEnvOptions{
		clientTimeout: 300 * time.Millisecond,
		relayTimeout:  900 * time.Millisecond,
	},
		func(w http.ResponseWriter, r *http.Request) {
			calls1.Add(1)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		},
		func(w http.ResponseWriter, r *http.Request) {
			calls2.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"errorCode":0,"success":true}`))
		},
	)

	w := env.get("/v1/danmu/api/v2/bangumi/6220814")
	if w.Code != 200 || w.Header().Get("X-Kinelum-Cache") != relay.CacheMiss {
		t.Fatalf("timeout failover request: %d cache=%s body=%s", w.Code, w.Header().Get("X-Kinelum-Cache"), w.Body.String())
	}
	if calls1.Load() != 1 || calls2.Load() != 1 {
		t.Fatalf("calls = %d/%d, want 1/1", calls1.Load(), calls2.Load())
	}

	// Primary timed out and is cooling: second request goes straight to backup.
	w = env.get("/v1/danmu/api/v2/bangumi/123")
	if w.Code != 200 || calls1.Load() != 1 || calls2.Load() != 2 {
		t.Fatalf("cooling request: code=%d calls=%d/%d", w.Code, calls1.Load(), calls2.Load())
	}
}

func TestDanmuNonceReplay(t *testing.T) {
	env := newDanmuEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"errorCode":0,"success":true}`))
	})

	nonce := nextNonce()
	r := httptest.NewRequest(http.MethodGet, "/v1/danmu/api/v2/bangumi/1", nil)
	env.sign(r, *env.now, nonce)
	if w := env.do(r); w.Code != 200 {
		t.Fatalf("first signed request failed: %d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest(http.MethodGet, "/v1/danmu/api/v2/bangumi/1", nil)
	env.sign(r, *env.now, nonce)
	w := env.do(r)
	if w.Code != 401 || decodeError(t, w).Error.Code != auth.CodeNonceReplayed {
		t.Fatalf("replay should 401: %d %s", w.Code, w.Body.String())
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

	// JSON media types (including +json with parameters) pass through unchanged.
	w = env.post("/v1/danmu/api/v2/match", "Application/Problem+JSON; charset=utf-8", []byte(`{}`))
	if w.Code != 200 || gotCT != "Application/Problem+JSON; charset=utf-8" {
		t.Fatalf("json suffix ct: code=%d ct=%q", w.Code, gotCT)
	}
	// Non-JSON content types fall back to application/json.
	w = env.post("/v1/danmu/api/v2/match", "text/plain", []byte(`{}`))
	if w.Code != 200 || gotCT != "application/json" {
		t.Fatalf("non-json ct should default: code=%d ct=%q", w.Code, gotCT)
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
	if strings.Contains(w.Body.String(), "TMDB") || !strings.Contains(w.Body.String(), "danmu_api") {
		t.Fatalf("502 message should name danmu_api, got: %s", w.Body.String())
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
