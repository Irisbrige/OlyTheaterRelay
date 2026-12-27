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

func TestManagerRejectsEmptyDownload(t *testing.T) {
	var body atomic.Value
	body.Store(gzipBytes(t, []byte(sampleTSV)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer srv.Close()

	diskPath := filepath.Join(t.TempDir(), "imdb", "title.ratings.tsv.gz")
	m := New(Config{URL: srv.URL, DiskPath: diskPath})
	if err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	before, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatal(err)
	}

	body.Store([]byte("<html>maintenance</html>\n"))
	if err := m.Refresh(context.Background()); err == nil {
		t.Fatal("expected error for non-TSV response")
	}
	if r, ok := m.Lookup("tt0111161"); !ok || r.Average != 9.3 {
		t.Fatalf("lookup after empty refresh = %+v ok=%v", r, ok)
	}
	after, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("disk file missing: %v", err)
	}
	if string(after) != string(before) {
		t.Fatal("disk file was overwritten by empty dataset")
	}
	entries, err := os.ReadDir(filepath.Dir(diskPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "title.ratings.tsv.gz" {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestManagerLoadLocalRejectsEmptyDataset(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "zero-byte", body: ""},
		{name: "html", body: "<html>maintenance</html>\n"},
		{name: "header-only", body: "tconst\taverageRating\tnumVotes\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ratings.tsv")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}

			local := New(Config{LocalFile: path})
			if local.LoadLocal() {
				t.Fatal("LoadLocal should reject empty local file")
			}
			if local.Ready() {
				t.Fatal("manager should not be ready after empty local file")
			}
			titles, updatedAt := local.Stats()
			if titles != 0 || updatedAt != 0 {
				t.Fatalf("stats after empty local file = %d, %d", titles, updatedAt)
			}

			download := New(Config{DiskPath: path})
			if download.LoadLocal() {
				t.Fatal("LoadLocal should reject empty disk file")
			}
			if download.Ready() {
				t.Fatal("manager should not be ready after empty disk file")
			}
		})
	}
}

func TestManagerLoadLocalFromDiskPath(t *testing.T) {
	diskPath := filepath.Join(t.TempDir(), "imdb", "title.ratings.tsv.gz")
	writeGzipFile(t, diskPath, []byte(sampleTSV))
	m := New(Config{DiskPath: diskPath})
	if !m.LoadLocal() {
		t.Fatal("LoadLocal should load DiskPath in download mode")
	}
	if !m.Ready() {
		t.Fatal("manager should be ready after LoadLocal from DiskPath")
	}
	if r, ok := m.Lookup("tt0111161"); !ok || r.Average != 9.3 || r.Votes != 2900000 {
		t.Fatalf("lookup after DiskPath load = %+v ok=%v", r, ok)
	}
}

func TestManagerLocalFileRejectsEmptyReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ratings.tsv.gz")
	writeGzipFile(t, path, []byte(sampleTSV))
	m := New(Config{LocalFile: path})
	if !m.LoadLocal() || !m.Ready() {
		t.Fatal("LoadLocal should load the local file")
	}
	oldInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("<html>maintenance</html>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newTime := oldInfo.ModTime().Add(time.Minute)
	if err := os.Chtimes(path, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(context.Background()); err == nil {
		t.Fatal("expected error for empty local file")
	}
	if r, ok := m.Lookup("tt0111161"); !ok || r.Average != 9.3 {
		t.Fatalf("lookup after failed reload = %+v ok=%v", r, ok)
	}
}
