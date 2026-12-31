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

type cacheStatsPayload struct {
	Files  int   `json:"files"`
	Bytes  int64 `json:"bytes"`
	Active int   `json:"active"`
}

type healthPayload struct {
	Status           string            `json:"status"`
	UptimeSec        int64             `json:"uptimeSec"`
	UpstreamURL      string            `json:"upstreamUrl"`
	MPVAvailable     bool              `json:"mpvAvailable"`
	MPVOpenJOC       bool              `json:"mpvOpenJOC"`
	MPVVersion       string            `json:"mpvVersion,omitempty"`
	MPVPath          string            `json:"mpvPath"`
	FFmpegPath       string            `json:"ffmpegPath"`
	SpatialOutput    string            `json:"spatialOutput"`
	SpatialEngine    string            `json:"spatialEngine"`
	SpatialMode      string            `json:"spatialMode"`
	SpatialBitRate   int               `json:"spatialBitRate"`
	ProfileKey       string            `json:"profileKey"`
	EnableVideo      bool              `json:"enableVideo"`
	ProbeCacheCount  int               `json:"probeCacheCount"`
	ActiveTranscodes int               `json:"activeTranscodes"`
	SpatialCache     cacheStatsPayload `json:"spatialCache"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	sFiles, sBytes, sActive := s.spatialCache.Stats()

	payload := healthPayload{
		Status:           "ok",
		UptimeSec:        int64(time.Since(s.startedAt).Seconds()),
		UpstreamURL:      s.upstream.BaseURL(),
		MPVAvailable:     s.pipeline.Available(),
		MPVOpenJOC:       s.pipeline.MPVOpenJOC(),
		MPVVersion:       s.pipeline.MPVVersion(),
		MPVPath:          s.pipeline.MPVPath(),
		FFmpegPath:       s.pipeline.FFmpegPath(),
		SpatialOutput:    s.cfg.SpatialOutput,
		SpatialEngine:    s.cfg.SpatialEngine,
		SpatialMode:      s.cfg.SpatialMode,
		SpatialBitRate:   s.cfg.SpatialBitRate,
		ProfileKey:       s.cfg.SpatialProfileKey(s.cfg.SpatialBitRate),
		EnableVideo:      s.cfg.EnableVideo,
		ProbeCacheCount:  s.probeCache.Count(),
		ActiveTranscodes: s.pipeline.Limiter().Active(),
		SpatialCache: cacheStatsPayload{
			Files:  sFiles,
			Bytes:  sBytes,
			Active: sActive,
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
