package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Auth struct {
	Username      string
	Token         string
	Salt          string
	Password      string
	APIKey        string
	Version       string
	Client        string
	UserAgent     string
	Authorization string
	NDAuth        string
	Cookie        string
}

func ExtractAuth(r *http.Request) Auth {
	q := r.URL.Query()
	return Auth{
		Username:      strings.TrimSpace(q.Get("u")),
		Token:         strings.TrimSpace(q.Get("t")),
		Salt:          strings.TrimSpace(q.Get("s")),
		Password:      q.Get("p"),
		APIKey:        strings.TrimSpace(q.Get("apiKey")),
		Version:       strings.TrimSpace(q.Get("v")),
		Client:        strings.TrimSpace(q.Get("c")),
		UserAgent:     r.UserAgent(),
		Authorization: r.Header.Get("Authorization"),
		NDAuth:        r.Header.Get("X-ND-Authorization"),
		Cookie:        r.Header.Get("Cookie"),
	}
}

func (a Auth) HasSubsonic() bool {
	return a.Username != "" || a.APIKey != ""
}

func (a Auth) HasNative() bool {
	if a.NDAuth != "" {
		return true
	}
	return len(a.Authorization) >= 7 && strings.EqualFold(a.Authorization[:7], "Bearer ")
}

func (a Auth) UserKey() string {
	if a.Username != "" {
		return a.Username
	}
	if a.APIKey != "" {
		return "apikey"
	}
	return "anonymous"
}

func (a Auth) AuthFingerprint() string {
	h := sha256.New()
	for _, s := range []string{a.Username, a.Token, a.Salt, a.Password, a.APIKey, a.Authorization, a.NDAuth, a.Cookie} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func (a Auth) ApplyHeaders(req *http.Request) {
	if a.Authorization != "" {
		req.Header.Set("Authorization", a.Authorization)
	}
	if a.NDAuth != "" {
		req.Header.Set("X-ND-Authorization", a.NDAuth)
	}
	if a.Cookie != "" {
		req.Header.Set("Cookie", a.Cookie)
	}
	if a.UserAgent != "" {
		req.Header.Set("User-Agent", a.UserAgent)
	}
}

func (a Auth) SubsonicQuery(clientOverride string) url.Values {
	q := url.Values{}
	if a.Username != "" {
		q.Set("u", a.Username)
	}
	if a.Token != "" {
		q.Set("t", a.Token)
	}
	if a.Salt != "" {
		q.Set("s", a.Salt)
	}
	if a.Password != "" {
		q.Set("p", a.Password)
	}
	if a.APIKey != "" {
		q.Set("apiKey", a.APIKey)
	}
	ver := a.Version
	if ver == "" {
		ver = "1.16.1"
	}
	q.Set("v", ver)
	cl := clientOverride
	if cl == "" {
		cl = a.Client
	}
	if cl == "" {
		cl = "spatial-proxy"
	}
	q.Set("c", cl)
	return q
}

type SongMeta struct {
	ID           string
	Title        string
	Artist       string
	Album        string
	Suffix       string
	Path         string
	ContentType  string
	Duration     float64
	BitRate      int
	SampleRate   int
	Channels     int
	Size         int64
	IsVideo      bool
	UpdatedAt    string
	LastModified time.Time
}

type SubsonicError struct {
	HTTPStatus int
	Code       int
	Message    string
}

func (e *SubsonicError) Error() string {
	return fmt.Sprintf("upstream error (http=%d code=%d): %s", e.HTTPStatus, e.Code, e.Message)
}

const (
	songMetaCacheTTL = 45 * time.Second
	songMetaCacheMax = 2048
)

type songMetaCacheEntry struct {
	meta      *SongMeta
	expiresAt time.Time
}

type songMetaCall struct {
	done chan struct{}
	meta *SongMeta
	err  error
}

type Client struct {
	baseURL    string
	musicDir   string
	httpClient *http.Client
	metaMu     sync.RWMutex
	metaCache  map[string]songMetaCacheEntry
	inflight   map[string]*songMetaCall
}

func NewClient(baseURL, musicDir string) *Client {
	tr := &http.Transport{
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		baseURL:  strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		musicDir: strings.TrimSpace(musicDir),
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   30 * time.Second,
		},
		metaCache: make(map[string]songMetaCacheEntry),
		inflight:  make(map[string]*songMetaCall),
	}
}

func (c *Client) BaseURL() string {
	return c.baseURL
}

func (c *Client) RawStreamURL(id string, auth Auth) string {
	q := auth.SubsonicQuery("spatial-proxy")
	q.Set("id", id)
	q.Set("format", "raw")
	return c.baseURL + "/rest/stream?" + q.Encode()
}

func openReadableLocalFile(p string) (os.FileInfo, bool) {
	f, err := os.Open(p)
	if err != nil {
		return nil, false
	}
	info, err := f.Stat()
	_ = f.Close()
	if err != nil || info.IsDir() {
		return nil, false
	}
	return info, true
}

func (c *Client) ResolveLocalFileInfo(relPath string) (string, os.FileInfo, bool) {
	if c.musicDir == "" || strings.TrimSpace(relPath) == "" {
		return "", nil, false
	}
	if filepath.IsAbs(relPath) {
		if info, ok := openReadableLocalFile(relPath); ok {
			return relPath, info, true
		}
		return "", nil, false
	}
	base, err := filepath.Abs(c.musicDir)
	if err != nil {
		return "", nil, false
	}
	full := filepath.Clean(filepath.Join(base, filepath.FromSlash(relPath)))
	rel, err := filepath.Rel(base, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", nil, false
	}
	if info, ok := openReadableLocalFile(full); ok {
		return full, info, true
	}
	return "", nil, false
}

func (c *Client) ResolveLocalPath(relPath string) (string, bool) {
	p, _, ok := c.ResolveLocalFileInfo(relPath)
	return p, ok
}

type subsonicGetSongEnvelope struct {
	Response struct {
		Status string `json:"status"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Song *struct {
			ID           string  `json:"id"`
			Title        string  `json:"title"`
			Artist       string  `json:"artist"`
			Album        string  `json:"album"`
			Suffix       string  `json:"suffix"`
			Path         string  `json:"path"`
			ContentType  string  `json:"contentType"`
			Duration     float64 `json:"duration"`
			BitRate      int     `json:"bitRate"`
			SamplingRate int     `json:"samplingRate"`
			ChannelCount int     `json:"channelCount"`
			Size         int64   `json:"size"`
			IsVideo      bool    `json:"isVideo"`
			Created      string  `json:"created"`
			UpdatedAt    string  `json:"updatedAt"`
		} `json:"song"`
	} `json:"subsonic-response"`
}

type nativeSongPayload struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Artist     string  `json:"artist"`
	Album      string  `json:"album"`
	Suffix     string  `json:"suffix"`
	Path       string  `json:"path"`
	Duration   float64 `json:"duration"`
	BitRate    int     `json:"bitRate"`
	SampleRate int     `json:"sampleRate"`
	Channels   int     `json:"channels"`
	Size       int64   `json:"size"`
	UpdatedAt  string  `json:"updatedAt"`
	MediaType  string  `json:"mediaType"`
}

func (c *Client) GetSong(ctx context.Context, id string, auth Auth) (*SongMeta, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("empty song id")
	}
	cacheKey := auth.AuthFingerprint() + "\x00" + id
	now := time.Now()
	c.metaMu.RLock()
	if entry, ok := c.metaCache[cacheKey]; ok && entry.meta != nil && now.Before(entry.expiresAt) {
		cp := *entry.meta
		c.metaMu.RUnlock()
		return &cp, nil
	}
	c.metaMu.RUnlock()

	c.metaMu.Lock()
	if entry, ok := c.metaCache[cacheKey]; ok && entry.meta != nil && now.Before(entry.expiresAt) {
		cp := *entry.meta
		c.metaMu.Unlock()
		return &cp, nil
	}
	if call, ok := c.inflight[cacheKey]; ok {
		c.metaMu.Unlock()
		select {
		case <-call.done:
			if call.err != nil || call.meta == nil {
				return nil, call.err
			}
			cp := *call.meta
			return &cp, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &songMetaCall{done: make(chan struct{})}
	c.inflight[cacheKey] = call
	c.metaMu.Unlock()

	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	var (
		meta *SongMeta
		err  error
	)
	if auth.HasSubsonic() {
		meta, err = c.getSongSubsonic(fetchCtx, id, auth)
	} else if auth.HasNative() {
		meta, err = c.getSongNative(fetchCtx, id, auth)
	} else {
		meta, err = c.getSongSubsonic(fetchCtx, id, auth)
	}

	c.metaMu.Lock()
	call.meta = meta
	call.err = err
	close(call.done)
	delete(c.inflight, cacheKey)
	if err == nil && meta != nil {
		cp := *meta
		doneNow := time.Now()
		if len(c.metaCache) >= songMetaCacheMax {
			for k, v := range c.metaCache {
				if !doneNow.Before(v.expiresAt) {
					delete(c.metaCache, k)
				}
			}
			if len(c.metaCache) >= songMetaCacheMax {
				clear(c.metaCache)
			}
		}
		c.metaCache[cacheKey] = songMetaCacheEntry{
			meta:      &cp,
			expiresAt: doneNow.Add(songMetaCacheTTL),
		}
	}
	c.metaMu.Unlock()

	if err != nil || meta == nil {
		return nil, err
	}
	res := *meta
	return &res, nil
}

func (c *Client) getSongSubsonic(ctx context.Context, id string, auth Auth) (*SongMeta, error) {
	q := auth.SubsonicQuery("spatial-proxy")
	q.Set("id", id)
	q.Set("f", "json")
	endpoint := c.baseURL + "/rest/getSong?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	auth.ApplyHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &SubsonicError{HTTPStatus: resp.StatusCode, Message: strings.TrimSpace(string(body))}
	}

	var env subsonicGetSongEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, err
	}
	if env.Response.Status != "ok" || env.Response.Song == nil {
		code := 0
		msg := "song not found"
		if env.Response.Error != nil {
			code = env.Response.Error.Code
			msg = env.Response.Error.Message
		}
		return nil, &SubsonicError{HTTPStatus: resp.StatusCode, Code: code, Message: msg}
	}

	s := env.Response.Song
	rawTS := s.UpdatedAt
	if rawTS == "" {
		rawTS = s.Created
	}
	normTS, modTime := normalizeMetaTimestamp(rawTS)
	meta := &SongMeta{
		ID:           s.ID,
		Title:        s.Title,
		Artist:       s.Artist,
		Album:        s.Album,
		Suffix:       strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s.Suffix), ".")),
		Path:         s.Path,
		ContentType:  s.ContentType,
		Duration:     s.Duration,
		BitRate:      s.BitRate,
		SampleRate:   s.SamplingRate,
		Channels:     s.ChannelCount,
		Size:         s.Size,
		IsVideo:      s.IsVideo,
		UpdatedAt:    normTS,
		LastModified: modTime,
	}
	return meta, nil
}

func (c *Client) getSongNative(ctx context.Context, id string, auth Auth) (*SongMeta, error) {
	endpoint := c.baseURL + "/api/song/" + url.PathEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	auth.ApplyHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &SubsonicError{HTTPStatus: resp.StatusCode, Message: strings.TrimSpace(string(body))}
	}

	var p nativeSongPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	normTS, modTime := normalizeMetaTimestamp(p.UpdatedAt)
	meta := &SongMeta{
		ID:           p.ID,
		Title:        p.Title,
		Artist:       p.Artist,
		Album:        p.Album,
		Suffix:       strings.ToLower(strings.TrimPrefix(strings.TrimSpace(p.Suffix), ".")),
		Path:         p.Path,
		Duration:     p.Duration,
		BitRate:      p.BitRate,
		SampleRate:   p.SampleRate,
		Channels:     p.Channels,
		Size:         p.Size,
		IsVideo:      strings.EqualFold(p.MediaType, "video"),
		UpdatedAt:    normTS,
		LastModified: modTime,
	}
	return meta, nil
}

func normalizeMetaTimestamp(raw string) (string, time.Time) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Truncate(time.Second).Format(time.RFC3339), t
	}
	return s, time.Time{}
}

func (c *Client) HeadSize(ctx context.Context, rawURL string, auth Auth) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return 0, err
	}
	auth.ApplyHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("upstream HEAD status %d", resp.StatusCode)
	}
	if resp.ContentLength > 0 {
		return resp.ContentLength, nil
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n > 0 {
			return n, nil
		}
	}
	return 0, errors.New("unknown upstream content length")
}

func (c *Client) ReadRange(ctx context.Context, rawURL string, auth Auth, start, end int64) ([]byte, int64, error) {
	if start < 0 || end < start {
		return nil, 0, errors.New("invalid range")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	auth.ApplyHeaders(req)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("upstream range status %d", resp.StatusCode)
	}

	limit := (end - start + 1) + 1024
	if resp.StatusCode == http.StatusOK {
		if start > 0 {
			if _, err := io.CopyN(io.Discard, resp.Body, start); err != nil {
				return nil, 0, err
			}
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, end-start+1))
		return data, resp.ContentLength, err
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, 0, err
	}
	total := parseContentRangeTotal(resp.Header.Get("Content-Range"))
	return data, total, nil
}

func parseContentRangeTotal(hdr string) int64 {
	idx := strings.LastIndex(hdr, "/")
	if idx < 0 || idx+1 >= len(hdr) {
		return 0
	}
	s := strings.TrimSpace(hdr[idx+1:])
	if s == "*" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

type RemoteRangeReader struct {
	ctx    context.Context
	client *Client
	rawURL string
	auth   Auth
	size   int64
}

func (c *Client) NewRangeReader(ctx context.Context, rawURL string, auth Auth, knownSize int64) (*RemoteRangeReader, error) {
	sz := knownSize
	if sz <= 0 {
		var err error
		sz, err = c.HeadSize(ctx, rawURL, auth)
		if err != nil {
			return nil, err
		}
	}
	return &RemoteRangeReader{
		ctx:    ctx,
		client: c,
		rawURL: rawURL,
		auth:   auth,
		size:   sz,
	}, nil
}

func (r *RemoteRangeReader) Size() int64 {
	return r.size
}

func (r *RemoteRangeReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 || off >= r.size {
		return 0, io.EOF
	}
	end := off + int64(len(p)) - 1
	eofAfter := false
	if end >= r.size {
		end = r.size - 1
		eofAfter = true
	}
	data, total, err := r.client.ReadRange(r.ctx, r.rawURL, r.auth, off, end)
	if err != nil {
		return 0, err
	}
	if total > 0 {
		r.size = total
	}
	n := copy(p, data)
	if n < len(p) || eofAfter {
		return n, io.EOF
	}
	return n, nil
}
