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
		if err := ctx.Err(); err != nil {
			// The caller's context is already done; do not blame any upstream.
			allTimeouts = errors.Is(err, context.DeadlineExceeded)
			break
		}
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
			if ctxErr := ctx.Err(); ctxErr != nil {
				// Caller cancellation/expiry: attribute the outcome but do not
				// cool the upstream or try further upstreams with a dead ctx.
				if !errors.Is(ctxErr, context.DeadlineExceeded) {
					allTimeouts = false
				}
				break
			}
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
			if ctxErr := ctx.Err(); ctxErr != nil {
				if !errors.Is(ctxErr, context.DeadlineExceeded) {
					allTimeouts = false
				}
				break
			}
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
	if tried == 0 && ctx.Err() == nil {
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
