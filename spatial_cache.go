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
	"time"
)

const (
	spatialCacheMetaMagic    = "NSPC"
	spatialCacheMetaVer      = uint32(1)
	spatialCacheMetaHeader   = 41
	spatialMetaFlushStep     = 8
	spatialDirectSeekMinSegs = 6
)

var errEntryClosed = errors.New("spatial cache entry invalidated")

type SpatialCache struct {
	pipeline   *Pipeline
	dir        string
	maxBytes   int64
	maxPerUser int
	idleGrace  time.Duration

	mu      sync.Mutex
	entries map[string]*Entry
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
	prodCancel  context.CancelFunc
	prodDone    chan struct{}
	prodErr     error
	prodErrGen  uint64
	idleTimer   *time.Timer
}

type spatialDiskEntry struct {
	base    string
	modTime time.Time
	size    int64
}

func NewSpatialCache(cacheDir string, maxBytes int64, maxPerUser int, idleGrace time.Duration, pipeline *Pipeline) *SpatialCache {
	dir := filepath.Join(cacheDir, "spatial")
	_ = os.MkdirAll(dir, 0o750)
	cleanupStaleSpatialTemps(dir)
	if idleGrace <= 0 {
		idleGrace = 2 * time.Second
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
			oldCancel()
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
	var toCancel []context.CancelFunc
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
			toCancel = append(toCancel, e.prodCancel)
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
				toCancel = append(toCancel, old.prodCancel)
			}
			old.mu.Unlock()
		}
	}
	c.mu.Unlock()

	for _, cancel := range toCancel {
		cancel()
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
			base:    base,
			modTime: info.ModTime(),
			size:    sz,
		})
	}
	if totalSize <= c.maxBytes {
		return
	}
	sort.Slice(candidates, func(i, j int) bool {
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

func (c *SpatialCache) Stats() (int, int64, int) {
	c.mu.Lock()
	var active int
	for _, e := range c.entries {
		e.mu.Lock()
		if e.prodActive {
			active++
		}
		e.mu.Unlock()
	}
	c.mu.Unlock()

	dirEntries, err := os.ReadDir(c.dir)
	if err != nil {
		return 0, 0, active
	}
	var count int
	var totalBytes int64
	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".m4a") {
			continue
		}
		if info, err := de.Info(); err == nil {
			count++
			totalBytes += info.Size()
		}
	}
	return count, totalBytes, active
}

func (c *SpatialCache) Close() {
	var cancels []context.CancelFunc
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
	c.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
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
	var cancel context.CancelFunc
	e.mu.Lock()
	if e.readers == 0 && e.prodActive && e.prodGen == gen {
		cancel = e.prodCancel
		e.idleTimer = nil
	}
	e.mu.Unlock()
	if cancel != nil {
		cancel()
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
	doneCh := make(chan struct{})

	e.prodActive = true
	e.prodUser = user
	e.prodStarted = time.Now()
	e.prodCurSeg = startSeg
	e.prodCancel = cancel
	e.prodDone = doneCh
	e.prodErr = nil
	f := e.file

	if oldCancel != nil {
		oldCancel()
	}

	slog.Debug("starting spatial segment producer",
		"key", e.base,
		"startSeg", startSeg,
		"headerDone", e.headerDone,
		"doneCount", e.doneCount,
		"segCount", e.layout.SegCount,
	)
	go e.runProducer(prodCtx, cancel, gen, user, opts, startSeg, f, prevDone, doneCh)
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

func (e *Entry) runProducer(ctx context.Context, cancel context.CancelFunc, gen uint64, user string, opts SpatialOptions, startSeg int, f *os.File, prevDone <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	defer cancel()

	var runErr error
	defer func() {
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
				if e.isCompleteLocked() {
					slog.Debug("spatial segment cache completed", "key", e.base, "segCount", e.layout.SegCount, "total", e.layout.Total)
				}
			}
			e.maybeCloseFileLocked()
			e.cond.Broadcast()
		} else {
			if !e.closed {
				_ = e.saveMetaLocked()
			}
			e.maybeCloseFileLocked()
		}
		e.mu.Unlock()
	}()

	if prevDone != nil {
		select {
		case <-prevDone:
		case <-ctx.Done():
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
			e.mu.Unlock()
			return
		}
	}
	e.mu.Unlock()

	release, err := e.cache.pipeline.Limiter().Acquire(user)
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
	producedSegs := 0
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
			doneCount := e.doneCount
			e.mu.Unlock()
			slog.Debug("stopping spatial segment producer at cached segment",
				"key", e.base,
				"stopSeg", curSeg,
				"doneCount", doneCount,
				"segCount", e.layout.SegCount,
			)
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
					PadSegmentFree(segBuf, n)
					off := e.layout.HeaderSize + int64(curSeg)*e.layout.Stride
					if _, wErr := f.WriteAt(segBuf, off); wErr != nil {
						runErr = wErr
						return
					}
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

			waitExisting := e.prodActive && (e.prodCurSeg < 0 || reqSeq < e.latestReqSeq)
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
			} else if reqSeq < e.latestReqSeq {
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
