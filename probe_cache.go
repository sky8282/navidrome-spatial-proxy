package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type cacheEntry struct {
	Fingerprint string  `json:"fp"`
	Result      *Result `json:"res"`
}

type inflightCall struct {
	done chan struct{}
	res  *Result
	err  error
}

type Cache struct {
	upstream    *Client
	ffprobePath string
	filePath    string

	mu        sync.RWMutex
	entries   map[string]cacheEntry
	inflight  map[string]*inflightCall
	dirty     bool
	saveTimer *time.Timer
	warmSem   chan struct{}
}

func NewCache(cacheDir string, up *Client, ffprobePath string) *Cache {
	c := &Cache{
		upstream:    up,
		ffprobePath: ffprobePath,
		filePath:    filepath.Join(cacheDir, "probe_cache.json"),
		entries:     make(map[string]cacheEntry),
		inflight:    make(map[string]*inflightCall),
		warmSem:     make(chan struct{}, 4),
	}
	c.load()
	return c
}

func fingerprint(meta *SongMeta) string {
	return fmt.Sprintf("%d|%s|%d", meta.Size, meta.UpdatedAt, int64(meta.Duration))
}

func (c *Cache) load() {
	data, err := os.ReadFile(c.filePath)
	if err != nil {
		return
	}
	var loaded map[string]cacheEntry
	if err := json.Unmarshal(data, &loaded); err != nil {
		return
	}
	c.mu.Lock()
	c.entries = loaded
	c.mu.Unlock()
}

func (c *Cache) Save() {
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return
	}
	snapshot := make(map[string]cacheEntry, len(c.entries))
	for k, v := range c.entries {
		snapshot[k] = v
	}
	c.dirty = false
	if c.saveTimer != nil {
		c.saveTimer.Stop()
		c.saveTimer = nil
	}
	c.mu.Unlock()

	data, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(c.filePath), 0o750)
	tmpPath := c.filePath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmpPath, c.filePath)
}

func (c *Cache) scheduleSaveLocked() {
	c.dirty = true
	if c.saveTimer != nil {
		return
	}
	c.saveTimer = time.AfterFunc(3*time.Second, func() {
		c.Save()
	})
}

func (c *Cache) Count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

func (c *Cache) GetCached(id string) (*Result, bool) {
	c.mu.RLock()
	entry, ok := c.entries[id]
	c.mu.RUnlock()
	if !ok || entry.Result == nil {
		return nil, false
	}
	cp := *entry.Result
	return &cp, true
}

func (c *Cache) Probe(ctx context.Context, meta *SongMeta, auth Auth) (*Result, error) {
	if meta == nil || meta.ID == "" {
		return &Result{}, nil
	}
	if !IsMP4Suffix(meta.Suffix) {
		return &Result{
			HasVideo: meta.IsVideo,
			Duration: meta.Duration,
		}, nil
	}

	fp := fingerprint(meta)

	c.mu.RLock()
	if entry, ok := c.entries[meta.ID]; ok && entry.Fingerprint == fp && entry.Result != nil {
		cp := *entry.Result
		c.mu.RUnlock()
		return &cp, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	if entry, ok := c.entries[meta.ID]; ok && entry.Fingerprint == fp && entry.Result != nil {
		cp := *entry.Result
		c.mu.Unlock()
		return &cp, nil
	}
	if call, ok := c.inflight[meta.ID]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			if call.err != nil || call.res == nil {
				return nil, call.err
			}
			cp := *call.res
			return &cp, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &inflightCall{done: make(chan struct{})}
	c.inflight[meta.ID] = call
	c.mu.Unlock()

	res, err := c.doProbe(ctx, meta, auth)

	c.mu.Lock()
	call.res = res
	call.err = err
	close(call.done)
	delete(c.inflight, meta.ID)
	if err == nil && res != nil {
		cp := *res
		c.entries[meta.ID] = cacheEntry{
			Fingerprint: fp,
			Result:      &cp,
		}
		c.scheduleSaveLocked()
	}
	c.mu.Unlock()

	if err != nil || res == nil {
		return nil, err
	}
	cp := *res
	return &cp, nil
}

func (c *Cache) doProbe(ctx context.Context, meta *SongMeta, auth Auth) (*Result, error) {
	if localPath, ok := c.upstream.ResolveLocalPath(meta.Path); ok {
		if res, err := ProbeFile(localPath); err == nil {
			if res.Duration <= 0 {
				res.Duration = meta.Duration
			}
			return res, nil
		}
		if res, err := ProbeFFprobe(ctx, c.ffprobePath, localPath); err == nil {
			if res.Duration <= 0 {
				res.Duration = meta.Duration
			}
			return res, nil
		}
	}

	rawURL := c.upstream.RawStreamURL(meta.ID, auth)
	rr, err := c.upstream.NewRangeReader(ctx, rawURL, auth, meta.Size)
	if err == nil {
		if res, pErr := ProbeReader(rr, rr.Size()); pErr == nil {
			if res.Duration <= 0 {
				res.Duration = meta.Duration
			}
			return res, nil
		}
	}

	res, err := ProbeFFprobe(ctx, c.ffprobePath, rawURL)
	if err != nil {
		return nil, err
	}
	if res.Duration <= 0 {
		res.Duration = meta.Duration
	}
	return res, nil
}

func (c *Cache) WarmAsync(meta *SongMeta, auth Auth) {
	if meta == nil || meta.ID == "" || !IsMP4Suffix(meta.Suffix) {
		return
	}
	fp := fingerprint(meta)
	c.mu.RLock()
	if entry, ok := c.entries[meta.ID]; ok && entry.Fingerprint == fp {
		c.mu.RUnlock()
		return
	}
	if _, busy := c.inflight[meta.ID]; busy {
		c.mu.RUnlock()
		return
	}
	c.mu.RUnlock()

	select {
	case c.warmSem <- struct{}{}:
	default:
		return
	}

	metaCopy := *meta
	go func() {
		defer func() { <-c.warmSem }()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = c.Probe(ctx, &metaCopy, auth)
	}()
}
