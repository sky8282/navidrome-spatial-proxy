package main

import (
	"crypto/sha256"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed config.yaml
var defaultConfigYAML []byte

const defaultSpatialMPVArgs = "--ad-joc-output=binaural,--ad-joc-engine=openjoc,--ad-joc-head-track=fixed,--ad-joc-gain-db=6,--ad-joc-rotate-dps=-30,--ad-ac4-output=binaural,--ad-ac4-engine=openjoc,--ad-ac4-head-track=fixed,--ad-ac4-gain-db=6,--ad-ac4-rotate-dps=-30"

type Config struct {
	ConfigPath                 string
	ListenAddr                 string
	UpstreamURL                string
	MusicDir                   string
	CacheDir                   string
	CacheMaxSize               string
	CacheMaxBytes              int64
	MPVPath                    string
	FFmpegPath                 string
	FFprobePath                string
	SpatialOutput              string
	SpatialEngine              string
	SpatialMode                string
	SpatialHRTF                string
	SpatialDialogueEnhancement int
	SpatialMPVArgs             string
	SpatialBitRate             int
	MaxConcurrent              int
	MaxConcurrentPerUser       int
	IdleCancelGrace            time.Duration
	EnableVideo                bool
	NativeClients              []string
	LogLevel                   string
}

func Load() (*Config, error) {
	cfg := &Config{
		ConfigPath:                 "config.yaml",
		ListenAddr:                 ":4534",
		UpstreamURL:                "http://127.0.0.1:4533",
		MusicDir:                   "",
		CacheDir:                   "./cache",
		CacheMaxSize:               "2GB",
		MPVPath:                    "mpv",
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "",
		SpatialOutput:              "binaural",
		SpatialEngine:              "openjoc",
		SpatialMode:                "mid",
		SpatialHRTF:                "",
		SpatialDialogueEnhancement: 0,
		SpatialMPVArgs:             defaultSpatialMPVArgs,
		SpatialBitRate:             256,
		MaxConcurrent:              4,
		MaxConcurrentPerUser:       2,
		IdleCancelGrace:            15 * time.Second,
		EnableVideo:                true,
		LogLevel:                   "info",
	}
	nativeClientsRaw := "feishin,mpv"

	var (
		flagConfigPath      string
		flagListenAddr      string
		flagUpstreamURL     string
		flagMusicDir        string
		flagCacheDir        string
		flagCacheMaxSize    string
		flagMPVPath         string
		flagFFmpegPath      string
		flagFFprobePath     string
		flagSpatialOutput   string
		flagSpatialEngine   string
		flagSpatialMode     string
		flagSpatialHRTF     string
		flagSpatialDialogue int
		flagSpatialMPVArgs  string
		flagSpatialBitRate  int
		flagMaxConcurrent   int
		flagMaxPerUser      int
		flagIdleCancelGrace time.Duration
		flagEnableVideo     bool
		flagNativeClients   string
		flagLogLevel        string
	)

	flag.StringVar(&flagConfigPath, "config", cfg.ConfigPath, "path to config.yaml")
	flag.StringVar(&flagListenAddr, "listen", cfg.ListenAddr, "listen address")
	flag.StringVar(&flagUpstreamURL, "upstream", cfg.UpstreamURL, "upstream Navidrome URL")
	flag.StringVar(&flagMusicDir, "music-dir", cfg.MusicDir, "optional local music directory")
	flag.StringVar(&flagCacheDir, "cache-dir", cfg.CacheDir, "cache directory")
	flag.StringVar(&flagCacheMaxSize, "cache-size", cfg.CacheMaxSize, "max spatial audio cache size")
	flag.StringVar(&flagMPVPath, "mpv", cfg.MPVPath, "mpv binary path")
	flag.StringVar(&flagFFmpegPath, "ffmpeg", cfg.FFmpegPath, "ffmpeg binary path")
	flag.StringVar(&flagFFprobePath, "ffprobe", cfg.FFprobePath, "ffprobe binary path")
	flag.StringVar(&flagSpatialOutput, "spatial-output", cfg.SpatialOutput, "spatial output mode")
	flag.StringVar(&flagSpatialEngine, "spatial-engine", cfg.SpatialEngine, "spatial engine")
	flag.StringVar(&flagSpatialMode, "spatial-mode", cfg.SpatialMode, "spatial render mode")
	flag.StringVar(&flagSpatialHRTF, "spatial-hrtf", cfg.SpatialHRTF, "spatial HRTF path")
	flag.IntVar(&flagSpatialDialogue, "spatial-dialogue", cfg.SpatialDialogueEnhancement, "AC-4 dialogue enhancement")
	flag.StringVar(&flagSpatialMPVArgs, "spatial-mpv-args", cfg.SpatialMPVArgs, "extra comma-separated mpv args")
	flag.IntVar(&flagSpatialBitRate, "spatial-bitrate", cfg.SpatialBitRate, "spatial AAC bitrate in kbps")
	flag.IntVar(&flagMaxConcurrent, "max-concurrent", cfg.MaxConcurrent, "max concurrent transcodes")
	flag.IntVar(&flagMaxPerUser, "max-concurrent-per-user", cfg.MaxConcurrentPerUser, "max concurrent transcodes per user")
	flag.DurationVar(&flagIdleCancelGrace, "idle-grace", cfg.IdleCancelGrace, "idle cancel grace duration")
	flag.BoolVar(&flagEnableVideo, "enable-video", cfg.EnableVideo, "enable m4a video detection and metadata rewrite")
	flag.StringVar(&flagNativeClients, "native-clients", nativeClientsRaw, "comma-separated native spatial client keywords")
	flag.StringVar(&flagLogLevel, "log-level", cfg.LogLevel, "log level")
	flag.Parse()

	setFlags := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	envCfg, hasEnvCfg := os.LookupEnv("NSP_CONFIG")
	if hasEnvCfg && strings.TrimSpace(envCfg) != "" {
		cfg.ConfigPath = strings.TrimSpace(envCfg)
	}
	if setFlags["config"] {
		cfg.ConfigPath = strings.TrimSpace(flagConfigPath)
	}
	explicitConfig := setFlags["config"] || (hasEnvCfg && strings.TrimSpace(envCfg) != "")
	if cfg.ConfigPath != "" {
		if err := loadYAMLConfig(cfg.ConfigPath, explicitConfig, cfg, &nativeClientsRaw); err != nil {
			return nil, err
		}
	}

	cfg.ListenAddr = envString("NSP_LISTEN_ADDR", cfg.ListenAddr)
	cfg.UpstreamURL = envString("NSP_UPSTREAM_URL", cfg.UpstreamURL)
	cfg.MusicDir = envString("NSP_MUSIC_DIR", cfg.MusicDir)
	cfg.CacheDir = envString("NSP_CACHE_DIR", cfg.CacheDir)
	cfg.CacheMaxSize = envString("NSP_CACHE_MAX_SIZE", cfg.CacheMaxSize)
	cfg.MPVPath = envString("NSP_MPV_PATH", cfg.MPVPath)
	cfg.FFmpegPath = envString("NSP_FFMPEG_PATH", cfg.FFmpegPath)
	cfg.FFprobePath = envString("NSP_FFPROBE_PATH", cfg.FFprobePath)
	cfg.SpatialOutput = envString("NSP_SPATIAL_OUTPUT", cfg.SpatialOutput)
	cfg.SpatialEngine = envString("NSP_SPATIAL_ENGINE", cfg.SpatialEngine)
	cfg.SpatialMode = envString("NSP_SPATIAL_MODE", cfg.SpatialMode)
	cfg.SpatialHRTF = envString("NSP_SPATIAL_HRTF", cfg.SpatialHRTF)
	cfg.SpatialDialogueEnhancement = envInt("NSP_SPATIAL_DIALOGUE_ENHANCEMENT", cfg.SpatialDialogueEnhancement)
	cfg.SpatialMPVArgs = envString("NSP_SPATIAL_MPV_ARGS", cfg.SpatialMPVArgs)
	cfg.SpatialBitRate = envInt("NSP_SPATIAL_BITRATE", cfg.SpatialBitRate)
	cfg.MaxConcurrent = envInt("NSP_MAX_CONCURRENT", cfg.MaxConcurrent)
	cfg.MaxConcurrentPerUser = envInt("NSP_MAX_CONCURRENT_PER_USER", cfg.MaxConcurrentPerUser)
	cfg.IdleCancelGrace = envDuration("NSP_IDLE_CANCEL_GRACE", cfg.IdleCancelGrace)
	cfg.EnableVideo = envBool("NSP_ENABLE_VIDEO", cfg.EnableVideo)
	cfg.LogLevel = envString("NSP_LOG_LEVEL", cfg.LogLevel)
	nativeClientsRaw = envString("NSP_NATIVE_CLIENTS", nativeClientsRaw)

	if setFlags["listen"] {
		cfg.ListenAddr = flagListenAddr
	}
	if setFlags["upstream"] {
		cfg.UpstreamURL = flagUpstreamURL
	}
	if setFlags["music-dir"] {
		cfg.MusicDir = flagMusicDir
	}
	if setFlags["cache-dir"] {
		cfg.CacheDir = flagCacheDir
	}
	if setFlags["cache-size"] {
		cfg.CacheMaxSize = flagCacheMaxSize
	}
	if setFlags["mpv"] {
		cfg.MPVPath = flagMPVPath
	}
	if setFlags["ffmpeg"] {
		cfg.FFmpegPath = flagFFmpegPath
	}
	if setFlags["ffprobe"] {
		cfg.FFprobePath = flagFFprobePath
	}
	if setFlags["spatial-output"] {
		cfg.SpatialOutput = flagSpatialOutput
	}
	if setFlags["spatial-engine"] {
		cfg.SpatialEngine = flagSpatialEngine
	}
	if setFlags["spatial-mode"] {
		cfg.SpatialMode = flagSpatialMode
	}
	if setFlags["spatial-hrtf"] {
		cfg.SpatialHRTF = flagSpatialHRTF
	}
	if setFlags["spatial-dialogue"] {
		cfg.SpatialDialogueEnhancement = flagSpatialDialogue
	}
	if setFlags["spatial-mpv-args"] {
		cfg.SpatialMPVArgs = flagSpatialMPVArgs
	}
	if setFlags["spatial-bitrate"] {
		cfg.SpatialBitRate = flagSpatialBitRate
	}
	if setFlags["max-concurrent"] {
		cfg.MaxConcurrent = flagMaxConcurrent
	}
	if setFlags["max-concurrent-per-user"] {
		cfg.MaxConcurrentPerUser = flagMaxPerUser
	}
	if setFlags["idle-grace"] {
		cfg.IdleCancelGrace = flagIdleCancelGrace
	}
	if setFlags["enable-video"] {
		cfg.EnableVideo = flagEnableVideo
	}
	if setFlags["native-clients"] {
		nativeClientsRaw = flagNativeClients
	}
	if setFlags["log-level"] {
		cfg.LogLevel = flagLogLevel
	}

	cfg.UpstreamURL = strings.TrimRight(strings.TrimSpace(cfg.UpstreamURL), "/")
	if cfg.UpstreamURL == "" {
		return nil, errors.New("upstream URL is required")
	}
	u, err := url.Parse(cfg.UpstreamURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream URL: %q", cfg.UpstreamURL)
	}

	cfg.SpatialOutput = normalizeLowerDefault(cfg.SpatialOutput, "binaural")
	cfg.SpatialEngine = normalizeLowerDefault(cfg.SpatialEngine, "openjoc")
	cfg.SpatialMode = normalizeLowerDefault(cfg.SpatialMode, "mid")
	cfg.LogLevel = normalizeLowerDefault(cfg.LogLevel, "info")

	if cfg.SpatialBitRate <= 0 {
		cfg.SpatialBitRate = 256
	}
	if cfg.MaxConcurrent < 0 {
		cfg.MaxConcurrent = 0
	}
	if cfg.MaxConcurrentPerUser < 0 {
		cfg.MaxConcurrentPerUser = 0
	}
	if cfg.IdleCancelGrace <= 0 {
		cfg.IdleCancelGrace = 15 * time.Second
	}

	cfg.CacheMaxBytes = ParseSizeBytes(cfg.CacheMaxSize, 2<<30)
	cfg.NativeClients = parseCSVLower(nativeClientsRaw)

	if strings.TrimSpace(cfg.FFprobePath) == "" {
		cfg.FFprobePath = deriveFFprobePath(cfg.FFmpegPath)
	}
	if strings.TrimSpace(cfg.CacheDir) == "" {
		cfg.CacheDir = "./cache"
	}
	if !filepath.IsAbs(cfg.CacheDir) && cfg.ConfigPath != "" {
		cfg.CacheDir = filepath.Join(filepath.Dir(cfg.ConfigPath), cfg.CacheDir)
	}
	if absCache, err := filepath.Abs(cfg.CacheDir); err == nil {
		cfg.CacheDir = absCache
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o750); err != nil {
		return nil, fmt.Errorf("creating cache directory: %w", err)
	}

	return cfg, nil
}

func (c *Config) ParseMPVArgs() []string {
	var res []string
	for _, part := range strings.Split(c.SpatialMPVArgs, ",") {
		arg := strings.TrimSpace(part)
		if arg == "" || arg == "--" {
			continue
		}
		res = append(res, arg)
	}
	return res
}

func (c *Config) SpatialProfileKey(bitRate int) string {
	return c.SpatialProfileKeyWithRuntime(bitRate, "", "", "", "")
}

func (c *Config) SpatialProfileKeyWithRuntime(bitRate int, hrtfHash, encoder, mpvVer, sourceCodec string) string {
	if bitRate <= 0 {
		bitRate = c.SpatialBitRate
	}
	hrtfPart := "builtin"
	if strings.TrimSpace(c.SpatialHRTF) != "" {
		hrtfPart = filepath.Base(strings.TrimSpace(c.SpatialHRTF))
		if hrtfHash != "" {
			hrtfPart += "." + hrtfHash
		}
	}
	key := fmt.Sprintf("fmp4m4a.%d.%s.%s.%s.%d.%s",
		bitRate, c.SpatialOutput, c.SpatialEngine, c.SpatialMode, c.SpatialDialogueEnhancement, hrtfPart)
	h := sha256.New()
	hasExtra := false
	if args := c.ParseMPVArgs(); len(args) > 0 {
		hasExtra = true
		h.Write([]byte("args:"))
		h.Write([]byte(strings.Join(args, "\x00")))
		h.Write([]byte{0})
	}
	if encoder != "" {
		hasExtra = true
		h.Write([]byte("enc:"))
		h.Write([]byte(encoder))
		h.Write([]byte{0})
	}
	if mpvVer != "" {
		hasExtra = true
		h.Write([]byte("mpv:"))
		h.Write([]byte(mpvVer))
		h.Write([]byte{0})
	}
	if sourceCodec != "" {
		hasExtra = true
		h.Write([]byte("src:"))
		h.Write([]byte(strings.ToLower(strings.TrimSpace(sourceCodec))))
		h.Write([]byte{0})
	}
	if hasExtra {
		key += fmt.Sprintf(".fp.%x", h.Sum(nil)[:8])
	}
	return key
}

func (c *Config) ResolveHRTFPath(mpvBinary string) string {
	hrtf := strings.TrimSpace(c.SpatialHRTF)
	if hrtf == "" || filepath.IsAbs(hrtf) {
		return hrtf
	}
	candidates := []string{hrtf}
	if c.ConfigPath != "" {
		cfgDir := filepath.Dir(c.ConfigPath)
		candidates = append(candidates,
			filepath.Join(cfgDir, hrtf),
			filepath.Join(cfgDir, "hrtf", hrtf),
		)
	}
	if mpvBinary != "" {
		mpvDir := filepath.Dir(mpvBinary)
		candidates = append(candidates,
			filepath.Join(mpvDir, hrtf),
			filepath.Join(mpvDir, "hrtf", hrtf),
		)
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return hrtf
}

func (c *Config) IsNativeClient(client, userAgent string) bool {
	cl := strings.ToLower(strings.TrimSpace(client))
	ua := strings.ToLower(strings.TrimSpace(userAgent))
	for _, kw := range c.NativeClients {
		if kw == "" {
			continue
		}
		if strings.Contains(cl, kw) || strings.Contains(ua, kw) {
			return true
		}
	}
	return false
}

func ParseSizeBytes(raw string, fallback int64) int64 {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" || s == "0" {
		return fallback
	}
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "TIB"):
		mult = 1 << 40
		s = strings.TrimSuffix(s, "TIB")
	case strings.HasSuffix(s, "TB"):
		mult = 1 << 40
		s = strings.TrimSuffix(s, "TB")
	case strings.HasSuffix(s, "T"):
		mult = 1 << 40
		s = strings.TrimSuffix(s, "T")
	case strings.HasSuffix(s, "GIB"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "GIB")
	case strings.HasSuffix(s, "GB"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "GB")
	case strings.HasSuffix(s, "G"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "G")
	case strings.HasSuffix(s, "MIB"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "MIB")
	case strings.HasSuffix(s, "MB"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "MB")
	case strings.HasSuffix(s, "M"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "KIB"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "KIB")
	case strings.HasSuffix(s, "KB"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "KB")
	case strings.HasSuffix(s, "K"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "K")
	case strings.HasSuffix(s, "B"):
		s = strings.TrimSuffix(s, "B")
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || v <= 0 {
		return fallback
	}
	return int64(v * float64(mult))
}

func deriveFFprobePath(ff string) string {
	trimmed := strings.TrimSpace(ff)
	if trimmed == "" {
		return "ffprobe"
	}
	dir := filepath.Dir(trimmed)
	base := filepath.Base(trimmed)
	if !strings.Contains(strings.ToLower(base), "ffmpeg") {
		return "ffprobe"
	}
	replaced := strings.Replace(base, "ffmpeg", "ffprobe", 1)
	if dir == "." {
		return replaced
	}
	return filepath.Join(dir, replaced)
}

func normalizeLowerDefault(v, def string) string {
	s := strings.ToLower(strings.TrimSpace(v))
	if s == "" {
		return def
	}
	return s
}

func parseCSVLower(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		s := strings.ToLower(strings.TrimSpace(p))
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func envString(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil {
			return d
		}
	}
	return def
}

func loadYAMLConfig(path string, required bool, cfg *Config, nativeClientsRaw *string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("reading config file %q: %w", path, err)
		}
		if len(defaultConfigYAML) > 0 {
			if mkErr := os.MkdirAll(filepath.Dir(path), 0o750); mkErr != nil {
				if required {
					return fmt.Errorf("creating config dir for %q: %w", path, mkErr)
				}
				cfg.ConfigPath = ""
				return nil
			}
			if wErr := os.WriteFile(path, defaultConfigYAML, 0o644); wErr != nil {
				if required {
					return fmt.Errorf("writing default config file %q: %w", path, wErr)
				}
				cfg.ConfigPath = ""
				return nil
			}
			data = defaultConfigYAML
		} else {
			if !required {
				cfg.ConfigPath = ""
				return nil
			}
			return fmt.Errorf("reading config file %q: %w", path, err)
		}
	}
	if absPath, aErr := filepath.Abs(path); aErr == nil {
		cfg.ConfigPath = absPath
	}
	scalars, lists := parseSimpleYAML(data)
	applyYAMLConfig(scalars, lists, cfg, nativeClientsRaw)
	return nil
}

func applyYAMLConfig(scalars map[string]string, lists map[string][]string, cfg *Config, nativeClientsRaw *string) {
	if v, ok := scalars["listen_addr"]; ok {
		cfg.ListenAddr = v
	}
	if v, ok := scalars["upstream_url"]; ok {
		cfg.UpstreamURL = v
	}
	if v, ok := scalars["music_dir"]; ok {
		cfg.MusicDir = v
	}
	if v, ok := scalars["cache_dir"]; ok {
		cfg.CacheDir = v
	}
	if v, ok := scalars["cache_max_size"]; ok {
		cfg.CacheMaxSize = v
	}
	if v, ok := scalars["mpv_path"]; ok {
		cfg.MPVPath = v
	}
	if v, ok := scalars["ffmpeg_path"]; ok {
		cfg.FFmpegPath = v
	}
	if v, ok := scalars["ffprobe_path"]; ok {
		cfg.FFprobePath = v
	}
	if v, ok := scalars["spatial_output"]; ok {
		cfg.SpatialOutput = v
	}
	if v, ok := scalars["spatial_engine"]; ok {
		cfg.SpatialEngine = v
	}
	if v, ok := scalars["spatial_mode"]; ok {
		cfg.SpatialMode = v
	}
	if v, ok := scalars["spatial_hrtf"]; ok {
		cfg.SpatialHRTF = v
	}
	if v, ok := scalars["spatial_dialogue_enhancement"]; ok {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.SpatialDialogueEnhancement = n
		}
	}
	if items, ok := lists["spatial_mpv_args"]; ok {
		cfg.SpatialMPVArgs = strings.Join(items, ",")
	} else if v, ok := scalars["spatial_mpv_args"]; ok {
		cfg.SpatialMPVArgs = v
	}
	if v, ok := scalars["spatial_bitrate"]; ok {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.SpatialBitRate = n
		}
	}
	if v, ok := scalars["max_concurrent"]; ok {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.MaxConcurrent = n
		}
	}
	if v, ok := scalars["max_concurrent_per_user"]; ok {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.MaxConcurrentPerUser = n
		}
	}
	if v, ok := scalars["idle_cancel_grace"]; ok {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.IdleCancelGrace = d
		}
	}
	if v, ok := scalars["enable_video"]; ok {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.EnableVideo = b
		}
	}
	if items, ok := lists["native_clients"]; ok {
		*nativeClientsRaw = strings.Join(items, ",")
	} else if v, ok := scalars["native_clients"]; ok {
		*nativeClientsRaw = v
	}
	if v, ok := scalars["log_level"]; ok {
		cfg.LogLevel = v
	}
}

func parseSimpleYAML(data []byte) (map[string]string, map[string][]string) {
	scalars := make(map[string]string)
	lists := make(map[string][]string)
	content := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	lines := strings.Split(content, "\n")
	currentListKey := ""
	for _, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "- ") && currentListKey != "" {
			item := unquoteYAML(stripYAMLComment(strings.TrimSpace(trimmed[2:])))
			if item != "" {
				lists[currentListKey] = append(lists[currentListKey], item)
			}
			continue
		}
		currentListKey = ""
		colon := strings.IndexByte(trimmed, ':')
		if colon <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(trimmed[:colon]))
		val := strings.TrimSpace(trimmed[colon+1:])
		if val == "" {
			currentListKey = key
			delete(lists, key)
			continue
		}
		val = stripYAMLComment(val)
		if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
			lists[key] = parseYAMLFlowList(val[1 : len(val)-1])
			continue
		}
		val = unquoteYAML(val)
		if val == "~" || strings.EqualFold(val, "null") {
			val = ""
		}
		scalars[key] = val
	}
	return scalars, lists
}

func stripYAMLComment(s string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle && (i == 0 || s[i-1] != '\\') {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
		return s[1 : len(s)-1]
	}
	return s
}

func parseYAMLFlowList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		item := unquoteYAML(part)
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}
