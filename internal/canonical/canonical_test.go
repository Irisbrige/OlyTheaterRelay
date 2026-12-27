package canonical

import (
	"fmt"
	"strings"
	"testing"
)

func TestResolveTMDB(t *testing.T) {
	valid := []struct {
		path string
		up   string
		cat  Category
	}{
		{"/v1/tmdb/configuration", "/configuration", CategoryConfig},
		{"/v1/tmdb/genre/movie/list", "/genre/movie/list", CategoryConfig},
		{"/v1/tmdb/genre/tv/list", "/genre/tv/list", CategoryConfig},
		{"/v1/tmdb/trending/all/day", "/trending/all/day", CategoryTrending},
		{"/v1/tmdb/trending/tv/week", "/trending/tv/week", CategoryTrending},
		{"/v1/tmdb/movie/popular", "/movie/popular", CategoryList},
		{"/v1/tmdb/movie/top_rated", "/movie/top_rated", CategoryList},
		{"/v1/tmdb/movie/now_playing", "/movie/now_playing", CategoryList},
		{"/v1/tmdb/movie/upcoming", "/movie/upcoming", CategoryList},
		{"/v1/tmdb/tv/on_the_air", "/tv/on_the_air", CategoryList},
		{"/v1/tmdb/tv/airing_today", "/tv/airing_today", CategoryList},
		{"/v1/tmdb/discover/movie", "/discover/movie", CategoryDiscover},
		{"/v1/tmdb/discover/tv", "/discover/tv", CategoryDiscover},
		{"/v1/tmdb/movie/693134", "/movie/693134", CategoryDetail},
		{"/v1/tmdb/tv/123", "/tv/123", CategoryDetail},
		{"/v1/tmdb/tv/123/season/2", "/tv/123/season/2", CategorySeason},
		{"/v1/tmdb/collection/10", "/collection/10", CategoryDetail},
		{"/v1/tmdb/person/42", "/person/42", CategoryDetail},
		{"/v1/tmdb/person/42/combined_credits", "/person/42/combined_credits", CategoryDetail},
		{"/v1/tmdb/search/multi", "/search/multi", CategorySearch},
		{"/v1/tmdb/search/collection", "/search/collection", CategorySearch},
		{"/v1/tmdb/find/tt0133093", "/find/tt0133093", CategorySearch},
		{"/v1/tmdb/find/603", "/find/603", CategorySearch},
	}
	for _, tc := range valid {
		r, ok := ResolveTMDB(tc.path)
		if !ok {
			t.Errorf("expected %q valid", tc.path)
			continue
		}
		if r.UpstreamPath != tc.up || r.Category != tc.cat {
			t.Errorf("%q => %q/%d, want %q/%d", tc.path, r.UpstreamPath, r.Category, tc.up, tc.cat)
		}
	}

	invalid := []string{
		"/v1/tmdb/",
		"/v1/tmdb/configuration/",
		"/v1/tmdb/configuration/extra",
		"/v1/tmdb/movie/abc",
		"/v1/tmdb/movie/1234567890",
		"/v1/tmdb/movie/123/extra",
		"/v1/tmdb/tv/123/season/x",
		"/v1/tmdb/tv/123/season/1/extra",
		"/v1/tmdb/person/abc/combined_credits",
		"/v1/tmdb/person/1234567890/combined_credits",
		"/v1/tmdb/person/42/movie_credits",
		"/v1/tmdb/person/42/combined_credits/extra",
		"/v1/tmdb/search/foo",
		"/v1/tmdb/find/bad",
		"/v1/tmdb/genre/person/list",
		"/v1/tmdb/trending/all/month",
		"/v1/tmdb//movie/1",
		"/v2/tmdb/movie/1",
	}
	for _, p := range invalid {
		if _, ok := ResolveTMDB(p); ok {
			t.Errorf("expected %q invalid", p)
		}
	}
}

func TestSignatureQuery(t *testing.T) {
	pairs := []Pair{
		{Key: "page", Value: "1"},
		{Key: "language", Value: "zh-CN"},
		{Key: "query", Value: "hello world & more"},
	}
	got := SignatureQuery(pairs)
	want := "language=zh-CN&page=1&query=hello%20world%20%26%20more"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// '+' must not be treated as a space during parsing.
	parsed, err := ParseRawQuery("query=a+b&page=1")
	if err != nil {
		t.Fatal(err)
	}
	if got := SignatureQuery(parsed); got != "page=1&query=a%2Bb" {
		t.Fatalf("got %q", got)
	}
}

func TestCanonicalizeQueryRules(t *testing.T) {
	r, _ := ResolveTMDB("/v1/tmdb/discover/movie")
	cases := []struct {
		raw  string
		want string
	}{
		{"page=1&language=zh-Hans-CN&with_genres=878,28&_=abc", "include_adult=false&language=zh-CN&page=1&with_genres=28%2C878"},
		{"with_genres=28,878&language=zh-CN&page=1", "include_adult=false&language=zh-CN&page=1&with_genres=28%2C878"},
		{"language=zh-Hant-TW&page=999&include_adult=true", "include_adult=false&language=zh-TW&page=500"},
		{"language=en-GB&page=-3&region=us", "include_adult=false&language=en-US&page=1&region=US"},
		{"language=xx-YY&region=USA", "include_adult=false&language=en-US&page=1"},
		{"page=abc", "include_adult=false&page=1"},
		{"language=zh-HK", "include_adult=false&language=zh-TW&page=1"},
	}
	for _, tc := range cases {
		pairs, err := ParseRawQuery(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := CanonicalizeQuery(r, pairs)
		if got != tc.want {
			t.Errorf("raw %q:\n got %q\nwant %q", tc.raw, got, tc.want)
		}
	}
}

func TestCanonicalizeAppendAndSearch(t *testing.T) {
	r, _ := ResolveTMDB("/v1/tmdb/movie/693134")
	pairs, _ := ParseRawQuery("append_to_response=videos,credits,images,credits,evil&language=zh-CN")
	got, _ := CanonicalizeQuery(r, pairs)
	want := "append_to_response=credits%2Cimages%2Cvideos&language=zh-CN"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	pr, _ := ResolveTMDB("/v1/tmdb/person/525")
	personCases := []struct {
		raw  string
		want string
	}{
		{"language=zh-CN&append_to_response=combined_credits", "append_to_response=combined_credits&language=zh-CN"},
		{"language=zh-CN&append_to_response=credits,combined_credits", "append_to_response=combined_credits%2Ccredits&language=zh-CN"},
		{"language=zh-CN&append_to_response=tv_credits,movie_credits,combined_credits,movie_credits,evil", "append_to_response=combined_credits%2Cmovie_credits%2Ctv_credits&language=zh-CN"},
		{"language=zh-Hans&append_to_response=%20TV_CREDITS%20,%20Combined_Credits%20,%20credits%20", "append_to_response=combined_credits%2Ccredits%2Ctv_credits&language=zh-CN"},
	}
	for _, tc := range personCases {
		pairs, err := ParseRawQuery(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := CanonicalizeQuery(pr, pairs)
		if got != tc.want {
			t.Errorf("person raw %q:\n got %q\nwant %q", tc.raw, got, tc.want)
		}
	}

	sr, _ := ResolveTMDB("/v1/tmdb/search/multi")
	pairs, _ = ParseRawQuery("query=%20%20Dune%20%20Part%20TWO%20&page=2")
	got, _ = CanonicalizeQuery(sr, pairs)
	want = "include_adult=false&page=2&query=dune%20part%20two"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestCanonicalizeCacheKeyAndPolicy(t *testing.T) {
	r, _ := ResolveTMDB("/v1/tmdb/discover/movie")
	a, err := Canonicalize(r, "/v1/tmdb/discover/movie", "language=zh-Hans&page=6&with_genres=28,878")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Canonicalize(r, "/v1/tmdb/discover/movie", "with_genres=878,28&page=6&language=zh-CN")
	if a.CacheKey != b.CacheKey {
		t.Fatalf("cache keys differ:\n%q\n%q", a.CacheKey, b.CacheKey)
	}
	if a.Policy.Persist || a.Policy.FreshSeconds != 3600 || a.Policy.StaleSeconds != 5400 {
		t.Fatalf("unexpected discover page>5 policy: %+v", a.Policy)
	}
	c, _ := Canonicalize(r, "/v1/tmdb/discover/movie", "page=5")
	if !c.Policy.Persist || c.Policy.FreshSeconds != 7200 {
		t.Fatalf("unexpected discover page<=5 policy: %+v", c.Policy)
	}
	if _, err := Canonicalize(r, "/v1/tmdb/discover/movie", "query=%zz"); err == nil {
		t.Fatal("expected invalid escape error")
	}

	// Person detail with reordered/duplicated append_to_response shares the same cache key.
	pr, ok := ResolveTMDB("/v1/tmdb/person/525")
	if !ok {
		t.Fatal("expected /v1/tmdb/person/525 valid")
	}
	p1, err := Canonicalize(pr, "/v1/tmdb/person/525", "language=zh-CN&append_to_response=credits,combined_credits")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := Canonicalize(pr, "/v1/tmdb/person/525", "append_to_response=combined_credits,credits,combined_credits&language=zh-Hans-CN")
	if err != nil {
		t.Fatal(err)
	}
	if p1.CacheKey != p2.CacheKey {
		t.Fatalf("person cache keys differ:\n%q\n%q", p1.CacheKey, p2.CacheKey)
	}

	// /person/{id}/combined_credits reuses /person/{id} detail cache policy (24h fresh / 7d+12h stale / persist).
	pcr, ok := ResolveTMDB("/v1/tmdb/person/17419/combined_credits")
	if !ok {
		t.Fatal("expected /v1/tmdb/person/17419/combined_credits valid")
	}
	pc, err := Canonicalize(pcr, "/v1/tmdb/person/17419/combined_credits", "language=zh-CN")
	if err != nil {
		t.Fatal(err)
	}
	if pc.Policy != p1.Policy {
		t.Fatalf("person combined_credits policy = %+v, want %+v", pc.Policy, p1.Policy)
	}
	if !pc.Policy.Persist || pc.Policy.FreshSeconds != 24*3600 || pc.Policy.StaleSeconds != 7*24*3600+12*3600 {
		t.Fatalf("unexpected person combined_credits policy: %+v", pc.Policy)
	}
}

func TestResolveIMDB(t *testing.T) {
	r, ok := ResolveIMDB("/v1/imdb/ratings")
	if !ok || !r.Batch || r.Tconst != "" {
		t.Fatalf("batch route = %+v ok=%v", r, ok)
	}
	r, ok = ResolveIMDB("/v1/imdb/ratings/tt0111161")
	if !ok || r.Batch || r.Tconst != "tt0111161" {
		t.Fatalf("single route = %+v ok=%v", r, ok)
	}
	for _, p := range []string{
		"/v1/imdb/",
		"/v1/imdb/ratings/",
		"/v1/imdb/ratings/tt1",
		"/v1/imdb/ratings/tt0111161/extra",
		"/v1/imdb/ratings/tt0111161abc",
		"/v1/imdb/ratings/abc",
		"/v1/imdb/other",
		"/v1/imdb/ratings/tt0111161/",
		"/v2/imdb/ratings",
	} {
		if _, ok := ResolveIMDB(p); ok {
			t.Errorf("expected %q invalid", p)
		}
	}
}

func TestParseBatchIDs(t *testing.T) {
	ids, err := ParseBatchIDs("tt0111161, tt0068646,tt0111161,")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "tt0111161" || ids[1] != "tt0068646" {
		t.Fatalf("ids = %v", ids)
	}
	for _, raw := range []string{"", " ", ",", "tt0111161,bad", "tt1", "TT0111161"} {
		if _, err := ParseBatchIDs(raw); err == nil {
			t.Errorf("expected error for %q", raw)
		}
	}

	many := make([]string, 0, 101)
	for i := 0; i < 100; i++ {
		many = append(many, fmt.Sprintf("tt%07d", i+1))
	}
	if got, err := ParseBatchIDs(strings.Join(many, ",")); err != nil || len(got) != 100 {
		t.Fatalf("100 ids should pass: len=%d err=%v", len(got), err)
	}
	many = append(many, "tt0000101")
	if _, err := ParseBatchIDs(strings.Join(many, ",")); err == nil {
		t.Fatal("101 ids should fail")
	}
	// Duplicates count once toward the limit.
	dup := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		dup = append(dup, "tt0111161")
	}
	if got, err := ParseBatchIDs(strings.Join(dup, ",")); err != nil || len(got) != 1 {
		t.Fatalf("duplicates should dedupe: len=%d err=%v", len(got), err)
	}
}
