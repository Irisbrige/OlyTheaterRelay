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
