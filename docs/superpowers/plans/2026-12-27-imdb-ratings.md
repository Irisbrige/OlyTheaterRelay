# IMDb 评分支持（含批量查询）Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 通过 IMDb 官方 `title.ratings.tsv.gz` 数据集为 KinelumRelay 增加单条与批量 IMDb 评分查询能力。

**Architecture:** 新增 `internal/imdb` 包：进程内下载/解析 gzip TSV 为紧凑有序内存索引，按刷新周期原子替换快照，失败保留旧快照；`internal/canonical` 新增 `/v1/imdb/*` 白名单与批量 ID 校验；`internal/httpapi` 将新路由接入现有白名单→限流→鉴权（含 Nonce）管线。

**Tech Stack:** Go 1.27 标准库（`compress/gzip`、`bufio`、`sort`、`net/http`、`sync/atomic`），零第三方依赖。

**Spec:** `docs/superpowers/specs/2026-12-27-imdb-ratings-design.md`

## Global Constraints

- 仅使用 Go 标准库，不引入任何第三方依赖（`go.mod` 保持无 `require`）。
- 管线顺序不可打乱：公开路由 → 非 GET `405` → URL 超长 `414` → 白名单 `403` → 限流 `429` → 鉴权 `401`（含 Nonce）→ 处理。
- `/v1/imdb/*` 与 `/v1/tmdb/*` 共用 API 限流器与完整鉴权（时间窗 + HMAC-SHA256 + Nonce）。
- 磁盘写入必须原子：同目录临时文件 → `os.Rename`，失败清理临时文件。
- 测试与代码同包，时间通过注入 `Now func() time.Time` 控制，不依赖真实时钟（`Run` 循环测试使用宽松超时轮询）。
- 提交信息使用中文 Conventional Commits；每个提交以 `Co-Authored-By: Claude Code <noreply@anthropic.com>` 结尾。
- 合规声明保留：`This product uses the TMDB API but is not endorsed or certified by TMDB.`；新增 IMDb 数据非商业使用署名。
- 每个任务完成后运行对应包的 `go test`，全部完成后运行 `make check`（必要时 `make test-race`）。

---

### Task 1: `internal/imdb` 数据集解析与查询

**Files:**
- Create: `internal/imdb/dataset.go`
- Test: `internal/imdb/dataset_test.go`

**Interfaces:**
- Consumes: 无
- Produces:
  - `type Rating struct { Average float64; Votes int64 }`
  - `type Dataset struct { entries []entry }`
  - `type ParseStats struct { Total int; Skipped int }`
  - `func Parse(r io.Reader) (*Dataset, ParseStats, error)`
  - `func (d *Dataset) Len() int`
  - `func (d *Dataset) Lookup(tconst string) (Rating, bool)`
  - 内部：`parseTconst(s string) (uint64, bool)`、`entry{id uint64; average float64; votes int32}`

- [ ] **Step 1: 写失败测试**

创建 `internal/imdb/dataset_test.go`：

```go
package imdb

import (
	"bytes"
	"compress/gzip"
	"sort"
	"testing"
)

const sampleTSV = "tconst\taverageRating\tnumVotes\n" +
	"tt0133093\t8.7\t2000000\n" +
	"tt0111161\t9.3\t2900000\n" +
	"tt0068646\t9.2\t2000000\n" +
	"xx123\t5.0\t10\n" +
	"tt0000001\tbad\t100\n" +
	"tt0000002\t8.0\tx\n" +
	"tt0000003\t8.0\t-5\n" +
	"tt0000004\t8.0\n"

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParsePlainAndGzip(t *testing.T) {
	for name, input := range map[string][]byte{
		"plain": []byte(sampleTSV),
		"gzip":  gzipBytes(t, []byte(sampleTSV)),
	} {
		ds, stats, err := Parse(bytes.NewReader(input))
		if err != nil {
			t.Fatalf("%s: parse error: %v", name, err)
		}
		if ds.Len() != 3 {
			t.Fatalf("%s: len = %d, want 3", name, ds.Len())
		}
		if stats.Total != 8 || stats.Skipped != 5 {
			t.Fatalf("%s: stats = %+v, want total=8 skipped=5", name, stats)
		}
		r, ok := ds.Lookup("tt0111161")
		if !ok || r.Average != 9.3 || r.Votes != 2900000 {
			t.Fatalf("%s: lookup = %+v ok=%v", name, r, ok)
		}
		if _, ok := ds.Lookup("tt9999999"); ok {
			t.Fatalf("%s: missing id should not resolve", name)
		}
		for _, bad := range []string{"", "tt", "tt123", "abc1234", "TT0111161", "tt0111161x"} {
			if _, ok := ds.Lookup(bad); ok {
				t.Fatalf("%s: invalid id %q should not resolve", name, bad)
			}
		}
	}
}

func TestParseSortsOutOfOrder(t *testing.T) {
	ds, _, err := Parse(bytes.NewReader([]byte(sampleTSV)))
	if err != nil {
		t.Fatal(err)
	}
	if !sort.SliceIsSorted(ds.entries, func(i, j int) bool { return ds.entries[i].id < ds.entries[j].id }) {
		t.Fatal("entries not sorted after Parse")
	}
	if _, ok := ds.Lookup("tt0133093"); !ok {
		t.Fatal("out-of-order entry not found")
	}
}

func TestNilDatasetSafe(t *testing.T) {
	var ds *Dataset
	if ds.Len() != 0 {
		t.Fatal("nil dataset len must be 0")
	}
	if _, ok := ds.Lookup("tt0111161"); ok {
		t.Fatal("nil dataset lookup must miss")
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/imdb/ -run TestParse -v`
Expected: FAIL，编译错误 `undefined: Parse`（以及 `undefined: Dataset`）。

- [ ] **Step 3: 实现 `internal/imdb/dataset.go`**

```go
// Package imdb provides an in-memory index of IMDb title ratings loaded from
// the official IMDb datasets (title.ratings.tsv.gz).
package imdb

import (
	"bufio"
	"compress/gzip"
	"io"
	"sort"
	"strconv"
	"strings"
)

// Rating is a title's IMDb rating and vote count.
type Rating struct {
	Average float64
	Votes   int64
}

type entry struct {
	id      uint64
	average float64
	votes   int32
}

// Dataset is an immutable, sorted snapshot of IMDb ratings.
type Dataset struct {
	entries []entry
}

// ParseStats summarizes a Parse run.
type ParseStats struct {
	Total   int
	Skipped int
}

// Len reports the number of ratings in the dataset.
func (d *Dataset) Len() int {
	if d == nil {
		return 0
	}
	return len(d.entries)
}

// Lookup returns the rating for a tconst (e.g. "tt0111161").
func (d *Dataset) Lookup(tconst string) (Rating, bool) {
	if d == nil {
		return Rating{}, false
	}
	id, ok := parseTconst(tconst)
	if !ok {
		return Rating{}, false
	}
	i := sort.Search(len(d.entries), func(i int) bool { return d.entries[i].id >= id })
	if i < len(d.entries) && d.entries[i].id == id {
		e := d.entries[i]
		return Rating{Average: e.average, Votes: int64(e.votes)}, true
	}
	return Rating{}, false
}

func parseTconst(s string) (uint64, bool) {
	if len(s) < 7 || len(s) > 14 || s[0] != 't' || s[1] != 't' {
		return 0, false
	}
	var n uint64
	for i := 2; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + uint64(c-'0')
	}
	return n, true
}

// Parse reads a title.ratings.tsv(.gz) stream. It accepts both gzip-compressed
// and plain TSV input, skips the header and malformed rows, and returns a
// dataset sorted by IMDb id.
func Parse(r io.Reader) (*Dataset, ParseStats, error) {
	br := bufio.NewReaderSize(r, 1<<16)
	var src io.Reader = br
	if magic, err := br.Peek(2); err == nil && len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, ParseStats{}, err
		}
		defer gz.Close()
		src = gz
	}

	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)

	var entries []entry
	var stats ParseStats
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			first = false
			if strings.HasPrefix(line, "tconst\t") {
				continue
			}
		}
		stats.Total++
		parts := strings.Split(line, "\t")
		if len(parts) != 3 {
			stats.Skipped++
			continue
		}
		id, ok := parseTconst(parts[0])
		if !ok {
			stats.Skipped++
			continue
		}
		avg, err := strconv.ParseFloat(parts[1], 64)
		if err != nil {
			stats.Skipped++
			continue
		}
		votes, err := strconv.ParseInt(parts[2], 10, 32)
		if err != nil || votes < 0 {
			stats.Skipped++
			continue
		}
		entries = append(entries, entry{id: id, average: avg, votes: int32(votes)})
	}
	if err := sc.Err(); err != nil {
		return nil, stats, err
	}
	if !sort.SliceIsSorted(entries, func(i, j int) bool { return entries[i].id < entries[j].id }) {
		sort.Slice(entries, func(i, j int) bool { return entries[i].id < entries[j].id })
	}
	return &Dataset{entries: entries}, stats, nil
}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/imdb/ -v`
Expected: PASS（`TestParsePlainAndGzip`、`TestParseSortsOutOfOrder`、`TestNilDatasetSafe`）。

- [ ] **Step 5: 提交**

```bash
git add internal/imdb/dataset.go internal/imdb/dataset_test.go
git commit -m "feat: 添加 IMDb 评分数据集解析与内存索引

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 2: `internal/imdb` 数据下载、刷新与本地文件模式

**Files:**
- Create: `internal/imdb/manager.go`
- Test: `internal/imdb/manager_test.go`

**Interfaces:**
- Consumes: Task 1 的 `Dataset`、`Rating`、`ParseStats`、`Parse`。
- Produces:
  - `const DefaultURL = "https://datasets.imdbws.com/title.ratings.tsv.gz"`
  - `type Config struct { URL, LocalFile, DiskPath string; RefreshInterval, RetryInterval, DownloadTimeout time.Duration; HTTPClient *http.Client; Now func() time.Time; Logger *slog.Logger }`
  - `func New(cfg Config) *Manager`
  - `func (m *Manager) LoadLocal() bool`
  - `func (m *Manager) Refresh(ctx context.Context) error`
  - `func (m *Manager) Run(ctx context.Context)`
  - `func (m *Manager) Ready() bool`
  - `func (m *Manager) Stats() (titles int, updatedAt int64)`
  - `func (m *Manager) Lookup(tconst string) (Rating, bool)`
  - `func (m *Manager) LookupMany(ids []string) map[string]Rating`

- [ ] **Step 1: 写失败测试**

创建 `internal/imdb/manager_test.go`：

```go
package imdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const otherTSV = "tconst\taverageRating\tnumVotes\ntt0111161\t9.4\t3000000\n"

func writeGzipFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, gzipBytes(t, data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestManagerDownloadRefreshAndFailureFallback(t *testing.T) {
	var body atomic.Value
	body.Store(gzipBytes(t, []byte(sampleTSV)))
	var status atomic.Int32
	status.Store(200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if st := status.Load(); st != 200 {
			w.WriteHeader(int(st))
			return
		}
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer srv.Close()

	diskPath := filepath.Join(t.TempDir(), "imdb", "title.ratings.tsv.gz")
	fixed := time.Unix(1798115000, 0)
	m := New(Config{
		URL:      srv.URL,
		DiskPath: diskPath,
		Now:      func() time.Time { return fixed },
	})
	if m.Ready() {
		t.Fatal("manager should not be ready before load")
	}
	if m.LoadLocal() {
		t.Fatal("LoadLocal should be false without a disk file")
	}
	if err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !m.Ready() {
		t.Fatal("manager should be ready after refresh")
	}
	if r, ok := m.Lookup("tt0111161"); !ok || r.Average != 9.3 || r.Votes != 2900000 {
		t.Fatalf("lookup after first refresh = %+v ok=%v", r, ok)
	}
	titles, updatedAt := m.Stats()
	if titles != 3 || updatedAt != fixed.Unix() {
		t.Fatalf("stats = %d, %d", titles, updatedAt)
	}
	if _, err := os.Stat(diskPath); err != nil {
		t.Fatalf("disk file missing: %v", err)
	}

	body.Store(gzipBytes(t, []byte(otherTSV)))
	if err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	if r, ok := m.Lookup("tt0111161"); !ok || r.Average != 9.4 || r.Votes != 3000000 {
		t.Fatalf("lookup after second refresh = %+v ok=%v", r, ok)
	}

	status.Store(500)
	if err := m.Refresh(context.Background()); err == nil {
		t.Fatal("expected refresh error on 500")
	}
	if r, ok := m.Lookup("tt0111161"); !ok || r.Average != 9.4 {
		t.Fatalf("lookup after failed refresh = %+v ok=%v", r, ok)
	}
	entries, err := os.ReadDir(filepath.Dir(diskPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "title.ratings.tsv.gz" {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestManagerLocalFileMode(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "ratings.tsv.gz")
	writeGzipFile(t, path, []byte(sampleTSV))
	m := New(Config{URL: srv.URL, LocalFile: path})
	if !m.LoadLocal() || !m.Ready() {
		t.Fatal("LoadLocal should load the local file")
	}
	if err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("unchanged refresh: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("local file mode must not download")
	}

	oldInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeGzipFile(t, path, []byte(otherTSV))
	newTime := oldInfo.ModTime().Add(time.Minute)
	if err := os.Chtimes(path, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("reload refresh: %v", err)
	}
	if r, ok := m.Lookup("tt0111161"); !ok || r.Average != 9.4 {
		t.Fatalf("lookup after reload = %+v ok=%v", r, ok)
	}
}

func TestManagerRunRetriesAndStops(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write(gzipBytes(t, []byte(sampleTSV)))
	}))
	defer srv.Close()

	diskPath := filepath.Join(t.TempDir(), "imdb", "title.ratings.tsv.gz")
	m := New(Config{
		URL:             srv.URL,
		DiskPath:        diskPath,
		RefreshInterval: time.Hour,
		RetryInterval:   10 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !m.Ready() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !m.Ready() {
		cancel()
		<-done
		t.Fatalf("manager did not become ready; attempts=%d", attempts.Load())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}

func TestManagerConcurrentLookupAndRefresh(t *testing.T) {
	body := gzipBytes(t, []byte(sampleTSV))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	diskPath := filepath.Join(t.TempDir(), "imdb", "title.ratings.tsv.gz")
	m := New(Config{URL: srv.URL, DiskPath: diskPath})
	if err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if _, ok := m.Lookup("tt0111161"); !ok {
					t.Error("lookup failed during refresh")
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 3; i++ {
			if err := m.Refresh(context.Background()); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestNilManagerSafe(t *testing.T) {
	var m *Manager
	if m.Ready() {
		t.Fatal("nil manager must not be ready")
	}
	if _, ok := m.Lookup("tt0111161"); ok {
		t.Fatal("nil manager lookup must miss")
	}
	if got := m.LookupMany([]string{"tt0111161"}); len(got) != 0 {
		t.Fatalf("nil manager LookupMany = %v", got)
	}
	titles, updatedAt := m.Stats()
	if titles != 0 || updatedAt != 0 {
		t.Fatalf("nil manager stats = %d, %d", titles, updatedAt)
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/imdb/ -run TestManager -v`
Expected: FAIL，编译错误 `undefined: New` / `undefined: Manager`。

- [ ] **Step 3: 实现 `internal/imdb/manager.go`**

```go
package imdb

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultURL is the official IMDb title ratings dataset.
const DefaultURL = "https://datasets.imdbws.com/title.ratings.tsv.gz"

const maxDatasetBytes = 128 << 20

// Config configures a Manager.
type Config struct {
	URL             string
	LocalFile       string        // when set, load from this file instead of downloading
	DiskPath        string        // download cache path (title.ratings.tsv.gz)
	RefreshInterval time.Duration // default 24h
	RetryInterval   time.Duration // default 10m
	DownloadTimeout time.Duration // default 60s
	HTTPClient      *http.Client
	Now             func() time.Time
	Logger          *slog.Logger
}

// Manager loads and refreshes the IMDb ratings dataset.
type Manager struct {
	cfg       Config
	now       func() time.Time
	log       *slog.Logger
	client    *http.Client
	ds        atomic.Pointer[Dataset]
	updatedAt atomic.Int64

	mu         sync.Mutex
	localMtime time.Time
}

// New creates a Manager with defaults applied.
func New(cfg Config) *Manager {
	if cfg.URL == "" {
		cfg.URL = DefaultURL
	}
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = 24 * time.Hour
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = 10 * time.Minute
	}
	if cfg.DownloadTimeout <= 0 {
		cfg.DownloadTimeout = 60 * time.Second
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	return &Manager{cfg: cfg, now: now, log: logger, client: client}
}

// LoadLocal synchronously loads the local dataset file (LocalFile or DiskPath)
// when present. It returns true when a dataset was loaded.
func (m *Manager) LoadLocal() bool {
	path := m.cfg.LocalFile
	if path == "" {
		path = m.cfg.DiskPath
	}
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	ds, stats, err := parseFile(path)
	if err != nil {
		m.log.Error("load imdb ratings failed", "path", path, "error", err)
		return false
	}
	m.mu.Lock()
	m.localMtime = info.ModTime()
	m.mu.Unlock()
	m.swap(ds)
	m.log.Info("imdb ratings loaded", "path", path, "titles", ds.Len(), "skipped", stats.Skipped)
	return true
}

// Refresh downloads (or reloads the local file) and swaps the in-memory index.
// On error the previous dataset is kept.
func (m *Manager) Refresh(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.LocalFile != "" {
		return m.reloadLocalLocked()
	}
	return m.downloadLocked(ctx)
}

func (m *Manager) reloadLocalLocked() error {
	info, err := os.Stat(m.cfg.LocalFile)
	if err != nil {
		return err
	}
	if !m.localMtime.IsZero() && info.ModTime().Equal(m.localMtime) {
		return nil
	}
	ds, stats, err := parseFile(m.cfg.LocalFile)
	if err != nil {
		return err
	}
	m.localMtime = info.ModTime()
	m.swap(ds)
	m.log.Info("imdb ratings reloaded", "path", m.cfg.LocalFile, "titles", ds.Len(), "skipped", stats.Skipped)
	return nil
}

func (m *Manager) downloadLocked(ctx context.Context) error {
	if m.cfg.DiskPath == "" {
		return fmt.Errorf("imdb: DiskPath is required for download mode")
	}
	if err := os.MkdirAll(filepath.Dir(m.cfg.DiskPath), 0o755); err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, m.cfg.DownloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(dctx, http.MethodGet, m.cfg.URL, nil)
	if err != nil {
		return err
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("imdb: unexpected status %d", resp.StatusCode)
	}

	tmp, err := os.CreateTemp(filepath.Dir(m.cfg.DiskPath), ".title.ratings-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()

	n, copyErr := io.Copy(tmp, io.LimitReader(resp.Body, maxDatasetBytes+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n > maxDatasetBytes {
		return fmt.Errorf("imdb: dataset exceeds %d bytes", maxDatasetBytes)
	}

	ds, stats, err := parseFile(tmpName)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpName, m.cfg.DiskPath); err != nil {
		return err
	}
	committed = true
	m.swap(ds)
	m.log.Info("imdb ratings updated", "titles", ds.Len(), "skipped", stats.Skipped, "bytes", n)
	return nil
}

func (m *Manager) swap(ds *Dataset) {
	m.ds.Store(ds)
	m.updatedAt.Store(m.now().Unix())
}

// Run refreshes the dataset on startup when needed and then on the refresh
// interval until ctx is canceled. Failed refreshes are retried sooner.
func (m *Manager) Run(ctx context.Context) {
	wait := m.cfg.RefreshInterval
	if !m.Ready() {
		wait = 0
	}
	if m.cfg.LocalFile == "" && !m.diskFresh() {
		wait = 0
	}
	for {
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if err := m.Refresh(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			m.log.Error("imdb ratings refresh failed", "error", err)
			wait = m.cfg.RetryInterval
			continue
		}
		wait = m.cfg.RefreshInterval
	}
}

func (m *Manager) diskFresh() bool {
	if m.cfg.DiskPath == "" {
		return false
	}
	info, err := os.Stat(m.cfg.DiskPath)
	if err != nil {
		return false
	}
	return m.now().Sub(info.ModTime()) < m.cfg.RefreshInterval
}

// Ready reports whether a dataset is loaded.
func (m *Manager) Ready() bool {
	return m != nil && m.ds.Load() != nil
}

// Stats returns the number of titles and the unix time the dataset was loaded.
func (m *Manager) Stats() (titles int, updatedAt int64) {
	if m == nil {
		return 0, 0
	}
	return m.ds.Load().Len(), m.updatedAt.Load()
}

// Lookup returns the rating for one IMDb id.
func (m *Manager) Lookup(tconst string) (Rating, bool) {
	if m == nil {
		return Rating{}, false
	}
	return m.ds.Load().Lookup(tconst)
}

// LookupMany returns ratings for the ids that exist in the dataset.
func (m *Manager) LookupMany(ids []string) map[string]Rating {
	out := make(map[string]Rating, len(ids))
	if m == nil {
		return out
	}
	ds := m.ds.Load()
	if ds == nil {
		return out
	}
	for _, id := range ids {
		if r, ok := ds.Lookup(id); ok {
			out[id] = r
		}
	}
	return out
}

func parseFile(path string) (*Dataset, ParseStats, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, ParseStats{}, err
	}
	defer f.Close()
	return Parse(f)
}
```

- [ ] **Step 4: 运行测试确认通过（含竞态）**

Run: `go test ./internal/imdb/ -v && go test -race ./internal/imdb/`
Expected: PASS（6 个测试全部通过）。

- [ ] **Step 5: 提交**

```bash
git add internal/imdb/manager.go internal/imdb/manager_test.go
git commit -m "feat: 添加 IMDb 评分数据集下载、定时刷新与本地文件模式

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 3: `internal/canonical` IMDb 路由白名单与批量参数校验

**Files:**
- Modify: `internal/canonical/canonical.go`（在 `ResolveTMDB` 之后新增常量、`IMDBRoute`、`ResolveIMDB`、`ParseBatchIDs`）
- Test: `internal/canonical/canonical_test.go`（追加测试）

**Interfaces:**
- Consumes: 无
- Produces:
  - `const MaxBatchIMDBIDs = 100`
  - `type IMDBRoute struct { Tconst string; Batch bool }`
  - `func ResolveIMDB(path string) (IMDBRoute, bool)`
  - `func ParseBatchIDs(raw string) ([]string, error)`

- [ ] **Step 1: 写失败测试**

在 `internal/canonical/canonical_test.go` 末尾追加（`import "testing"` 已存在；若需要 `fmt`/`strings` 则在 import 块中加入）：

```go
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
```

同时把测试文件顶部 `import "testing"` 改为：

```go
import (
	"fmt"
	"strings"
	"testing"
)
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/canonical/ -run "TestResolveIMDB|TestParseBatchIDs" -v`
Expected: FAIL，编译错误 `undefined: ResolveIMDB` / `undefined: ParseBatchIDs`。

- [ ] **Step 3: 实现白名单与批量校验**

在 `internal/canonical/canonical.go` 的 `ResolveTMDB` 函数之后（`oneOf` 函数之前）加入：

```go
// MaxBatchIMDBIDs is the maximum number of unique ids in one batch request.
const MaxBatchIMDBIDs = 100

var tconstRe = regexp.MustCompile(`^tt\d{5,12}$`)

// IMDBRoute describes a validated /v1/imdb/* request path.
type IMDBRoute struct {
	Tconst string // set for single lookups
	Batch  bool   // true for /v1/imdb/ratings
}

// ResolveIMDB validates a decoded /v1/imdb/* request path.
func ResolveIMDB(path string) (IMDBRoute, bool) {
	const prefix = "/v1/imdb/"
	if !strings.HasPrefix(path, prefix) {
		return IMDBRoute{}, false
	}
	rest := strings.TrimPrefix(path, prefix)
	if rest == "ratings" {
		return IMDBRoute{Batch: true}, true
	}
	if strings.HasPrefix(rest, "ratings/") {
		id := strings.TrimPrefix(rest, "ratings/")
		if strings.Contains(id, "/") || !tconstRe.MatchString(id) {
			return IMDBRoute{}, false
		}
		return IMDBRoute{Tconst: id}, true
	}
	return IMDBRoute{}, false
}

// ParseBatchIDs parses and validates the comma-separated ids query value.
// Empty tokens are ignored, duplicates are removed, and at most
// MaxBatchIMDBIDs unique ids are allowed.
func ParseBatchIDs(raw string) ([]string, error) {
	var out []string
	seen := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if !tconstRe.MatchString(id) {
			return nil, errors.New("invalid IMDb id")
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, errors.New("ids is required")
	}
	if len(out) > MaxBatchIMDBIDs {
		return nil, errors.New("too many ids (max 100)")
	}
	return out, nil
}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/canonical/ -v`
Expected: PASS（全部 canonical 测试通过）。

- [ ] **Step 5: 提交**

```bash
git add internal/canonical/canonical.go internal/canonical/canonical_test.go
git commit -m "feat: 添加 IMDb 评分路由白名单与批量 ID 校验

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 4: 配置项（config + 测试 + `.env.example` + README 配置表）

**Files:**
- Modify: `internal/config/config.go`
- Modify: `internal/config/config_test.go`
- Modify: `.env.example`
- Modify: `README.md`（仅配置表新增 4 行）

**Interfaces:**
- Consumes: 无
- Produces: `config.Config` 新增字段 `IMDBRatingsEnabled bool`、`IMDBRatingsURL string`、`IMDBRatingsFile string`、`IMDBRatingsRefreshHours int64`。

- [ ] **Step 1: 写失败测试**

修改 `internal/config/config_test.go`：

在 `TestFromLookupDefaultsAndRequired` 中 `unexpected cache defaults` 检查之后加入：

```go
	if !cfg.IMDBRatingsEnabled || cfg.IMDBRatingsURL != "https://datasets.imdbws.com/title.ratings.tsv.gz" ||
		cfg.IMDBRatingsFile != "" || cfg.IMDBRatingsRefreshHours != 24 {
		t.Fatalf("unexpected imdb defaults: %+v", cfg)
	}
```

在第二次 `FromLookup` 的 map 中加入：

```go
			"IMDB_RATINGS_ENABLED":       "false",
			"IMDB_RATINGS_FILE":          "/tmp/ratings.tsv.gz",
			"IMDB_RATINGS_REFRESH_HOURS": "6",
```

并在其断言之后加入：

```go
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
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/config/ -v`
Expected: FAIL，编译错误 `cfg.IMDBRatingsEnabled undefined`。

- [ ] **Step 3: 实现配置解析**

修改 `internal/config/config.go`：

1. `Config` 结构体在 `TrustProxy bool` 之后加入：

```go
	IMDBRatingsEnabled      bool
	IMDBRatingsURL          string
	IMDBRatingsFile         string
	IMDBRatingsRefreshHours int64
```

2. `FromLookup` 中 `cfg := Config{...}` 字面量加入：

```go
		IMDBRatingsURL:        get("IMDB_RATINGS_URL", "https://datasets.imdbws.com/title.ratings.tsv.gz"),
		IMDBRatingsFile:       get("IMDB_RATINGS_FILE", ""),
```

3. 在 `TrustProxy` 解析之后、`return cfg, nil` 之前加入：

```go
	if cfg.IMDBRatingsEnabled, err = getBool("IMDB_RATINGS_ENABLED", true); err != nil {
		return Config{}, err
	}
	if cfg.IMDBRatingsRefreshHours, err = getInt("IMDB_RATINGS_REFRESH_HOURS", 24); err != nil {
		return Config{}, err
	}
```

4. `.env.example` 在 `# ---- 上游 ----` 区块之后追加：

```dotenv

# ---- IMDb 评分（title.ratings.tsv.gz）----
IMDB_RATINGS_ENABLED=true
IMDB_RATINGS_URL=https://datasets.imdbws.com/title.ratings.tsv.gz
# 设置后改为从本地文件加载（不联网），按刷新周期检查 mtime
IMDB_RATINGS_FILE=
IMDB_RATINGS_REFRESH_HOURS=24
```

5. `README.md` 配置表在 `UPSTREAM_TIMEOUT_SECONDS` 行之后追加：

```markdown
| `IMDB_RATINGS_ENABLED` | `true` | 是否启用 IMDb 评分数据集加载与 `/v1/imdb/*` 路由 |
| `IMDB_RATINGS_URL` | `https://datasets.imdbws.com/title.ratings.tsv.gz` | IMDb 评分数据集下载地址 |
| `IMDB_RATINGS_FILE` | 空 | 设置后从本地文件加载（不联网），按刷新周期检查 mtime |
| `IMDB_RATINGS_REFRESH_HOURS` | `24` | 数据集刷新间隔（小时，正整数） |
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/config/ -v`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/config/config.go internal/config/config_test.go .env.example README.md
git commit -m "feat: 添加 IMDb 评分相关配置项

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 5: `internal/httpapi` 管线接入、响应与 `/health` 状态

**Files:**
- Modify: `internal/httpapi/server.go`
- Test: `internal/httpapi/server_test.go`

**Interfaces:**
- Consumes:
  - Task 2：`*imdb.Manager` 的 `Ready()`、`Stats()`、`Lookup(string) (imdb.Rating, bool)`、`LookupMany([]string) map[string]imdb.Rating`
  - Task 3：`canonical.IMDBRoute`、`canonical.ResolveIMDB`、`canonical.ParseBatchIDs`
- Produces:
  - `const CodeIMDBUnavailable = "ERR_IMDB_UNAVAILABLE"`
  - `httpapi.Config` 新增字段 `IMDB *imdb.Manager`
  - 路由 `/v1/imdb/ratings` 与 `/v1/imdb/ratings/{tconst}`
  - `/health` 响应新增 `imdb: {ready, titles, updatedAt}`

- [ ] **Step 1: 写失败测试**

修改 `internal/httpapi/server_test.go`：

1. import 块加入：

```go
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"kinelumrelay/internal/imdb"
```

2. `envOptions` 加入字段：

```go
	imdb            *imdb.Manager
```

3. `newEnv` 中 `New(Config{...})` 加入：

```go
		IMDB:         opt.imdb,
```

4. 文件末尾追加：

```go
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
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/httpapi/ -run "TestIMDB|TestHealthIMDB" -v`
Expected: FAIL，编译错误 `undefined: CodeIMDBUnavailable` / `opt.imdb undefined`（Config 尚无 `IMDB` 字段）。

- [ ] **Step 3: 实现 HTTP 接入**

修改 `internal/httpapi/server.go`：

1. import 加入：

```go
	"kinelumrelay/internal/imdb"
```

2. 错误码常量加入：

```go
	CodeIMDBUnavailable     = "ERR_IMDB_UNAVAILABLE"
```

3. `Config` 结构体在 `Upstream *upstream.Client` 之后加入：

```go
	IMDB         *imdb.Manager
```

4. `/health` 处理块中，把：

```go
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"ts":     s.now().Unix(),
		})
```

替换为：

```go
		body := map[string]any{
			"status": "ok",
			"ts":     s.now().Unix(),
		}
		ready := false
		titles, updatedAt := 0, int64(0)
		if s.cfg.IMDB != nil {
			ready = s.cfg.IMDB.Ready()
			titles, updatedAt = s.cfg.IMDB.Stats()
		}
		body["imdb"] = map[string]any{
			"ready":     ready,
			"titles":    titles,
			"updatedAt": updatedAt,
		}
		_ = json.NewEncoder(w).Encode(body)
```

5. `route` 方法中把：

```go
	isImage := strings.HasPrefix(path, "/v1/img/")
	isTMDB := strings.HasPrefix(path, "/v1/tmdb/")
	if !isImage && !isTMDB {
		s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
		return
	}

	var (
		route   canonical.Route
		imgSize string
		imgFile string
	)
	if isImage {
		size, file, ok := parseImagePath(path)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Image path or size is not allowed", 0)
			return
		}
		imgSize, imgFile = size, file
	} else {
		var ok bool
		route, ok = canonical.ResolveTMDB(path)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
			return
		}
	}
```

替换为：

```go
	isImage := strings.HasPrefix(path, "/v1/img/")
	isTMDB := strings.HasPrefix(path, "/v1/tmdb/")
	isIMDB := strings.HasPrefix(path, "/v1/imdb/")
	if !isImage && !isTMDB && !isIMDB {
		s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
		return
	}

	var (
		route     canonical.Route
		imdbRoute canonical.IMDBRoute
		imgSize   string
		imgFile   string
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
	} else {
		var ok bool
		imdbRoute, ok = canonical.ResolveIMDB(path)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
			return
		}
	}
```

6. 在同一方法末尾把：

```go
	if isImage {
		s.serveImage(w, r, imgSize, imgFile)
		return
	}
	s.serveTMDB(w, r, route)
```

替换为：

```go
	if isImage {
		s.serveImage(w, r, imgSize, imgFile)
		return
	}
	if isIMDB {
		s.serveIMDB(w, r, imdbRoute)
		return
	}
	s.serveTMDB(w, r, route)
```

7. 在 `serveTMDB` 方法之后加入：

```go
type imdbRatingResponse struct {
	ID            string  `json:"id,omitempty"`
	AverageRating float64 `json:"averageRating"`
	NumVotes      int64   `json:"numVotes"`
}

type imdbBatchResponse struct {
	Ratings map[string]imdbRatingResponse `json:"ratings"`
}

func (s *Server) serveIMDB(w http.ResponseWriter, r *http.Request, route canonical.IMDBRoute) {
	if s.cfg.IMDB == nil || !s.cfg.IMDB.Ready() {
		s.writeError(w, http.StatusServiceUnavailable, CodeIMDBUnavailable, "IMDb ratings dataset is unavailable", 60)
		return
	}
	if !route.Batch {
		rating, ok := s.cfg.IMDB.Lookup(route.Tconst)
		if !ok {
			w.Header().Set("X-Kinelum-Cache", relay.CacheHitMem)
			s.writeError(w, http.StatusNotFound, CodeNotFound, "IMDb rating not found", 0)
			return
		}
		body, err := json.Marshal(imdbRatingResponse{
			ID:            route.Tconst,
			AverageRating: rating.Average,
			NumVotes:      rating.Votes,
		})
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "Failed to encode response", 0)
			return
		}
		s.writeIMDBJSON(w, body)
		return
	}

	pairs, err := canonical.ParseRawQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, CodeBadRequest, "Invalid query encoding", 0)
		return
	}
	rawIDs := ""
	for _, p := range pairs {
		if p.Key == "ids" {
			rawIDs = p.Value
		}
	}
	ids, err := canonical.ParseBatchIDs(rawIDs)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error(), 0)
		return
	}
	found := s.cfg.IMDB.LookupMany(ids)
	ratings := make(map[string]imdbRatingResponse, len(found))
	for id, rt := range found {
		ratings[id] = imdbRatingResponse{AverageRating: rt.Average, NumVotes: rt.Votes}
	}
	body, err := json.Marshal(imdbBatchResponse{Ratings: ratings})
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "Failed to encode response", 0)
		return
	}
	s.writeIMDBJSON(w, body)
}

func (s *Server) writeIMDBJSON(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Kinelum-Cache", relay.CacheHitMem)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/httpapi/ -v`
Expected: PASS（既有测试与新增 3 个测试全部通过）。

- [ ] **Step 5: 提交**

```bash
git add internal/httpapi/server.go internal/httpapi/server_test.go
git commit -m "feat: 接入 /v1/imdb/* 评分路由与健康状态

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 6: `cmd/relay` 接线与优雅关闭

**Files:**
- Modify: `cmd/relay/main.go`

**Interfaces:**
- Consumes:
  - Task 2：`imdb.New`、`LoadLocal`、`Run`
  - Task 4：`cfg.IMDBRatingsEnabled`、`cfg.IMDBRatingsURL`、`cfg.IMDBRatingsFile`、`cfg.IMDBRatingsRefreshHours`
  - Task 5：`httpapi.Config.IMDB`
- Produces: 进程启动时加载/刷新 IMDb 数据集，关闭时取消刷新循环。

- [ ] **Step 1: 修改 `cmd/relay/main.go`**

1. import 加入 `"sync"` 与 `"kinelumrelay/internal/imdb"`。

2. 在 `relaySvc := relay.New(...)` 之后加入：

```go
	var imdbMgr *imdb.Manager
	if cfg.IMDBRatingsEnabled {
		imdbMgr = imdb.New(imdb.Config{
			URL:             cfg.IMDBRatingsURL,
			LocalFile:       cfg.IMDBRatingsFile,
			DiskPath:        filepath.Join(cfg.DataDir, "imdb", "title.ratings.tsv.gz"),
			RefreshInterval: time.Duration(cfg.IMDBRatingsRefreshHours) * time.Hour,
			Logger:          logger,
		})
		imdbMgr.LoadLocal()
	}
```

3. `httpapi.Config{...}` 中加入：

```go
		IMDB:         imdbMgr,
```

4. 在 `ctx, stop := signal.NotifyContext(...)` 之后加入：

```go
	var imdbWG sync.WaitGroup
	if imdbMgr != nil {
		imdbWG.Add(1)
		go func() {
			defer imdbWG.Done()
			imdbMgr.Run(ctx)
		}()
	}
```

5. 启动日志 `logger.Info("server starting", ...)` 的参数中加入：

```go
			"imdb_ratings_enabled", cfg.IMDBRatingsEnabled,
```

6. 在 `if err := httpSrv.Shutdown(shutdownCtx); err != nil { ... }` 之后、`logger.Info("server stopped")` 之前加入：

```go
	stop()
	waitDone := make(chan struct{})
	go func() {
		imdbWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		logger.Warn("imdb manager shutdown timed out")
	}
```

- [ ] **Step 2: 构建与检查**

Run: `make build && make check`
Expected: 构建成功；`go vet ./...` 与 `go test ./...` 全部通过。

- [ ] **Step 3: 提交**

```bash
git add cmd/relay/main.go
git commit -m "feat: 在服务入口接线 IMDb 评分管理器

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 7: 文档、门户页与 AGENTS.md 同步

**Files:**
- Modify: `README.md`（接口概览、项目结构、合规声明）
- Modify: `docs/CLIENT_INTEGRATION.md`
- Modify: `web/index.html`
- Modify: `AGENTS.md`

**Interfaces:**
- Consumes: 前 6 个任务确定的协议与配置
- Produces: 文档与门户页与实现一致

- [ ] **Step 1: 更新 `README.md`**

1. 「接口概览」在 JSON 行之后、图片行之前加入：

```markdown
- IMDb 评分：`/v1/imdb/ratings/{tconst}`（单条）、`/v1/imdb/ratings?ids=tt...,tt...`（批量，最多 100 个唯一 ID）
```

2. 「项目结构」在 `internal/upstream/` 行之后加入：

```text
internal/imdb/        IMDb 评分数据集下载、解析、内存索引与刷新
```

3. 「合规声明」在 TMDB 声明之后加入空行与：

```text
IMDb ratings data courtesy of IMDb (https://www.imdb.com/interfaces/), non-commercial use only.
```

- [ ] **Step 2: 更新 `docs/CLIENT_INTEGRATION.md`**

1. 第 2.1 节首句改为：

```markdown
所有 `/v1/tmdb/*`、`/v1/img/*` 与 `/v1/imdb/*` 请求必须携带以下 5 个头：
```

2. 第 3 节错误码表在 `502 / 504` 行之后加入：

```markdown
| `503` | `ERR_IMDB_UNAVAILABLE` | IMDb 评分数据集尚未就绪或功能关闭 | 按 `Retry-After` 指数退避重试；其余接口不受影响 |
```

3. 文件末尾（第 5 节之后）追加：

```markdown

---

## 6. IMDb 评分查询

所有 `/v1/imdb/*` 请求使用与 `/v1/tmdb/*` 相同的签名协议（时间窗 + HMAC-SHA256 + 一次性 Nonce）与限流，无需额外配置。

| 路由 | 说明 |
| --- | --- |
| `GET /v1/imdb/ratings/{tconst}` | 查询单个 IMDb ID（`^tt\d{5,12}$`）的平均分与票数 |
| `GET /v1/imdb/ratings?ids=tt0111161,tt0068646` | 批量查询，逗号分隔，最多 100 个唯一 ID |

单条响应（未找到返回 `404 ERR_NOT_FOUND`）：

```json
{"id":"tt0111161","averageRating":9.3,"numVotes":2900000}
```

批量响应（缺失 ID 省略；全部缺失时 `ratings` 为空对象）：

```json
{"ratings":{"tt0111161":{"averageRating":9.3,"numVotes":2900000}}}
```

- 批量参数 `ids` 为空、包含非法 ID 或超过 100 个唯一 ID 时返回 `400 ERR_BAD_REQUEST`。
- 数据集尚未就绪或功能关闭时返回 `503 ERR_IMDB_UNAVAILABLE`，请按 `Retry-After` 退避。
- 数据来源：IMDb 官方数据集（`https://www.imdb.com/interfaces/`），仅限非商业使用。
```

- [ ] **Step 3: 更新门户页 `web/index.html`**

1. 签名协议小节说明（`所有 <code>/v1/tmdb/*</code> 与 <code>/v1/img/*</code> 请求必须携带以下 5 个请求头。`）改为：

```html
        <p class="section-lede">所有 <code>/v1/tmdb/*</code>、<code>/v1/img/*</code> 与 <code>/v1/imdb/*</code> 请求必须携带以下 5 个请求头。</p>
```

2. 接口目录表头 `上游 TMDB 路径` 改为 `上游来源 / TMDB 路径`，并在 `/v1/img/{size}/{file}` 行之前插入：

```html
            <tr><td><code>GET /v1/imdb/ratings/{tconst}</code></td><td>IMDb 数据集（内存索引）</td><td>单个 IMDb ID 评分与票数</td></tr>
            <tr><td><code>GET /v1/imdb/ratings?ids=tt...,tt...</code></td><td>IMDb 数据集（内存索引）</td><td>批量查询，最多 100 个唯一 ID</td></tr>
```

3. 错误码表在 `502 / 504` 行之后加入：

```html
            <tr><td><span class="status-code is-danger">503</span></td><td><code>ERR_IMDB_UNAVAILABLE</code></td><td>IMDb 评分数据集尚未就绪或功能关闭</td><td>按 <code>Retry-After</code> 指数退避重试；其余接口不受影响</td></tr>
```

4. 页脚在 TMDB 声明之后加入：

```html
      <p class="attribution">IMDb ratings data courtesy of IMDb (https://www.imdb.com/interfaces/), non-commercial use only.</p>
```

5. 首页统计 `14 白名单 TMDB 路由` 改为：

```html
          <div><dt>16</dt><dd>白名单 API 路由</dd></div>
```

- [ ] **Step 4: 更新 `AGENTS.md`**

1. 代码结构代码块中，在 `internal/upstream/` 行之后加入：

```text
internal/imdb/        IMDb 评分数据集下载、解析、内存索引与刷新
```

2. 「修改指引」新增一条（放在「新增/修改 TMDB 路由」之后）：

```markdown
- **新增/修改 IMDb 路由**：只改 `internal/canonical/canonical.go` 的 `ResolveIMDB` / `ParseBatchIDs` 与 `internal/httpapi/server.go` 的 `serveIMDB`；同步对应测试、`web/index.html`、`README.md` 与 `docs/CLIENT_INTEGRATION.md`。
```

3. 「必须保持的不变量」中管线顺序一句补上 `/v1/imdb/*`（原句：`管线顺序（internal/httpapi/server.go）：公开路由 ...`），在 `白名单 403` 前说明白名单包含 `/v1/tmdb/*`、`/v1/img/*` 与 `/v1/imdb/*`。

- [ ] **Step 5: 验证并提交**

Run: `make check && go test ./internal/httpapi/ -run TestHealthPortalAndAssets -v`
Expected: 全部通过（门户页仍包含 TMDB 合规声明与新增 IMDb 文案）。

```bash
git add README.md docs/CLIENT_INTEGRATION.md web/index.html AGENTS.md
git commit -m "docs: 补充 IMDb 评分路由、配置与署名文档

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

## 完成前最终检查

- [ ] 运行 `make check && make test-race`
- [ ] 确认 `go.mod` 无 `require`、无第三方依赖
- [ ] 对照 `docs/superpowers/specs/2026-12-27-imdb-ratings-design.md` 核对：单条/批量路由、100 上限、缺失省略、`ERR_IMDB_UNAVAILABLE`、`/health` 字段、配置项、刷新与回退、原子落盘、文档与署名全部落实
