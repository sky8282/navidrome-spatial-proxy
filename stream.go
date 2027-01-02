package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func (s *Server) maybeHandleStream(w http.ResponseWriter, r *http.Request, isTranscodeStream bool) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}

	q := r.URL.Query()
	var tokenPayload *transcodeTokenPayload
	if isTranscodeStream {
		if tp, ok := parseTranscodeParams(q.Get("transcodeParams")); ok {
			tokenPayload = tp
		}
	}

	mediaID := ""
	if tokenPayload != nil {
		mediaID = tokenPayload.MediaID
	}
	if mediaID == "" {
		mediaID = strings.TrimSpace(q.Get("mediaId"))
	}
	if mediaID == "" {
		mediaID = strings.TrimSpace(q.Get("id"))
	}
	if mediaID == "" {
		return false
	}

	auth := ExtractAuth(r)
	tGetSong := time.Now()
	meta, err := s.upstream.GetSong(r.Context(), mediaID, auth)
	getSongDur := time.Since(tGetSong)
	if err != nil || meta == nil {
		return false
	}
	if !IsMP4Suffix(meta.Suffix) {
		return false
	}

	tProbe := time.Now()
	res, err := s.probeCache.Probe(r.Context(), meta, auth)
	probeDur := time.Since(tProbe)
	if err != nil || res == nil {
		return false
	}
	if !res.IsSpatial && !res.HasVideo {
		return false
	}

	if res.HasVideo {
		if s.cfg.EnableVideo {
			s.serveRawMedia(w, r, meta, auth, "video/mp4", true)
		} else {
			s.serveRawMedia(w, r, meta, auth, "", false)
		}
		return true
	}

	native := s.cfg.IsNativeClient(auth.Client, auth.UserAgent)
	duration := res.Duration
	if duration <= 0 {
		duration = meta.Duration
	}
	bitRate := s.resolveSpatialBitRate(q.Get("maxBitRate"), tokenPayload)
	offsetSec := parseOffsetSec(q.Get("timeOffset"))

	if res.IsSpatial {
		if native || !s.pipeline.Available() {
			s.serveRawMedia(w, r, meta, auth, "", false)
			return true
		}
		input, localInfo, isLocal := s.resolveMediaInput(meta, auth)
		reqInfo := spatialReqInfo{
			user:       auth.UserKey(),
			client:     auth.Client,
			isLocal:    isLocal,
			getSongDur: getSongDur,
			probeDur:   probeDur,
		}
		s.serveSpatialAudio(w, r, meta, res, auth, input, localInfo, duration, bitRate, offsetSec, reqInfo)
		return true
	}

	return false
}

func (s *Server) resolveSpatialBitRate(maxBitRateRaw string, tp *transcodeTokenPayload) int {
	br := s.cfg.SpatialBitRate
	if br <= 0 {
		br = 256
	}
	if tp != nil && tp.BitRate > 0 {
		br = tp.BitRate
	} else if maxBitRateRaw != "" {
		if v, err := strconv.Atoi(strings.TrimSpace(maxBitRateRaw)); err == nil && v > 0 && v < br {
			br = v
		}
	}
	if br < 64 {
		br = 64
	}
	if br > 512 {
		br = 512
	}
	return br
}

func parseOffsetSec(raw string) float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

type spatialReqInfo struct {
	user       string
	client     string
	isLocal    bool
	getSongDur time.Duration
	probeDur   time.Duration
}

func (s *Server) resolveMediaInput(meta *SongMeta, auth Auth) (string, os.FileInfo, bool) {
	if localPath, info, ok := s.upstream.ResolveLocalFileInfo(meta.Path); ok {
		return localPath, info, true
	}
	return s.upstream.RawStreamURL(meta.ID, auth), nil, false
}

func (s *Server) buildSpatialCacheKey(ctx context.Context, meta *SongMeta, res *Result, localInfo os.FileInfo, bitRate int, duration float64) string {
	profileKey := s.pipeline.ProfileKey(ctx, bitRate, res.AudioCodec)
	size := meta.Size
	modSig := meta.UpdatedAt
	if localInfo != nil {
		size = localInfo.Size()
		modSig = fmt.Sprintf("%s@%d", meta.UpdatedAt, localInfo.ModTime().Unix())
	}
	sr := res.SampleRate
	if sr <= 0 {
		sr = meta.SampleRate
	}
	ch := res.Channels
	if ch <= 0 {
		ch = meta.Channels
	}
	return fmt.Sprintf("%s|%s|%s|%d|%s|%d|%d|%d|%s",
		meta.ID, meta.Path, modSig, size, res.AudioCodec, sr, ch, int64(duration*1000), profileKey)
}

func (s *Server) serveRawMedia(w http.ResponseWriter, r *http.Request, meta *SongMeta, auth Auth, contentTypeOverride string, forceMP4Ext bool) {
	if localPath, ok := s.upstream.ResolveLocalPath(meta.Path); ok {
		f, err := os.Open(localPath)
		if err == nil {
			defer func() { _ = f.Close() }()
			if info, sErr := f.Stat(); sErr == nil && !info.IsDir() {
				if contentTypeOverride != "" {
					w.Header().Set("Content-Type", contentTypeOverride)
				}
				name := meta.Title
				if name == "" {
					name = meta.ID
				}
				if forceMP4Ext {
					name += ".mp4"
				} else if meta.Suffix != "" {
					name += "." + meta.Suffix
				}
				http.ServeContent(w, r, name, info.ModTime(), f)
				return
			}
		}
	}

	rawURL := s.upstream.RawStreamURL(meta.ID, auth)
	req, err := http.NewRequestWithContext(r.Context(), r.Method, rawURL, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	auth.ApplyHeaders(req)
	for _, hdr := range []string{"Range", "If-Range", "If-Modified-Since", "If-None-Match", "Accept"} {
		if v := r.Header.Get(hdr); v != "" {
			req.Header.Set(hdr, v)
		}
	}

	resp, err := s.streamClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	dstHdr := w.Header()
	for k, vals := range resp.Header {
		switch strings.ToLower(k) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers", "transfer-encoding", "upgrade":
			continue
		}
		for _, v := range vals {
			dstHdr.Add(k, v)
		}
	}
	if contentTypeOverride != "" {
		dstHdr.Set("Content-Type", contentTypeOverride)
	}
	if forceMP4Ext {
		if cd := dstHdr.Get("Content-Disposition"); cd != "" {
			dstHdr.Set("Content-Disposition", strings.ReplaceAll(cd, ".m4a", ".mp4"))
		}
	}

	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, resp.Body)
}

func (s *Server) serveSpatialAudio(w http.ResponseWriter, r *http.Request, meta *SongMeta, res *Result, auth Auth, input string, localInfo os.FileInfo, duration float64, bitRate int, offsetSec float64, reqInfo spatialReqInfo) {
	opts := SpatialOptions{
		Input:       input,
		SourceCodec: res.AudioCodec,
		BitRate:     bitRate,
		Duration:    duration,
		StartSec:    offsetSec,
	}

	if offsetSec == 0 && runtime.GOOS != "windows" {
		if layout, ok := CalcFMP4Layout(duration, bitRate); ok {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Type", "audio/mp4")
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", strconv.FormatInt(layout.Total, 10))
				w.Header().Set("X-Accel-Buffering", "no")
				w.WriteHeader(http.StatusOK)
				return
			}

			startedAt := time.Now()
			cacheKey := s.buildSpatialCacheKey(r.Context(), meta, res, localInfo, bitRate, duration)
			entry, err := s.spatialCache.GetOrCreate(cacheKey, layout)
			if err == nil {
				if f, ok := entry.OpenCompleteFile(); ok {
					defer func() { _ = f.Close() }()
					modTime := meta.LastModified
					if info, sErr := f.Stat(); sErr == nil && modTime.IsZero() {
						modTime = info.ModTime()
					}
					ttfb := time.Since(startedAt)
					s.spatialCache.RecordRequest(true, ttfb)
					slog.Info("spatial complete cache hit",
						"id", meta.ID,
						"user", reqInfo.user,
						"client", reqInfo.client,
						"range", r.Header.Get("Range"),
						"local", reqInfo.isLocal,
						"getSongMs", reqInfo.getSongDur.Milliseconds(),
						"probeMs", reqInfo.probeDur.Milliseconds(),
						"ttfbMs", ttfb.Milliseconds(),
					)
					w.Header().Set("Content-Type", "audio/mp4")
					w.Header().Set("Accept-Ranges", "bytes")
					http.ServeContent(w, r, meta.ID+".m4a", modTime, f)
					return
				}

				s.spatialCache.CancelOthers(reqInfo.user, cacheKey)
				s.serveSpatialSegmented(w, r, meta, entry, reqInfo, opts)
				return
			}
			slog.Warn("falling back from spatial segment cache", "id", meta.ID, "err", err)
		}
	}

	s.serveSpatialLiveFallback(w, r, meta, auth, opts)
}

func (s *Server) serveSpatialSegmented(w http.ResponseWriter, r *http.Request, meta *SongMeta, entry *Entry, reqInfo spatialReqInfo, opts SpatialOptions) {
	total := entry.Total()

	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHdr != "" {
		start, end, hasRange, valid := parseSingleRange(rangeHdr, total)
		if !valid {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if hasRange {
			s.serveSpatialSegRange(w, r, meta, entry, reqInfo, opts, start, end)
			return
		}
	}

	s.serveSpatialSegFull(w, r, meta, entry, reqInfo, opts)
}

func (s *Server) serveSpatialSegRange(w http.ResponseWriter, r *http.Request, meta *SongMeta, entry *Entry, reqInfo spatialReqInfo, opts SpatialOptions, start, end int64) {
	total := entry.Total()
	length := end - start + 1

	if total-start <= 256 && !entry.HasRange(start, end) {
		w.Header().Set("Content-Type", "audio/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.CopyN(w, ZeroReader{}, length)
		return
	}

	hit := entry.HasRange(start, end)
	startedAt := time.Now()
	reqSeq := entry.AcquireReader()
	defer entry.ReleaseReader()

	buf := make([]byte, 32*1024)
	nr, rErr := entry.ReadAt(r.Context(), reqSeq, reqInfo.user, opts, start, end, buf)
	if nr == 0 {
		if rErr != nil && rErr != io.EOF {
			if errors.Is(rErr, ErrTooManyTranscodes) {
				w.Header().Set("Retry-After", "2")
				http.Error(w, rErr.Error(), http.StatusServiceUnavailable)
				return
			}
			if !errors.Is(rErr, context.Canceled) {
				slog.Error("error reading spatial segment stream", "id", meta.ID, "err", rErr)
				http.Error(w, rErr.Error(), http.StatusInternalServerError)
			}
			return
		}
	}

	ttfb := time.Since(startedAt)
	s.spatialCache.RecordRequest(hit, ttfb)

	w.Header().Set("Content-Type", "audio/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusPartialContent)

	rc := http.NewResponseController(w)
	var sent int64
	pos := start

	slog.Info("spatial segment range started",
		"id", meta.ID,
		"user", reqInfo.user,
		"client", reqInfo.client,
		"start", start,
		"end", end,
		"total", total,
		"hit", hit,
		"local", reqInfo.isLocal,
		"getSongMs", reqInfo.getSongDur.Milliseconds(),
		"probeMs", reqInfo.probeDur.Milliseconds(),
		"ttfbMs", ttfb.Milliseconds(),
	)

	if nr > 0 {
		toWrite := min(int64(nr), length)
		nw, wErr := w.Write(buf[:toWrite])
		sent += int64(nw)
		pos += int64(nw)
		_ = rc.Flush()
		if wErr != nil {
			return
		}
	}

	eof := rErr == io.EOF
	for sent < length && !eof {
		n, err := entry.ReadAt(r.Context(), reqSeq, reqInfo.user, opts, pos, end, buf)
		if n > 0 {
			toWrite := min(int64(n), length-sent)
			nw, wErr := w.Write(buf[:toWrite])
			sent += int64(nw)
			pos += int64(nw)
			_ = rc.Flush()
			if wErr != nil {
				return
			}
		}
		if err != nil {
			if err == io.EOF {
				eof = true
				break
			}
			if !errors.Is(err, context.Canceled) {
				slog.Error("error streaming spatial segment range", "id", meta.ID, "err", err)
			}
			return
		}
	}

	if sent < length {
		_, _ = WriteMP4FreePadding(w, length-sent)
		_ = rc.Flush()
	}
}

func (s *Server) serveSpatialSegFull(w http.ResponseWriter, r *http.Request, meta *SongMeta, entry *Entry, reqInfo spatialReqInfo, opts SpatialOptions) {
	total := entry.Total()
	end := total - 1

	hit := entry.HasRange(0, end)
	startedAt := time.Now()
	reqSeq := entry.AcquireReader()
	defer entry.ReleaseReader()

	buf := make([]byte, 32*1024)
	nr, rErr := entry.ReadAt(r.Context(), reqSeq, reqInfo.user, opts, 0, end, buf)
	if nr == 0 {
		if rErr != nil && rErr != io.EOF {
			if errors.Is(rErr, ErrTooManyTranscodes) {
				w.Header().Set("Retry-After", "2")
				http.Error(w, rErr.Error(), http.StatusServiceUnavailable)
				return
			}
			if !errors.Is(rErr, context.Canceled) {
				slog.Error("error reading spatial segment stream", "id", meta.ID, "err", rErr)
				http.Error(w, rErr.Error(), http.StatusInternalServerError)
			}
			return
		}
	}

	ttfb := time.Since(startedAt)
	s.spatialCache.RecordRequest(hit, ttfb)

	w.Header().Set("Content-Type", "audio/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	var sent int64
	var pos int64

	slog.Info("spatial segment full stream started",
		"id", meta.ID,
		"user", reqInfo.user,
		"client", reqInfo.client,
		"total", total,
		"hit", hit,
		"local", reqInfo.isLocal,
		"getSongMs", reqInfo.getSongDur.Milliseconds(),
		"probeMs", reqInfo.probeDur.Milliseconds(),
		"ttfbMs", ttfb.Milliseconds(),
	)

	if nr > 0 {
		toWrite := min(int64(nr), total)
		nw, wErr := w.Write(buf[:toWrite])
		sent += int64(nw)
		pos += int64(nw)
		_ = rc.Flush()
		if wErr != nil {
			return
		}
	}

	eof := rErr == io.EOF
	for sent < total && !eof {
		n, err := entry.ReadAt(r.Context(), reqSeq, reqInfo.user, opts, pos, end, buf)
		if n > 0 {
			toWrite := min(int64(n), total-sent)
			nw, wErr := w.Write(buf[:toWrite])
			sent += int64(nw)
			pos += int64(nw)
			_ = rc.Flush()
			if wErr != nil {
				return
			}
		}
		if err != nil {
			if err == io.EOF {
				eof = true
				break
			}
			if !errors.Is(err, context.Canceled) {
				slog.Error("error streaming spatial segment full", "id", meta.ID, "err", err)
			}
			return
		}
	}

	if sent < total {
		_, _ = WriteMP4FreePadding(w, total-sent)
		_ = rc.Flush()
	}
}

func (s *Server) serveSpatialLiveFallback(w http.ResponseWriter, r *http.Request, meta *SongMeta, auth Auth, opts SpatialOptions) {
	remaining := opts.Duration - opts.StartSec
	layout, hasLayout := CalcFMP4Layout(remaining, opts.BitRate)

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "audio/mp4")
		w.Header().Set("X-Accel-Buffering", "no")
		if hasLayout {
			w.Header().Set("Content-Length", strconv.FormatInt(layout.Total, 10))
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	release, err := s.pipeline.Limiter().AcquireWait(r.Context(), auth.UserKey(), spatialAcquireWait)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, ErrTooManyTranscodes) {
			w.Header().Set("Retry-After", "2")
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer release()

	out, err := s.pipeline.TranscodeAudio(r.Context(), opts)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		slog.Error("failed to start live spatial transcode", "id", meta.ID, "err", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() { _ = out.Close() }()

	w.Header().Set("Content-Type", "audio/mp4")
	w.Header().Set("X-Accel-Buffering", "no")
	if hasLayout {
		w.Header().Set("Content-Length", strconv.FormatInt(layout.Total, 10))
	}
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	buf := make([]byte, 32*1024)
	var sent int64
	for {
		n, rErr := out.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if hasLayout && sent+int64(len(chunk)) > layout.Total {
				chunk = chunk[:layout.Total-sent]
			}
			if len(chunk) > 0 {
				nw, wErr := w.Write(chunk)
				sent += int64(nw)
				_ = rc.Flush()
				if wErr != nil {
					return
				}
			}
			if hasLayout && sent >= layout.Total {
				return
			}
		}
		if rErr != nil {
			if rErr == io.EOF {
				break
			}
			return
		}
	}
	if hasLayout && sent < layout.Total {
		_, _ = WriteMP4FreePadding(w, layout.Total-sent)
		_ = rc.Flush()
	}
}

func parseSingleRange(hdr string, total int64) (int64, int64, bool, bool) {
	if total <= 0 {
		return 0, 0, false, false
	}
	s := strings.TrimSpace(hdr)
	if !strings.HasPrefix(strings.ToLower(s), "bytes=") {
		return 0, 0, false, true
	}
	spec := strings.TrimSpace(s[6:])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, false, true
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, false, false
	}
	left := strings.TrimSpace(spec[:dash])
	right := strings.TrimSpace(spec[dash+1:])

	if left == "" {
		suffixLen, err := strconv.ParseInt(right, 10, 64)
		if err != nil || suffixLen <= 0 {
			return 0, 0, false, false
		}
		if suffixLen > total {
			suffixLen = total
		}
		return total - suffixLen, total - 1, true, true
	}

	start, err := strconv.ParseInt(left, 10, 64)
	if err != nil || start < 0 || start >= total {
		return 0, 0, false, false
	}
	if right == "" {
		return start, total - 1, true, true
	}
	end, err := strconv.ParseInt(right, 10, 64)
	if err != nil || end < start {
		return 0, 0, false, false
	}
	if end >= total {
		end = total - 1
	}
	return start, end, true, true
}
