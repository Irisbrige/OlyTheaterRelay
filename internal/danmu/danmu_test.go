package danmu

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestCallerContextDoesNotCoolUpstream(t *testing.T) {
	var calls1, calls2 atomic.Int32
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls1.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(200 * time.Millisecond):
		}
		w.Write([]byte(`{"from":"primary"}`))
	}))
	defer s1.Close()
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls2.Add(1)
		w.Write([]byte(`{"from":"backup"}`))
	}))
	defer s2.Close()
	now := time.Unix(10000, 0)
	c := newClient(t, &now, nil,
		Upstream{BaseURL: s1.URL, Token: "t1"},
		Upstream{BaseURL: s2.URL, Token: "t2"},
	)

	// Parent deadline expires during the primary attempt: no upstream cooling,
	// backup is not tried with the dead context.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res := c.Fetch(ctx, http.MethodGet, "/api/v2/bangumi/1", "", nil, "")
	if res.Kind != KindUnavailable || !res.TimedOut {
		t.Fatalf("expired ctx result = %+v", res)
	}
	if calls1.Load() != 1 || calls2.Load() != 0 {
		t.Fatalf("expired ctx calls = %d/%d, want 1/0", calls1.Load(), calls2.Load())
	}

	// A fresh context still tries the primary first and succeeds.
	res = c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/2", "", nil, "")
	if res.Kind != KindOK || string(res.Response.Body) != `{"from":"primary"}` {
		t.Fatalf("fresh ctx result = %+v", res)
	}
	if calls1.Load() != 2 || calls2.Load() != 0 {
		t.Fatalf("fresh ctx calls = %d/%d, want 2/0", calls1.Load(), calls2.Load())
	}

	// Pre-canceled context does not touch any upstream or cool it.
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	res = c.Fetch(ctx2, http.MethodGet, "/api/v2/bangumi/3", "", nil, "")
	if res.Kind != KindUnavailable || res.TimedOut {
		t.Fatalf("canceled ctx result = %+v", res)
	}
	if calls1.Load() != 2 || calls2.Load() != 0 {
		t.Fatalf("canceled ctx calls = %d/%d, want 2/0", calls1.Load(), calls2.Load())
	}
	res = c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/4", "", nil, "")
	if res.Kind != KindOK || calls1.Load() != 3 || calls2.Load() != 0 {
		t.Fatalf("post-cancel result = %+v calls=%d/%d", res, calls1.Load(), calls2.Load())
	}
}

func TestConcurrentFetch(t *testing.T) {
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer s1.Close()
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer s2.Close()
	now := time.Unix(10000, 0)
	c := newClient(t, &now, nil,
		Upstream{BaseURL: s1.URL, Token: "t1"},
		Upstream{BaseURL: s2.URL, Token: "t2"},
	)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res := c.Fetch(context.Background(), http.MethodGet, "/api/v2/bangumi/1", "", nil, "")
			if res.Kind != KindOK || string(res.Response.Body) != `{"ok":true}` {
				t.Errorf("goroutine %d: %+v", i, res)
			}
		}(i)
	}
	wg.Wait()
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
