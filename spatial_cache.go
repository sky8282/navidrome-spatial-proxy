package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	spatialCacheMetaMagic    = "NSPC"
	spatialCacheMetaVer      = uint32(1)
	spatialCacheMetaHeader   = 41
	spatialMetaFlushStep     = 8
	spatialDirectSeekMinSegs = 6
	spatialAcquireWait       = 1500 * time.Millisecond
)

var errEntryClosed = errors.New("spatial cache entry invalidated")

type ActiveProducerInfo struct {
	Key        string `json:"key"`
	User       string `json:"user"`
	CurSeg     int    `json:"curSeg"`
	DoneCount  int    `json:"doneCount"`
	SegCount   int    `json:"segCount"`
	Readers    int    `json:"readers"`
	RunningSec int64  `json:"runningSec"`
}

type SpatialCacheMetrics struct {
	Files            int                  `json:"files"`
	Bytes            int64                `json:"bytes"`
	Active           int                  `json:"active"`
	Hits             uint64               `json:"hits"`
	Misses           uint64               `json:"misses"`
	AvgTTFBMs        int64                `json:"avgTtfbMs"`
	LastCancelReason string               `json:"lastCancelReason,omitempty"`
	Producers        []ActiveProducerInfo `json:"producers,omitempty"`
}

type prodCancelState struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	reason string
}

func (s *prodCancelState) Cancel(reason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.reason == "" {
		s.reason = reason
	}
	s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *prodCancelState) Reason() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

type SpatialCache struct {
	pipeline   *Pipeline
	dir        string
	maxBytes   int64
	maxPerUser int
	idleGrace  time.Duration

	mu               sync.Mutex
	entries          map[string]*Entry
	lastCancelReason string

	reqHits   atomic.Uint64
	reqMisses atomic.Uint64
	ttfbCount atomic.Uint64
	ttfbSumMs atomic.Uint64
}

type Entry struct {
	cache    *SpatialCache
	key      string
	base     string
	dataPath string
	metaPath string
	layout   FMP4Layout

	mu           sync.Mutex
	cond         *sync.Cond
	file         *os.File
	closed       bool
	headerDone   bool
	done         []byte
	doneCount    int
	readers      int
	latestReqSeq uint64
	lastAccess   time.Time

	prodActive  bool
	prodGen     uint64
	prodUser    string
	prodStarted time.Time
	prodCurSeg  int
	prodCancel  *prodCancelState
	prodDone    chan struct{}
	prodErr     error
	prodErrGen  uint64
	idleTimer   *time.Timer
}

type spatialDiskEntry struct {
	base     string
	modTime  time.Time
	size     int64
	complete bool
}

func NewSpatialCache(cacheDir string, maxBytes int64, maxPerUser int, idleGrace time.Duration, pipeline *Pipeline) *SpatialCache {
	dir := filepath.Join(cacheDir, "spatial")
	_ = os.MkdirAll(dir, 0o750)
	cleanupStaleSpatialTemps(dir)
	if idleGrace <= 0 {
		idleGrace = 15 * time.Second
	}
	c := &SpatialCache{
		pipeline:   pipeline,
		dir:        dir,
		maxBytes:   maxBytes,
		maxPerUser: maxPerUser,
		idleGrace:  idleGrace,
		entries:    make(map[string]*Entry),
	}
	go c.evictIfNeeded("")
	return c
}

func (c *SpatialCache) setLastCancelReason(reason string) {
	if reason == "" {
		return
	}
	c.mu.Lock()
	c.lastCancelReason = reason
	c.mu.Unlock()
}

func (c *SpatialCache) RecordRequest(hit bool, ttfb time.Duration) {
	if hit {
		c.reqHits.Add(1)
	} else {
		c.reqMisses.Add(1)
	}
	if ttfb >= 0 {
		c.ttfbCount.Add(1)
		c.ttfbSumMs.Add(uint64(ttfb.Milliseconds()))
	}
}

func cleanupStaleSpatialTemps(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if strings.HasSuffix(name, ".meta.tmp") {
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		if strings.HasSuffix(name, ".meta") {
			dataPath := filepath.Join(dir, strings.TrimSuffix(name, ".meta")+".m4a")
			if _, err := os.Stat(dataPath); errors.Is(err, os.ErrNotExist) {
				_ = os.Remove(filepath.Join(dir, name))
			}
		}
	}
}

func spatialCacheBaseName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

func (c *SpatialCache) GetOrCreate(key string, layout FMP4Layout) (*Entry, error) {
	c.mu.Lock()
	if existing, ok := c.entries[key]; ok {
		existing.mu.Lock()
		same := !existing.closed && existing.layout == layout
		if same {
			existing.lastAccess = time.Now()
			existing.mu.Unlock()
			c.mu.Unlock()
			return existing, nil
		}
		if existing.idleTimer != nil {
			existing.idleTimer.Stop()
			existing.idleTimer = nil
		}
		oldCancel := existing.prodCancel
		existing.prodCancel = nil
		existing.prodActive = false
		existing.closed = true
		if existing.file != nil {
			_ = existing.file.Close()
			existing.file = nil
		}
		existing.cond.Broadcast()
		existing.mu.Unlock()
		delete(c.entries, key)
		if oldCancel != nil {
			c.lastCancelReason = "entry_invalidated"
			oldCancel.Cancel("entry_invalidated")
		}
	}

	base := spatialCacheBaseName(key)
	e := &Entry{
		cache:      c,
		key:        key,
		base:       base,
		dataPath:   filepath.Join(c.dir, base+".m4a"),
		metaPath:   filepath.Join(c.dir, base+".meta"),
		layout:     layout,
		done:       make([]byte, (layout.SegCount+7)/8),
		lastAccess: time.Now(),
	}
	e.cond = sync.NewCond(&e.mu)

	if !e.loadFromDiskLocked() {
		if err := os.MkdirAll(c.dir, 0o750); err != nil {
			c.mu.Unlock()
			return nil, err
		}
		f, err := os.OpenFile(e.dataPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			c.mu.Unlock()
			return nil, err
		}
		if err := f.Truncate(layout.Total); err != nil {
			_ = f.Close()
			c.mu.Unlock()
			return nil, err
		}
		_ = f.Close()
		_ = e.saveMetaLocked()
	} else {
		now := time.Now()
		_ = os.Chtimes(e.dataPath, now, now)
	}

	c.entries[key] = e
	c.mu.Unlock()

	go c.evictIfNeeded(key)
	return e, nil
}

func (c *SpatialCache) CancelOthers(user, currentKey string) {
	if user == "" {
		return
	}
	type activeEntry struct {
		entry   *Entry
		started time.Time
	}
	type cancelItem struct {
		state  *prodCancelState
		reason string
	}
	var toCancel []cancelItem
	var activeOthers []activeEntry

	c.mu.Lock()
	for k, e := range c.entries {
		if k == currentKey {
			continue
		}
		e.mu.Lock()
		if !e.prodActive || e.prodCancel == nil {
			e.mu.Unlock()
			continue
		}
		if e.readers == 0 {
			if e.idleTimer != nil {
				e.idleTimer.Stop()
				e.idleTimer = nil
			}
			toCancel = append(toCancel, cancelItem{state: e.prodCancel, reason: "idle_other_song"})
		} else if e.prodUser == user {
			activeOthers = append(activeOthers, activeEntry{entry: e, started: e.prodStarted})
		}
		e.mu.Unlock()
	}
	if c.maxPerUser > 0 {
		for len(activeOthers) >= c.maxPerUser {
			oldestIdx := 0
			for i := 1; i < len(activeOthers); i++ {
				if activeOthers[i].started.Before(activeOthers[oldestIdx].started) {
					oldestIdx = i
				}
			}
			old := activeOthers[oldestIdx].entry
			activeOthers = append(activeOthers[:oldestIdx], activeOthers[oldestIdx+1:]...)
			old.mu.Lock()
			if old.idleTimer != nil {
				old.idleTimer.Stop()
				old.idleTimer = nil
			}
			if old.prodActive && old.prodCancel != nil {
				toCancel = append(toCancel, cancelItem{state: old.prodCancel, reason: "user_limit"})
			}
			old.mu.Unlock()
		}
	}
	if len(toCancel) > 0 {
		c.lastCancelReason = toCancel[len(toCancel)-1].reason
	}
	c.mu.Unlock()

	for _, item := range toCancel {
		item.state.Cancel(item.reason)
	}
}

func (c *SpatialCache) evictIfNeeded(keepKey string) {
	if c.maxBytes <= 0 {
		return
	}
	protected := make(map[string]struct{})
	baseToKey := make(map[string]string)

	c.mu.Lock()
	for k, e := range c.entries {
		baseToKey[e.base] = k
		e.mu.Lock()
		busy := k == keepKey || e.readers > 0 || e.prodActive
		e.mu.Unlock()
		if busy {
			protected[e.base] = struct{}{}
		}
	}
	c.mu.Unlock()
	if keepKey != "" {
		protected[spatialCacheBaseName(keepKey)] = struct{}{}
	}

	dirEntries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	var totalSize int64
	var candidates []spatialDiskEntry
	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".m4a") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		sz := info.Size()
		totalSize += sz
		base := strings.TrimSuffix(de.Name(), ".m4a")
		if _, skip := protected[base]; skip {
			continue
		}
		candidates = append(candidates, spatialDiskEntry{
			base:     base,
			modTime:  info.ModTime(),
			size:     sz,
			complete: isMetaFileComplete(filepath.Join(c.dir, base+".meta")),
		})
	}
	if totalSize <= c.maxBytes {
		return
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].complete != candidates[j].complete {
			return !candidates[i].complete
		}
		return candidates[i].modTime.Before(candidates[j].modTime)
	})
	for _, cand := range candidates {
		if totalSize <= c.maxBytes {
			break
		}
		canDelete := true
		c.mu.Lock()
		if k, ok := baseToKey[cand.base]; ok {
			if e, exists := c.entries[k]; exists {
				e.mu.Lock()
				if e.readers > 0 || e.prodActive {
					canDelete = false
				} else {
					e.closed = true
					if e.file != nil {
						_ = e.file.Close()
						e.file = nil
					}
					e.cond.Broadcast()
					delete(c.entries, k)
				}
				e.mu.Unlock()
			}
		}
		c.mu.Unlock()
		if !canDelete {
			continue
		}
		_ = os.Remove(filepath.Join(c.dir, cand.base+".m4a"))
		_ = os.Remove(filepath.Join(c.dir, cand.base+".meta"))
		_ = os.Remove(filepath.Join(c.dir, cand.base+".meta.tmp"))
		totalSize -= cand.size
	}
}

func isMetaFileComplete(metaPath string) bool {
	data, err := os.ReadFile(metaPath)
	if err != nil || len(data) < spatialCacheMetaHeader {
		return false
	}
	if string(data[0:4]) != spatialCacheMetaMagic || binary.BigEndian.Uint32(data[4:8]) != spatialCacheMetaVer {
		return false
	}
	if data[40] != 1 {
		return false
	}
	segCount := int(binary.BigEndian.Uint64(data[24:32]))
	if segCount <= 0 || len(data) != spatialCacheMetaHeader+(segCount+7)/8 {
		return false
	}
	bitmap := data[41:]
	for i := range segCount {
		if (bitmap[i>>3] & (1 << uint(i&7))) == 0 {
			return false
		}
	}
	return true
}

func (c *SpatialCache) Stats() (int, int64, int) {
	m := c.Metrics()
	return m.Files, m.Bytes, m.Active
}

func (c *SpatialCache) Metrics() SpatialCacheMetrics {
	now := time.Now()
	var producers []ActiveProducerInfo
	c.mu.Lock()
	lastCancel := c.lastCancelReason
	for _, e := range c.entries {
		e.mu.Lock()
		if e.prodActive {
			producers = append(producers, ActiveProducerInfo{
				Key:        e.base,
				User:       e.prodUser,
				CurSeg:     e.prodCurSeg,
				DoneCount:  e.doneCount,
				SegCount:   e.layout.SegCount,
				Readers:    e.readers,
				RunningSec: int64(now.Sub(e.prodStarted).Seconds()),
			})
		}
		e.mu.Unlock()
	}
	c.mu.Unlock()

	var count int
	var totalBytes int64
	if dirEntries, err := os.ReadDir(c.dir); err == nil {
		for _, de := range dirEntries {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".m4a") {
				continue
			}
			if info, err := de.Info(); err == nil {
				count++
				totalBytes += info.Size()
			}
		}
	}

	var avgTTFB int64
	if cnt := c.ttfbCount.Load(); cnt > 0 {
		avgTTFB = int64(c.ttfbSumMs.Load() / cnt)
	}

	return SpatialCacheMetrics{
		Files:            count,
		Bytes:            totalBytes,
		Active:           len(producers),
		Hits:             c.reqHits.Load(),
		Misses:           c.reqMisses.Load(),
		AvgTTFBMs:        avgTTFB,
		LastCancelReason: lastCancel,
		Producers:        producers,
	}
}

func (c *SpatialCache) Close() {
	var cancels []*prodCancelState
	var dones []chan struct{}

	c.mu.Lock()
	for k, e := range c.entries {
		e.mu.Lock()
		if e.idleTimer != nil {
			e.idleTimer.Stop()
			e.idleTimer = nil
		}
		if !e.closed {
			_ = e.saveMetaLocked()
		}
		e.closed = true
		if e.prodActive && e.prodCancel != nil {
			cancels = append(cancels, e.prodCancel)
			if e.prodDone != nil {
				dones = append(dones, e.prodDone)
			}
		}
		e.maybeCloseFileLocked()
		e.cond.Broadcast()
		e.mu.Unlock()
		delete(c.entries, k)
	}
	if len(cancels) > 0 {
		c.lastCancelReason = "shutdown"
	}
	c.mu.Unlock()

	for _, st := range cancels {
		st.Cancel("shutdown")
	}

	if len(dones) > 0 {
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for _, done := range dones {
			select {
			case <-done:
			case <-timer.C:
				return
			}
		}
	}
}

func (e *Entry) Total() int64 {
	return e.layout.Total
}

func (e *Entry) HeaderSize() int64 {
	return e.layout.HeaderSize
}

func (e *Entry) Stride() int64 {
	return e.layout.Stride
}

func (e *Entry) SegCount() int {
	return e.layout.SegCount
}

func (e *Entry) hasSegLocked(idx int) bool {
	if idx < 0 || idx >= e.layout.SegCount {
		return false
	}
	return (e.done[idx>>3] & (1 << uint(idx&7))) != 0
}

func (e *Entry) markSegLocked(idx int) {
	if idx < 0 || idx >= e.layout.SegCount {
		return
	}
	mask := byte(1 << uint(idx&7))
	if (e.done[idx>>3] & mask) == 0 {
		e.done[idx>>3] |= mask
		e.doneCount++
	}
}

func (e *Entry) isCompleteLocked() bool {
	return e.headerDone && e.doneCount >= e.layout.SegCount
}

func (e *Entry) IsComplete() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.isCompleteLocked()
}

func (e *Entry) HasRange(start, end int64) bool {
	if start < 0 || end < start || end >= e.layout.Total {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return false
	}
	if start < e.layout.HeaderSize {
		if !e.headerDone {
			return false
		}
		if end < e.layout.HeaderSize {
			return true
		}
		start = e.layout.HeaderSize
	}
	firstSeg := int((start - e.layout.HeaderSize) / e.layout.Stride)
	lastSeg := int((end - e.layout.HeaderSize) / e.layout.Stride)
	if lastSeg >= e.layout.SegCount {
		lastSeg = e.layout.SegCount - 1
	}
	for s := firstSeg; s <= lastSeg; s++ {
		if !e.hasSegLocked(s) {
			return false
		}
	}
	return true
}

func (e *Entry) OpenCompleteFile() (*os.File, bool) {
	e.mu.Lock()
	complete := !e.closed && e.isCompleteLocked()
	e.mu.Unlock()
	if !complete {
		return nil, false
	}
	f, err := os.Open(e.dataPath)
	if err != nil {
		return nil, false
	}
	info, err := f.Stat()
	if err != nil || info.Size() != e.layout.Total {
		_ = f.Close()
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(e.dataPath, now, now)
	return f, true
}

func (e *Entry) loadFromDiskLocked() bool {
	data, err := os.ReadFile(e.metaPath)
	if err != nil || len(data) != spatialCacheMetaHeader+len(e.done) {
		return false
	}
	if string(data[0:4]) != spatialCacheMetaMagic || binary.BigEndian.Uint32(data[4:8]) != spatialCacheMetaVer {
		return false
	}
	if int64(binary.BigEndian.Uint64(data[8:16])) != e.layout.HeaderSize ||
		int64(binary.BigEndian.Uint64(data[16:24])) != e.layout.Stride ||
		int(binary.BigEndian.Uint64(data[24:32])) != e.layout.SegCount ||
		int64(binary.BigEndian.Uint64(data[32:40])) != e.layout.Total {
		return false
	}
	info, err := os.Stat(e.dataPath)
	if err != nil || info.Size() != e.layout.Total {
		return false
	}
	e.headerDone = data[40] == 1
	copy(e.done, data[41:])
	count := 0
	for i := range e.layout.SegCount {
		if e.hasSegLocked(i) {
			count++
		}
	}
	e.doneCount = count
	return true
}

func (e *Entry) saveMetaLocked() error {
	buf := make([]byte, spatialCacheMetaHeader+len(e.done))
	copy(buf[0:4], spatialCacheMetaMagic)
	binary.BigEndian.PutUint32(buf[4:8], spatialCacheMetaVer)
	binary.BigEndian.PutUint64(buf[8:16], uint64(e.layout.HeaderSize))
	binary.BigEndian.PutUint64(buf[16:24], uint64(e.layout.Stride))
	binary.BigEndian.PutUint64(buf[24:32], uint64(e.layout.SegCount))
	binary.BigEndian.PutUint64(buf[32:40], uint64(e.layout.Total))
	if e.headerDone {
		buf[40] = 1
	}
	copy(buf[41:], e.done)
	tmpPath := e.metaPath + ".tmp"
	if err := os.WriteFile(tmpPath, buf, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, e.metaPath)
}

func (e *Entry) openFileLocked() (bool, error) {
	if e.file != nil {
		return false, nil
	}
	f, err := os.OpenFile(e.dataPath, os.O_RDWR, 0o600)
	if err == nil {
		if info, sErr := f.Stat(); sErr == nil && info.Size() == e.layout.Total {
			e.file = f
			return false, nil
		}
		_ = f.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	e.headerDone = false
	clear(e.done)
	e.doneCount = 0
	if err := os.MkdirAll(filepath.Dir(e.dataPath), 0o750); err != nil {
		return false, err
	}
	f, err = os.OpenFile(e.dataPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	if err := f.Truncate(e.layout.Total); err != nil {
		_ = f.Close()
		return false, err
	}
	e.file = f
	return true, nil
}

func (e *Entry) maybeCloseFileLocked() {
	if e.readers == 0 && !e.prodActive && e.file != nil {
		_ = e.file.Close()
		e.file = nil
	}
}

func (e *Entry) AcquireReader() uint64 {
	e.mu.Lock()
	e.readers++
	e.lastAccess = time.Now()
	e.latestReqSeq++
	reqSeq := e.latestReqSeq
	if e.idleTimer != nil {
		e.idleTimer.Stop()
		e.idleTimer = nil
	}
	e.mu.Unlock()
	return reqSeq
}

func (e *Entry) ReleaseReader() {
	e.mu.Lock()
	if e.readers > 0 {
		e.readers--
	}
	if e.readers == 0 {
		if e.prodActive && e.prodCancel != nil {
			gen := e.prodGen
			if e.idleTimer != nil {
				e.idleTimer.Stop()
			}
			e.idleTimer = time.AfterFunc(e.cache.idleGrace, func() {
				e.cancelProducerIfIdle(gen)
			})
		} else {
			e.maybeCloseFileLocked()
		}
	}
	e.mu.Unlock()
}

func (e *Entry) cancelProducerIfIdle(gen uint64) {
	var st *prodCancelState
	e.mu.Lock()
	if e.readers == 0 && e.prodActive && e.prodGen == gen {
		st = e.prodCancel
		e.idleTimer = nil
	}
	e.mu.Unlock()
	if st != nil {
		e.cache.setLastCancelReason("idle_timeout")
		st.Cancel("idle_timeout")
	}
}

func (e *Entry) startProducerLocked(user string, opts SpatialOptions, startSeg int) error {
	if _, err := e.openFileLocked(); err != nil {
		return err
	}
	oldCancel := e.prodCancel
	prevDone := e.prodDone
	if e.idleTimer != nil {
		e.idleTimer.Stop()
		e.idleTimer = nil
	}

	e.prodGen++
	gen := e.prodGen
	prodCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	cancelState := &prodCancelState{cancel: cancel}
	doneCh := make(chan struct{})

	e.prodActive = true
	e.prodUser = user
	e.prodStarted = time.Now()
	e.prodCurSeg = startSeg
	e.prodCancel = cancelState
	e.prodDone = doneCh
	e.prodErr = nil
	f := e.file

	if oldCancel != nil {
		e.cache.setLastCancelReason("seek_restart")
		oldCancel.Cancel("seek_restart")
	}

	slog.Debug("starting spatial segment producer",
		"key", e.base,
		"startSeg", startSeg,
		"headerDone", e.headerDone,
		"doneCount", e.doneCount,
		"segCount", e.layout.SegCount,
	)
	go e.runProducer(prodCtx, cancelState, gen, user, opts, startSeg, f, prevDone, doneCh)
	return nil
}

func (e *Entry) fillRemainingFree(f *os.File, fromSeg int) {
	if e.layout.Stride <= 0 {
		return
	}
	freeSeg := make([]byte, e.layout.Stride)
	PadSegmentFree(freeSeg, 0)
	for s := fromSeg; s < e.layout.SegCount; s++ {
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return
		}
		already := e.hasSegLocked(s)
		e.mu.Unlock()
		if already {
			continue
		}
		off := e.layout.HeaderSize + int64(s)*e.layout.Stride
		if _, err := f.WriteAt(freeSeg, off); err != nil {
			return
		}
		e.mu.Lock()
		e.markSegLocked(s)
		e.cond.Broadcast()
		e.mu.Unlock()
	}
}

func (e *Entry) runProducer(ctx context.Context, cancelState *prodCancelState, gen uint64, user string, opts SpatialOptions, startSeg int, f *os.File, prevDone <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	defer cancelState.Cancel("done")

	startedAt := time.Now()
	var (
		prevWaitDur    time.Duration
		acquireDur     time.Duration
		firstOutputDur time.Duration
		producedSegs   int
		stopReason     = "completed"
		runErr         error
	)

	defer func() {
		e.mu.Lock()
		shouldSync := e.prodGen == gen && !e.closed && e.isCompleteLocked() && f != nil
		e.mu.Unlock()
		if shouldSync {
			_ = f.Sync()
		}

		var doneCount int
		var complete bool
		e.mu.Lock()
		if e.prodGen == gen {
			e.prodActive = false
			e.prodCancel = nil
			e.prodDone = nil
			if runErr != nil && ctx.Err() == nil {
				e.prodErr = runErr
				e.prodErrGen = gen
			}
			if !e.closed {
				_ = e.saveMetaLocked()
			}
			doneCount = e.doneCount
			complete = e.isCompleteLocked()
			e.maybeCloseFileLocked()
			e.cond.Broadcast()
		} else {
			if !e.closed {
				_ = e.saveMetaLocked()
			}
			doneCount = e.doneCount
			complete = e.isCompleteLocked()
			e.maybeCloseFileLocked()
		}
		e.mu.Unlock()

		reason := cancelState.Reason()
		if reason == "" || reason == "done" {
			if runErr != nil {
				reason = "error"
			} else if ctx.Err() != nil {
				reason = "timeout"
			} else {
				reason = stopReason
			}
		}
		slog.Info("spatial segment producer finished",
			"key", e.base,
			"user", user,
			"startSeg", startSeg,
			"producedSegs", producedSegs,
			"doneCount", doneCount,
			"segCount", e.layout.SegCount,
			"complete", complete,
			"reason", reason,
			"prevWaitMs", prevWaitDur.Milliseconds(),
			"acquireMs", acquireDur.Milliseconds(),
			"firstOutMs", firstOutputDur.Milliseconds(),
			"totalMs", time.Since(startedAt).Milliseconds(),
			"err", runErr,
		)
	}()

	if prevDone != nil {
		prevStart := time.Now()
		select {
		case <-prevDone:
			prevWaitDur = time.Since(prevStart)
		case <-ctx.Done():
			prevWaitDur = time.Since(prevStart)
			return
		}
	}
	if ctx.Err() != nil {
		return
	}

	e.mu.Lock()
	if e.closed || e.prodGen != gen {
		e.mu.Unlock()
		return
	}
	if startSeg < 0 && e.headerDone {
		startSeg = 0
		e.prodCurSeg = 0
	}
	if startSeg >= 0 {
		for startSeg < e.layout.SegCount && e.hasSegLocked(startSeg) {
			startSeg++
		}
		e.prodCurSeg = startSeg
		if startSeg >= e.layout.SegCount {
			stopReason = "already_cached"
			e.mu.Unlock()
			return
		}
	}
	e.mu.Unlock()

	acqStart := time.Now()
	release, err := e.cache.pipeline.Limiter().AcquireWait(ctx, user, spatialAcquireWait)
	acquireDur = time.Since(acqStart)
	if err != nil {
		runErr = err
		return
	}
	defer release()

	runOpts := opts
	if startSeg >= 0 {
		runOpts.SkipHeader = true
		runOpts.StartSec = float64(startSeg) * float64(FMP4FragSamples) / float64(FMP4Timescale)
		runOpts.SeqOffset = uint32(startSeg)
	} else {
		runOpts.SkipHeader = false
		runOpts.StartSec = 0
		runOpts.SeqOffset = 0
	}

	out, err := e.cache.pipeline.TranscodeAudio(ctx, runOpts)
	if err != nil {
		runErr = err
		return
	}
	defer func() { _ = out.Close() }()

	curSeg := startSeg
	if curSeg < 0 {
		hdr := make([]byte, e.layout.HeaderSize)
		if _, err := io.ReadFull(out, hdr); err != nil {
			runErr = err
			return
		}
		if firstOutputDur == 0 {
			firstOutputDur = time.Since(startedAt)
		}
		if _, err := f.WriteAt(hdr, 0); err != nil {
			runErr = err
			return
		}
		e.mu.Lock()
		if e.closed || e.prodGen != gen {
			e.mu.Unlock()
			return
		}
		e.headerDone = true
		e.prodCurSeg = 0
		_ = e.saveMetaLocked()
		e.cond.Broadcast()
		e.mu.Unlock()
		curSeg = 0
	}

	segBuf := make([]byte, e.layout.Stride)
	sinceFlush := 0
	for curSeg < e.layout.SegCount {
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		if e.closed || e.prodGen != gen {
			e.mu.Unlock()
			return
		}
		if e.hasSegLocked(curSeg) {
			stopReason = "hit_cached_seg"
			e.mu.Unlock()
			return
		}
		e.prodCurSeg = curSeg
		e.mu.Unlock()

		n, rErr := io.ReadFull(out, segBuf)
		if rErr != nil {
			if ctx.Err() != nil {
				return
			}
			if rErr == io.EOF || rErr == io.ErrUnexpectedEOF {
				if n == 0 && producedSegs == 0 && curSeg < e.layout.SegCount-4 {
					runErr = io.ErrUnexpectedEOF
					return
				}
				if n > 0 {
					if firstOutputDur == 0 {
						firstOutputDur = time.Since(startedAt)
					}
					PadSegmentFree(segBuf, n)
					off := e.layout.HeaderSize + int64(curSeg)*e.layout.Stride
					if _, wErr := f.WriteAt(segBuf, off); wErr != nil {
						runErr = wErr
						return
					}
					producedSegs++
					e.mu.Lock()
					e.markSegLocked(curSeg)
					curSeg++
					e.prodCurSeg = curSeg
					e.cond.Broadcast()
					e.mu.Unlock()
				}
				e.fillRemainingFree(f, curSeg)
				return
			}
			runErr = rErr
			return
		}

		if firstOutputDur == 0 {
			firstOutputDur = time.Since(startedAt)
		}
		off := e.layout.HeaderSize + int64(curSeg)*e.layout.Stride
		if _, wErr := f.WriteAt(segBuf, off); wErr != nil {
			runErr = wErr
			return
		}
		producedSegs++
		sinceFlush++
		e.mu.Lock()
		e.markSegLocked(curSeg)
		curSeg++
		e.prodCurSeg = curSeg
		if !e.closed && (sinceFlush >= spatialMetaFlushStep || e.isCompleteLocked()) {
			sinceFlush = 0
			_ = e.saveMetaLocked()
		}
		e.cond.Broadcast()
		e.mu.Unlock()
	}
}

func (e *Entry) ReadAt(ctx context.Context, reqSeq uint64, user string, opts SpatialOptions, pos, maxEnd int64, dst []byte) (int, error) {
	if pos >= e.layout.Total || pos > maxEnd || len(dst) == 0 {
		return 0, io.EOF
	}
	stop := context.AfterFunc(ctx, func() {
		e.mu.Lock()
		e.cond.Broadcast()
		e.mu.Unlock()
	})
	defer stop()

	e.mu.Lock()
	lastErrGen := e.prodErrGen
	for {
		if err := ctx.Err(); err != nil {
			e.mu.Unlock()
			return 0, err
		}
		if e.closed {
			e.mu.Unlock()
			return 0, errEntryClosed
		}

		if pos < e.layout.HeaderSize {
			if e.headerDone {
				recreated, err := e.openFileLocked()
				if err != nil {
					e.mu.Unlock()
					return 0, err
				}
				if recreated {
					_ = e.saveMetaLocked()
					continue
				}
				availEnd := e.layout.HeaderSize
				for s := 0; s < e.layout.SegCount && availEnd < maxEnd+1 && availEnd-pos < int64(len(dst)); s++ {
					if !e.hasSegLocked(s) {
						break
					}
					availEnd += e.layout.Stride
				}
				f := e.file
				e.mu.Unlock()
				toRead := min(int64(len(dst)), min(maxEnd+1, availEnd)-pos)
				return f.ReadAt(dst[:toRead], pos)
			}

			waitExisting := e.prodActive && (e.prodCurSeg < 0 || (reqSeq < e.latestReqSeq && e.readers > 1))
			if !waitExisting {
				if e.prodErr != nil && e.prodErrGen != lastErrGen {
					err := e.prodErr
					e.mu.Unlock()
					return 0, err
				}
				if err := e.startProducerLocked(user, opts, -1); err != nil {
					e.mu.Unlock()
					return 0, err
				}
			}
			e.cond.Wait()
			continue
		}

		segIdx := int((pos - e.layout.HeaderSize) / e.layout.Stride)
		if segIdx >= e.layout.SegCount {
			e.mu.Unlock()
			return 0, io.EOF
		}
		if e.hasSegLocked(segIdx) {
			recreated, err := e.openFileLocked()
			if err != nil {
				e.mu.Unlock()
				return 0, err
			}
			if recreated {
				_ = e.saveMetaLocked()
				continue
			}
			availEnd := e.layout.HeaderSize + int64(segIdx+1)*e.layout.Stride
			for s := segIdx + 1; s < e.layout.SegCount && availEnd < maxEnd+1 && availEnd-pos < int64(len(dst)); s++ {
				if !e.hasSegLocked(s) {
					break
				}
				availEnd += e.layout.Stride
			}
			f := e.file
			e.mu.Unlock()
			toRead := min(int64(len(dst)), min(maxEnd+1, availEnd)-pos)
			return f.ReadAt(dst[:toRead], pos)
		}

		waitExisting := false
		if e.prodActive {
			if e.prodCurSeg < 0 && segIdx < spatialDirectSeekMinSegs {
				waitExisting = true
			} else if e.prodCurSeg >= 0 && segIdx >= e.prodCurSeg && segIdx-e.prodCurSeg <= spatialDirectSeekMinSegs {
				waitExisting = true
			} else if reqSeq < e.latestReqSeq && e.readers > 1 {
				waitExisting = true
			}
		}
		if !waitExisting {
			if e.prodErr != nil && e.prodErrGen != lastErrGen {
				err := e.prodErr
				e.mu.Unlock()
				return 0, err
			}
			targetStart := segIdx
			if segIdx == 0 && !e.headerDone {
				targetStart = -1
			}
			if err := e.startProducerLocked(user, opts, targetStart); err != nil {
				e.mu.Unlock()
				return 0, err
			}
		}
		e.cond.Wait()
	}
}
