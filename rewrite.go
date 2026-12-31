package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
)

const transcodeParamsPrefix = "nsp."

type transcodeTokenPayload struct {
	MediaID    string `json:"mid"`
	Format     string `json:"f"`
	BitRate    int    `json:"b"`
	Channels   int    `json:"ch"`
	SampleRate int    `json:"sr"`
}

func encodeTranscodeParams(p transcodeTokenPayload) string {
	data, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	return transcodeParamsPrefix + base64.RawURLEncoding.EncodeToString(data)
}

func parseTranscodeParams(raw string) (*transcodeTokenPayload, bool) {
	if !strings.HasPrefix(raw, transcodeParamsPrefix) {
		return nil, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, transcodeParamsPrefix))
	if err != nil {
		return nil, false
	}
	var p transcodeTokenPayload
	if err := json.Unmarshal(decoded, &p); err != nil || p.MediaID == "" {
		return nil, false
	}
	return &p, true
}

type decisionStreamDetails struct {
	Protocol        string `json:"protocol,omitempty" xml:"protocol,attr,omitempty"`
	Container       string `json:"container,omitempty" xml:"container,attr,omitempty"`
	Codec           string `json:"codec,omitempty" xml:"codec,attr,omitempty"`
	AudioChannels   int    `json:"audioChannels,omitempty" xml:"audioChannels,attr,omitempty"`
	AudioBitrate    int    `json:"audioBitrate,omitempty" xml:"audioBitrate,attr,omitempty"`
	AudioSamplerate int    `json:"audioSamplerate,omitempty" xml:"audioSamplerate,attr,omitempty"`
}

type transcodeDecisionBody struct {
	CanDirectPlay   bool                   `json:"canDirectPlay" xml:"canDirectPlay,attr"`
	CanTranscode    bool                   `json:"canTranscode" xml:"canTranscode,attr"`
	TranscodeReason []string               `json:"transcodeReason,omitempty" xml:"transcodeReason,omitempty"`
	ErrorReason     string                 `json:"errorReason,omitempty" xml:"errorReason,attr,omitempty"`
	TranscodeParams string                 `json:"transcodeParams,omitempty" xml:"transcodeParams,attr,omitempty"`
	SourceStream    *decisionStreamDetails `json:"sourceStream,omitempty" xml:"sourceStream,omitempty"`
	TranscodeStream *decisionStreamDetails `json:"transcodeStream,omitempty" xml:"transcodeStream,omitempty"`
}

type subsonicDecisionJSONEnvelope struct {
	Response struct {
		Status            string                 `json:"status"`
		Version           string                 `json:"version"`
		Type              string                 `json:"type"`
		ServerVersion     string                 `json:"serverVersion"`
		OpenSubsonic      bool                   `json:"openSubsonic"`
		TranscodeDecision *transcodeDecisionBody `json:"transcodeDecision"`
	} `json:"subsonic-response"`
}

type subsonicDecisionXMLEnvelope struct {
	XMLName           xml.Name               `xml:"http://subsonic.org/restapi subsonic-response"`
	Status            string                 `xml:"status,attr"`
	Version           string                 `xml:"version,attr"`
	Type              string                 `xml:"type,attr"`
	ServerVersion     string                 `xml:"serverVersion,attr"`
	OpenSubsonic      bool                   `xml:"openSubsonic,attr"`
	TranscodeDecision *transcodeDecisionBody `xml:"transcodeDecision"`
}

func (s *Server) maybeHandleTranscodeDecision(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	mediaType := strings.ToLower(strings.TrimSpace(q.Get("mediaType")))
	if mediaType != "" && mediaType != "song" {
		return false
	}
	mediaID := strings.TrimSpace(q.Get("mediaId"))
	if mediaID == "" {
		mediaID = strings.TrimSpace(q.Get("id"))
	}
	if mediaID == "" {
		return false
	}

	auth := ExtractAuth(r)
	meta, err := s.upstream.GetSong(r.Context(), mediaID, auth)
	if err != nil || meta == nil {
		return false
	}
	if !IsMP4Suffix(meta.Suffix) {
		return false
	}

	res, err := s.probeCache.Probe(r.Context(), meta, auth)
	if err != nil || res == nil {
		return false
	}
	if !res.IsSpatial && !res.HasVideo {
		return false
	}

	native := s.cfg.IsNativeClient(auth.Client, auth.UserAgent)
	srcContainer := strings.ToLower(meta.Suffix)
	if s.cfg.EnableVideo && res.HasVideo {
		srcContainer = "mp4"
	}
	srcCodec := res.AudioCodec
	if srcCodec == "" && res.HasVideo {
		srcCodec = res.VideoCodec
	}
	channels := res.Channels
	if channels <= 0 {
		channels = meta.Channels
	}
	sampleRate := res.SampleRate
	if sampleRate <= 0 {
		sampleRate = meta.SampleRate
	}
	if sampleRate <= 0 {
		sampleRate = 48000
	}

	decision := &transcodeDecisionBody{
		SourceStream: &decisionStreamDetails{
			Protocol:        "http",
			Container:       srcContainer,
			Codec:           srcCodec,
			AudioChannels:   channels,
			AudioBitrate:    meta.BitRate,
			AudioSamplerate: sampleRate,
		},
	}

	bitRate := s.cfg.SpatialBitRate
	if bitRate <= 0 {
		bitRate = 256
	}

	switch {
	case native || res.HasVideo:
		decision.CanDirectPlay = true
		decision.CanTranscode = false
	case res.IsSpatial:
		if s.pipeline.Available() {
			decision.CanDirectPlay = false
			decision.CanTranscode = true
			decision.TranscodeReason = []string{"spatial audio transcoded by mpv"}
			decision.TranscodeParams = encodeTranscodeParams(transcodeTokenPayload{
				MediaID:    meta.ID,
				Format:     "aac",
				BitRate:    bitRate,
				Channels:   2,
				SampleRate: 48000,
			})
			decision.TranscodeStream = &decisionStreamDetails{
				Protocol:        "http",
				Container:       "mp4",
				Codec:           "aac",
				AudioChannels:   2,
				AudioBitrate:    bitRate,
				AudioSamplerate: 48000,
			}
		} else {
			decision.CanDirectPlay = true
			decision.CanTranscode = false
		}
	default:
		return false
	}

	s.writeTranscodeDecision(w, q.Get("f"), decision)
	return true
}

func (s *Server) writeTranscodeDecision(w http.ResponseWriter, format string, decision *transcodeDecisionBody) {
	if strings.EqualFold(strings.TrimSpace(format), "xml") || strings.TrimSpace(format) == "" {
		env := subsonicDecisionXMLEnvelope{
			Status:            "ok",
			Version:           "1.16.1",
			Type:              "navidrome",
			ServerVersion:     "spatial-proxy",
			OpenSubsonic:      true,
			TranscodeDecision: decision,
		}
		out, err := xml.Marshal(env)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		body := append([]byte(xml.Header), out...)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}

	var env subsonicDecisionJSONEnvelope
	env.Response.Status = "ok"
	env.Response.Version = "1.16.1"
	env.Response.Type = "navidrome"
	env.Response.ServerVersion = "spatial-proxy"
	env.Response.OpenSubsonic = true
	env.Response.TranscodeDecision = decision

	body, err := json.Marshal(env)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func isMetadataRewritePath(p string) bool {
	if p == "/api/song" || strings.HasPrefix(p, "/api/song/") || p == "/api/queue" {
		return true
	}
	if strings.HasPrefix(p, "/api/playlist/") && strings.HasSuffix(p, "/tracks") {
		return true
	}
	if !strings.HasPrefix(p, "/rest/") {
		return false
	}
	name := strings.TrimSuffix(strings.TrimPrefix(p, "/rest/"), ".view")
	switch name {
	case "stream", "download", "getCoverArt", "getAvatar",
		"getTranscodeStream", "getTranscodeDecision",
		"scrobble", "reportPlayback", "ping",
		"getLyrics", "getLyricsBySongId":
		return false
	default:
		return true
	}
}

func (s *Server) modifyResponse(resp *http.Response) error {
	if resp == nil || resp.Request == nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	if !isMetadataRewritePath(resp.Request.URL.Path) {
		return nil
	}
	if resp.Header.Get("Content-Encoding") != "" {
		return nil
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	isJSON := strings.Contains(ct, "json")
	isXML := strings.Contains(ct, "xml") && strings.HasPrefix(resp.Request.URL.Path, "/rest/")
	if !isJSON && !isXML {
		return nil
	}

	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return err
	}

	auth := ExtractAuth(resp.Request)
	isNative := strings.HasPrefix(resp.Request.URL.Path, "/api/")

	var updated []byte
	var changed bool
	var warmed bool
	if isJSON {
		updated, changed, warmed = s.rewriteJSONPayload(raw, isNative, auth)
	} else {
		updated, changed, warmed = s.rewriteSubsonicXMLPayload(raw, auth)
	}
	if !changed {
		updated = raw
	}

	resp.Body = io.NopCloser(bytes.NewReader(updated))
	resp.ContentLength = int64(len(updated))
	resp.Header.Set("Content-Length", strconv.Itoa(len(updated)))
	if changed || warmed {
		resp.Header.Del("ETag")
		resp.Header.Del("Last-Modified")
	}
	if warmed {
		resp.Header.Set("Cache-Control", "no-cache")
	}
	return nil
}

func (s *Server) rewriteJSONPayload(raw []byte, isNative bool, auth Auth) ([]byte, bool, bool) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, false, false
	}
	changed, warmed := s.walkJSON(root, isNative, auth)
	if !changed {
		return nil, false, warmed
	}
	out, err := json.Marshal(root)
	if err != nil {
		return nil, false, warmed
	}
	return out, true, warmed
}

func (s *Server) walkJSON(node any, isNative bool, auth Auth) (bool, bool) {
	changed := false
	warmed := false
	switch v := node.(type) {
	case map[string]any:
		c, w := s.rewriteSongMap(v, isNative, auth)
		if c {
			changed = true
		}
		if w {
			warmed = true
		}
		for _, child := range v {
			switch child.(type) {
			case map[string]any, []any:
				cc, cw := s.walkJSON(child, isNative, auth)
				if cc {
					changed = true
				}
				if cw {
					warmed = true
				}
			}
		}
	case []any:
		for _, item := range v {
			ic, iw := s.walkJSON(item, isNative, auth)
			if ic {
				changed = true
			}
			if iw {
				warmed = true
			}
		}
	}
	return changed, warmed
}

func (s *Server) rewriteSongMap(m map[string]any, isNative bool, auth Auth) (bool, bool) {
	if _, hasSongCount := m["songCount"]; hasSongCount {
		return false, false
	}
	if isDir, ok := m["isDir"].(bool); ok && isDir {
		return false, false
	}
	suffix := asString(m["suffix"])
	if !IsMP4Suffix(suffix) {
		return false, false
	}

	id := asString(m["id"])
	if isNative {
		if mfID := asString(m["mediaFileId"]); mfID != "" {
			id = mfID
		}
	}
	if id == "" {
		return false, false
	}

	_, hasPath := m["path"]
	_, hasCT := m["contentType"]
	_, hasMediaType := m["mediaType"]
	_, hasBitRate := m["bitRate"]
	if !hasPath && !hasCT && !hasMediaType && !hasBitRate {
		return false, false
	}

	res, ok := s.probeCache.GetCached(id)
	if !ok {
		updatedAt := asString(m["updatedAt"])
		if updatedAt == "" {
			updatedAt = asString(m["created"])
		}
		s.probeCache.WarmAsync(&SongMeta{
			ID:        id,
			Suffix:    suffix,
			Path:      asString(m["path"]),
			Size:      asInt64(m["size"]),
			Duration:  asFloat64(m["duration"]),
			UpdatedAt: updatedAt,
		}, auth)
		return false, true
	}

	changed := false
	if s.cfg.EnableVideo && res.HasVideo {
		if isNative {
			if asString(m["mediaType"]) != "video" {
				m["mediaType"] = "video"
				changed = true
			}
			if !strings.EqualFold(suffix, "mp4") {
				m["suffix"] = "mp4"
				changed = true
			}
		} else {
			if b, ok := m["isVideo"].(bool); !ok || !b {
				m["isVideo"] = true
				changed = true
			}
			if asString(m["contentType"]) != "video/mp4" {
				m["contentType"] = "video/mp4"
				changed = true
			}
			if !strings.EqualFold(suffix, "mp4") {
				m["suffix"] = "mp4"
				changed = true
			}
		}
	}

	if res.Duration > 0 && asFloat64(m["duration"]) <= 0 {
		if isNative {
			m["duration"] = res.Duration
		} else {
			m["duration"] = int(math.Round(res.Duration))
		}
		changed = true
	}

	return changed, false
}

func (s *Server) rewriteSubsonicXMLPayload(raw []byte, auth Auth) ([]byte, bool, bool) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var out bytes.Buffer
	enc := xml.NewEncoder(&out)
	changed := false
	warmed := false
	defaultNS := ""

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false, warmed
		}
		switch t := tok.(type) {
		case xml.StartElement:
			se := t.Copy()
			if defaultNS == "" {
				for _, a := range se.Attr {
					if a.Name.Space == "" && a.Name.Local == "xmlns" {
						defaultNS = a.Value
						break
					}
				}
			} else if se.Name.Space == defaultNS {
				se.Name.Space = ""
			}
			if se.Name.Local == "song" || se.Name.Local == "child" || se.Name.Local == "entry" {
				c, w := s.rewriteXMLAttrs(&se.Attr, auth)
				if c {
					changed = true
				}
				if w {
					warmed = true
				}
			}
			if err := enc.EncodeToken(se); err != nil {
				return nil, false, warmed
			}
		case xml.EndElement:
			ee := t
			if defaultNS != "" && ee.Name.Space == defaultNS {
				ee.Name.Space = ""
			}
			if err := enc.EncodeToken(ee); err != nil {
				return nil, false, warmed
			}
		default:
			if err := enc.EncodeToken(tok); err != nil {
				return nil, false, warmed
			}
		}
	}
	if !changed {
		return nil, false, warmed
	}
	if err := enc.Flush(); err != nil {
		return nil, false, warmed
	}
	return out.Bytes(), true, warmed
}

func (s *Server) rewriteXMLAttrs(attrs *[]xml.Attr, auth Auth) (bool, bool) {
	if getXMLAttr(*attrs, "isDir") == "true" {
		return false, false
	}
	suffix := getXMLAttr(*attrs, "suffix")
	if !IsMP4Suffix(suffix) {
		return false, false
	}
	id := getXMLAttr(*attrs, "id")
	if id == "" {
		return false, false
	}

	res, ok := s.probeCache.GetCached(id)
	if !ok {
		size, _ := strconv.ParseInt(getXMLAttr(*attrs, "size"), 10, 64)
		dur, _ := strconv.ParseFloat(getXMLAttr(*attrs, "duration"), 64)
		s.probeCache.WarmAsync(&SongMeta{
			ID:        id,
			Suffix:    suffix,
			Path:      getXMLAttr(*attrs, "path"),
			Size:      size,
			Duration:  dur,
			UpdatedAt: getXMLAttr(*attrs, "created"),
		}, auth)
		return false, true
	}

	changed := false
	if s.cfg.EnableVideo && res.HasVideo {
		if setXMLAttr(attrs, "isVideo", "true") {
			changed = true
		}
		if setXMLAttr(attrs, "contentType", "video/mp4") {
			changed = true
		}
		if setXMLAttr(attrs, "suffix", "mp4") {
			changed = true
		}
	}
	if res.Duration > 0 {
		durVal, _ := strconv.ParseFloat(getXMLAttr(*attrs, "duration"), 64)
		if durVal <= 0 {
			if setXMLAttr(attrs, "duration", strconv.Itoa(int(math.Round(res.Duration)))) {
				changed = true
			}
		}
	}
	return changed, false
}

func getXMLAttr(attrs []xml.Attr, name string) string {
	for _, a := range attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func setXMLAttr(attrs *[]xml.Attr, name, value string) bool {
	for i := range *attrs {
		if (*attrs)[i].Name.Local == name {
			if (*attrs)[i].Value == value {
				return false
			}
			(*attrs)[i].Value = value
			return true
		}
	}
	*attrs = append(*attrs, xml.Attr{Name: xml.Name{Local: name}, Value: value})
	return true
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asFloat64(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	default:
		return 0
	}
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	case json.Number:
		i, _ := n.Int64()
		return i
	default:
		return 0
	}
}
