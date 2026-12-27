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
	if ds.Len() == 0 {
		m.log.Error("load imdb ratings failed", "path", path, "error", "dataset contains no ratings")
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
	if ds.Len() == 0 {
		return fmt.Errorf("imdb: local dataset %s contains no ratings", m.cfg.LocalFile)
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
	if ds.Len() == 0 {
		return fmt.Errorf("imdb: downloaded dataset contains no ratings")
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
	if m == nil {
		return false
	}
	ds := m.ds.Load()
	return ds != nil && ds.Len() > 0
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
