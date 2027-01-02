package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Server struct {
	cfg            *Config
	upstream       *Client
	probeCache     *Cache
	pipeline       *Pipeline
	spatialCache   *SpatialCache
	streamClient   *http.Client
	rp             *httputil.ReverseProxy
	startedAt      time.Time
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	closeOnce      sync.Once
}

func NewServer(
	cfg *Config,
	up *Client,
	probeCache *Cache,
	pipeline *Pipeline,
	spatialCache *SpatialCache,
) (*Server, error) {
	targetURL, err := url.Parse(cfg.UpstreamURL)
	if err != nil {
		return nil, err
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())

	s := &Server{
		cfg:          cfg,
		upstream:     up,
		probeCache:   probeCache,
		pipeline:     pipeline,
		spatialCache: spatialCache,
		streamClient: &http.Client{
			Transport: transport,
		},
		startedAt:      time.Now(),
		shutdownCtx:    shutdownCtx,
		shutdownCancel: shutdownCancel,
	}

	rp := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			if pr.In.Header.Get("X-Forwarded-Proto") != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", pr.In.Header.Get("X-Forwarded-Proto"))
			}
			if pr.In.Header.Get("X-Forwarded-Host") != "" {
				pr.Out.Header.Set("X-Forwarded-Host", pr.In.Header.Get("X-Forwarded-Host"))
			}
			if isMetadataRewritePath(pr.In.URL.Path) {
				pr.Out.Header.Del("Accept-Encoding")
				pr.Out.Header.Del("If-None-Match")
				pr.Out.Header.Del("If-Modified-Since")
			}
		},
		ModifyResponse: s.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			slog.Warn("upstream proxy error", "method", r.Method, "path", r.URL.Path, "err", err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	s.rp = rp

	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/spatial/health" {
		s.handleHealth(w, r)
		return
	}

	if strings.HasPrefix(p, "/rest/") {
		endpoint := strings.TrimSuffix(strings.TrimPrefix(p, "/rest/"), ".view")
		switch endpoint {
		case "getTranscodeDecision":
			if s.maybeHandleTranscodeDecision(w, r) {
				return
			}
		case "stream":
			if s.maybeHandleStream(w, r, false) {
				return
			}
		case "getTranscodeStream":
			if s.maybeHandleStream(w, r, true) {
				return
			}
		}
	}

	if p == "/api/events" {
		w.Header().Set("X-Accel-Buffering", "no")
	}

	s.rp.ServeHTTP(w, r)
}

type runtimeStatsPayload struct {
	NumCPU         int    `json:"numCpu"`
	Goroutines     int    `json:"goroutines"`
	HeapAllocBytes uint64 `json:"heapAllocBytes"`
	SysBytes       uint64 `json:"sysBytes"`
}

type cacheStatsPayload struct {
	Files            int                  `json:"files"`
	Bytes            int64                `json:"bytes"`
	Active           int                  `json:"active"`
	Hits             uint64               `json:"hits"`
	Misses           uint64               `json:"misses"`
	HitRate          float64              `json:"hitRate"`
	AvgTTFBMs        int64                `json:"avgTtfbMs"`
	LastCancelReason string               `json:"lastCancelReason,omitempty"`
	Producers        []ActiveProducerInfo `json:"producers,omitempty"`
}

type healthPayload struct {
	Status           string              `json:"status"`
	UptimeSec        int64               `json:"uptimeSec"`
	UpstreamURL      string              `json:"upstreamUrl"`
	MPVAvailable     bool                `json:"mpvAvailable"`
	MPVOpenJOC       bool                `json:"mpvOpenJOC"`
	MPVVersion       string              `json:"mpvVersion,omitempty"`
	MPVPath          string              `json:"mpvPath"`
	FFmpegPath       string              `json:"ffmpegPath"`
	AACEncoder       string              `json:"aacEncoder,omitempty"`
	HRTFHash         string              `json:"hrtfHash,omitempty"`
	SpatialOutput    string              `json:"spatialOutput"`
	SpatialEngine    string              `json:"spatialEngine"`
	SpatialMode      string              `json:"spatialMode"`
	SpatialBitRate   int                 `json:"spatialBitRate"`
	ProfileKey       string              `json:"profileKey"`
	EnableVideo      bool                `json:"enableVideo"`
	ProbeCacheCount  int                 `json:"probeCacheCount"`
	ActiveTranscodes int                 `json:"activeTranscodes"`
	Runtime          runtimeStatsPayload `json:"runtime"`
	SpatialCache     cacheStatsPayload   `json:"spatialCache"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	metrics := s.spatialCache.Metrics()
	var hitRate float64
	if totalReqs := metrics.Hits + metrics.Misses; totalReqs > 0 {
		hitRate = float64(metrics.Hits) / float64(totalReqs)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	payload := healthPayload{
		Status:           "ok",
		UptimeSec:        int64(time.Since(s.startedAt).Seconds()),
		UpstreamURL:      s.upstream.BaseURL(),
		MPVAvailable:     s.pipeline.Available(),
		MPVOpenJOC:       s.pipeline.MPVOpenJOC(),
		MPVVersion:       s.pipeline.MPVVersion(),
		MPVPath:          s.pipeline.MPVPath(),
		FFmpegPath:       s.pipeline.FFmpegPath(),
		AACEncoder:       s.pipeline.AACEncoder(r.Context()),
		HRTFHash:         s.pipeline.HRTFHash(),
		SpatialOutput:    s.cfg.SpatialOutput,
		SpatialEngine:    s.cfg.SpatialEngine,
		SpatialMode:      s.cfg.SpatialMode,
		SpatialBitRate:   s.cfg.SpatialBitRate,
		ProfileKey:       s.pipeline.ProfileKey(r.Context(), s.cfg.SpatialBitRate, ""),
		EnableVideo:      s.cfg.EnableVideo,
		ProbeCacheCount:  s.probeCache.Count(),
		ActiveTranscodes: s.pipeline.Limiter().Active(),
		Runtime: runtimeStatsPayload{
			NumCPU:         runtime.NumCPU(),
			Goroutines:     runtime.NumGoroutine(),
			HeapAllocBytes: ms.HeapAlloc,
			SysBytes:       ms.Sys,
		},
		SpatialCache: cacheStatsPayload{
			Files:            metrics.Files,
			Bytes:            metrics.Bytes,
			Active:           metrics.Active,
			Hits:             metrics.Hits,
			Misses:           metrics.Misses,
			HitRate:          hitRate,
			AvgTTFBMs:        metrics.AvgTTFBMs,
			LastCancelReason: metrics.LastCancelReason,
			Producers:        metrics.Producers,
		},
	}

	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(data)
}

func (s *Server) Context() context.Context {
	return s.shutdownCtx
}

func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.shutdownCancel()
		s.spatialCache.Close()
		s.probeCache.Save()
		s.streamClient.CloseIdleConnections()
	})
}
