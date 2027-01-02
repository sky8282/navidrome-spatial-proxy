package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	SpatialPCMSampleRate    = 48000
	SpatialPCMBytesPerFrame = 8
	spatialPreRollSec       = 0.256
)

var ErrTooManyTranscodes = errors.New("concurrent transcode limit reached")

type SpatialOptions struct {
	Input       string
	SourceCodec string
	BitRate     int
	Duration    float64
	StartSec    float64
	SkipHeader  bool
	SeqOffset   uint32
}

type Limiter struct {
	mu           sync.Mutex
	maxGlobal    int
	maxPerUser   int
	activeGlobal int
	activeByUser map[string]int
	notify       chan struct{}
}

func NewLimiter(maxGlobal, maxPerUser int) *Limiter {
	return &Limiter{
		maxGlobal:    maxGlobal,
		maxPerUser:   maxPerUser,
		activeByUser: make(map[string]int),
		notify:       make(chan struct{}),
	}
}

func (l *Limiter) Enabled() bool {
	return l.maxGlobal > 0 || l.maxPerUser > 0
}

func (l *Limiter) tryAcquireLocked(user string) (func(), bool) {
	if l.maxGlobal > 0 && l.activeGlobal >= l.maxGlobal {
		return nil, false
	}
	if user != "" && l.maxPerUser > 0 && l.activeByUser[user] >= l.maxPerUser {
		return nil, false
	}
	l.activeGlobal++
	if user != "" {
		l.activeByUser[user]++
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if l.activeGlobal > 0 {
				l.activeGlobal--
			}
			if user != "" {
				if n := l.activeByUser[user] - 1; n <= 0 {
					delete(l.activeByUser, user)
				} else {
					l.activeByUser[user] = n
				}
			}
			close(l.notify)
			l.notify = make(chan struct{})
			l.mu.Unlock()
		})
	}, true
}

func (l *Limiter) Acquire(user string) (func(), error) {
	return l.AcquireWait(context.Background(), user, 0)
}

func (l *Limiter) AcquireWait(ctx context.Context, user string, maxWait time.Duration) (func(), error) {
	if !l.Enabled() {
		return func() {}, nil
	}
	l.mu.Lock()
	if release, ok := l.tryAcquireLocked(user); ok {
		l.mu.Unlock()
		return release, nil
	}
	if maxWait <= 0 {
		l.mu.Unlock()
		return nil, ErrTooManyTranscodes
	}
	ch := l.notify
	l.mu.Unlock()

	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	for {
		select {
		case <-ch:
			l.mu.Lock()
			if release, ok := l.tryAcquireLocked(user); ok {
				l.mu.Unlock()
				return release, nil
			}
			ch = l.notify
			l.mu.Unlock()
		case <-timer.C:
			return nil, ErrTooManyTranscodes
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (l *Limiter) Active() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.activeGlobal
}

type Pipeline struct {
	cfg        *Config
	mpvPath    string
	mpvVersion string
	mpvOpenJOC bool
	ffmpegPath string
	hrtfHash   string
	aacEncoder string
	encOnce    sync.Once
	limiter    *Limiter
}

func NewPipeline(cfg *Config) *Pipeline {
	p := &Pipeline{
		cfg:     cfg,
		limiter: NewLimiter(cfg.MaxConcurrent, cfg.MaxConcurrentPerUser),
	}
	if mp, fallback := resolveBinaryPath(cfg.MPVPath, "mpv", cfg.ConfigPath); mp != "" {
		if fallback {
			slog.Warn("configured mpv not found, falling back", "configured", cfg.MPVPath, "resolved", mp)
		}
		p.mpvPath = mp
		p.probeMPVCapabilities()
	} else {
		slog.Warn("mpv binary not found", "configured", cfg.MPVPath)
	}
	if fp, fallback := resolveBinaryPath(cfg.FFmpegPath, "ffmpeg", cfg.ConfigPath); fp != "" {
		if fallback {
			slog.Warn("configured ffmpeg not found, falling back", "configured", cfg.FFmpegPath, "resolved", fp)
		}
		p.ffmpegPath = fp
	} else {
		slog.Warn("ffmpeg binary not found", "configured", cfg.FFmpegPath)
	}
	p.hrtfHash = p.computeHRTFHash()
	return p
}

func (p *Pipeline) computeHRTFHash() string {
	hrtfPath := p.cfg.ResolveHRTFPath(p.mpvPath)
	if hrtfPath == "" {
		return ""
	}
	f, err := os.Open(hrtfPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func (p *Pipeline) probeMPVCapabilities() {
	if p.mpvPath == "" {
		return
	}
	verCtx, verCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer verCancel()
	verCmd := exec.CommandContext(verCtx, p.mpvPath, "--no-config", "--version")
	verCmd.WaitDelay = 3 * time.Second
	if out, err := verCmd.Output(); err == nil {
		if line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n"); line != "" {
			p.mpvVersion = strings.TrimSpace(line)
		}
	}

	optCtx, optCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer optCancel()
	optCmd := exec.CommandContext(optCtx, p.mpvPath, "--no-config", "--list-options")
	optCmd.WaitDelay = 3 * time.Second
	if out, err := optCmd.Output(); err == nil {
		lower := strings.ToLower(string(out))
		p.mpvOpenJOC = strings.Contains(lower, "ad-joc-") || strings.Contains(lower, "ad-ac4-")
	}
	if !p.mpvOpenJOC {
		slog.Warn("mpv binary does not support openJOC spatial options", "path", p.mpvPath, "version", p.mpvVersion)
	}
}

func resolveBinaryPath(configured, defaultName, configPath string) (string, bool) {
	cfgVal := strings.TrimSpace(configured)
	if cfgVal == "" {
		cfgVal = defaultName
	}

	hasSep := filepath.IsAbs(cfgVal) || strings.ContainsAny(cfgVal, `/\`)
	if hasSep {
		if p, err := exec.LookPath(cfgVal); err == nil {
			return p, false
		}
	}

	var searchDirs []string
	if exePath, err := os.Executable(); err == nil {
		searchDirs = append(searchDirs, filepath.Dir(exePath))
	}
	if configPath != "" {
		cfgDir := filepath.Dir(configPath)
		if len(searchDirs) == 0 || searchDirs[0] != cfgDir {
			searchDirs = append(searchDirs, cfgDir)
		}
	}

	baseName := defaultName
	if !hasSep && cfgVal != "" {
		baseName = cfgVal
	}
	names := []string{baseName}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(baseName), ".exe") {
		names = append([]string{baseName + ".exe"}, names...)
	}

	for _, dir := range searchDirs {
		for _, name := range names {
			candidates := []string{
				filepath.Join(dir, name),
				filepath.Join(dir, "bin", name),
			}
			if runtime.GOOS == "darwin" && defaultName == "mpv" {
				candidates = append(candidates, filepath.Join(dir, "mpv.app", "Contents", "MacOS", "mpv"))
			}
			for _, cand := range candidates {
				if isExecutableFile(cand) {
					return cand, hasSep
				}
			}
		}
	}

	if !hasSep {
		if p, err := exec.LookPath(cfgVal); err == nil {
			return p, false
		}
	}
	if cfgVal != defaultName {
		if p, err := exec.LookPath(defaultName); err == nil {
			return p, true
		}
	}
	return "", false
}

func isExecutableFile(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return st.Mode()&0o111 != 0
}

func (p *Pipeline) Available() bool {
	return p.mpvPath != "" && p.ffmpegPath != ""
}

func (p *Pipeline) MPVPath() string {
	return p.mpvPath
}

func (p *Pipeline) MPVVersion() string {
	return p.mpvVersion
}

func (p *Pipeline) MPVOpenJOC() bool {
	return p.mpvOpenJOC
}

func (p *Pipeline) FFmpegPath() string {
	return p.ffmpegPath
}

func (p *Pipeline) Limiter() *Limiter {
	return p.limiter
}

func (p *Pipeline) HRTFHash() string {
	return p.hrtfHash
}

func (p *Pipeline) ProfileKey(ctx context.Context, bitRate int, sourceCodec string) string {
	return p.cfg.SpatialProfileKeyWithRuntime(bitRate, p.hrtfHash, p.AACEncoder(ctx), p.mpvVersion, sourceCodec)
}

func (p *Pipeline) AACEncoder(ctx context.Context) string {
	p.encOnce.Do(func() {
		p.aacEncoder = "aac"
		if p.ffmpegPath == "" {
			return
		}
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(probeCtx, p.ffmpegPath, "-hide_banner", "-encoders")
		cmd.WaitDelay = 3 * time.Second
		out, err := cmd.Output()
		if err == nil {
			switch {
			case parseEncodersOutput(out, "aac_at"):
				p.aacEncoder = "aac_at"
			case parseEncodersOutput(out, "libfdk_aac"):
				p.aacEncoder = "libfdk_aac"
			}
		}
		slog.Info("selected AAC encoder for spatial transcoding", "encoder", p.aacEncoder)
	})
	return p.aacEncoder
}

func parseEncodersOutput(out []byte, name string) bool {
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == name {
			return true
		}
	}
	return false
}

func (p *Pipeline) BuildMPVArgs(opts SpatialOptions, pcmOutPath string, startSec float64, hrSeek bool) []string {
	output := p.cfg.SpatialOutput
	if output == "" {
		output = "binaural"
	}
	engine := p.cfg.SpatialEngine
	if engine == "" {
		engine = "openjoc"
	}
	mode := p.cfg.SpatialMode
	if mode == "" {
		mode = "mid"
	}
	hrtfPath := p.cfg.ResolveHRTFPath(p.mpvPath)
	if hrtfPath != "" {
		if st, err := os.Stat(hrtfPath); err != nil || st.IsDir() {
			slog.Warn("spatial HRTF file not found, falling back to built-in HRTF", "path", hrtfPath)
			hrtfPath = ""
		}
	}

	args := []string{
		"--no-config",
		"--no-video",
		"--audio-display=no",
		"--no-terminal",
		"--ytdl=no",
		"--network-timeout=15",
		"--msg-level=all=error",
		"--gapless-audio=no",
		"--audio-channels=stereo",
		"--audio-samplerate=48000",
		"--audio-format=float",
		"--ao=pcm",
		"--ao-pcm-waveheader=no",
		"--ao-pcm-file=" + pcmOutPath,
	}

	if startSec > 0 {
		if hrSeek {
			args = append(args, "--hr-seek=yes", "--start="+strconv.FormatFloat(startSec, 'f', 3, 64))
		} else {
			args = append(args, "--hr-seek=no", "--start="+strconv.FormatFloat(startSec, 'f', 3, 64))
		}
	}

	ac4 := IsAC4Codec(opts.SourceCodec)
	if ac4 {
		args = append(args,
			"--ad-ac4-output="+output,
			"--ad-ac4-engine="+engine,
			"--ad-ac4-mode="+mode,
			"--ad-ac4-head-track=off",
			"--ad-ac4-ctrl-port=0",
			"--ad-ac4-scene-port=0",
		)
		if output == "binaural" {
			args = append(args, "--ad-ac4-binaural=yes")
		} else {
			args = append(args, "--ad-ac4-binaural=no", "--ad-ac4-layout=stereo")
		}
		if hrtfPath != "" {
			args = append(args, "--ad-ac4-hrtf="+hrtfPath)
		}
		if p.cfg.SpatialDialogueEnhancement > 0 {
			args = append(args, "--ad-ac4-dialogue-enhancement="+strconv.Itoa(p.cfg.SpatialDialogueEnhancement))
		}
	} else {
		args = append(args,
			"--ad=joc,",
			"--ad-joc-output="+output,
			"--ad-joc-engine="+engine,
			"--ad-joc-mode="+mode,
			"--ad-joc-head-track=off",
			"--ad-joc-ctrl-port=0",
			"--ad-joc-scene-port=0",
		)
		if output == "binaural" {
			args = append(args, "--ad-joc-binaural=yes")
		} else {
			args = append(args, "--ad-joc-binaural=no", "--ad-joc-layout=stereo")
		}
		if hrtfPath != "" {
			args = append(args, "--ad-joc-hrtf="+hrtfPath)
		}
	}

	for _, arg := range p.cfg.ParseMPVArgs() {
		lower := strings.ToLower(arg)
		if ac4 && strings.HasPrefix(lower, "--ad-joc-") {
			continue
		}
		if !ac4 && strings.HasPrefix(lower, "--ad-ac4-") {
			continue
		}
		args = append(args, arg)
	}

	args = append(args, "--", opts.Input)
	return args
}

func appendAACArgs(args []string, encoder string, bitRate int) []string {
	switch encoder {
	case "aac_at":
		return append(args, "-c:a", "aac_at", "-aac_at_mode", "cbr", "-b:a", strconv.Itoa(bitRate)+"k")
	case "libfdk_aac":
		return append(args, "-c:a", "libfdk_aac", "-b:a", strconv.Itoa(bitRate)+"k")
	default:
		maxRate := max(bitRate*115/100, bitRate)
		bufSize := max(maxRate, 128)
		return append(args, "-c:a", "aac", "-b:a", strconv.Itoa(bitRate)+"k", "-maxrate", strconv.Itoa(maxRate)+"k", "-bufsize", strconv.Itoa(bufSize)+"k")
	}
}

func sanitizeInputForLog(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return raw
	}
	if u.User != nil {
		u.User = url.User("***")
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			switch strings.ToLower(k) {
			case "t", "s", "p", "apikey", "token", "password":
				q.Set(k, "***")
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func (p *Pipeline) buildAudioFFmpegArgs(inputPath, encoder string, bitRate int) []string {
	if bitRate <= 0 {
		bitRate = p.cfg.SpatialBitRate
	}
	if bitRate <= 0 {
		bitRate = 256
	}
	args := []string{
		"-v", "error",
		"-fflags", "+nobuffer",
		"-probesize", "32768",
		"-analyzeduration", "0",
		"-f", "f32le",
		"-ar", "48000",
		"-ac", "2",
		"-i", inputPath,
	}
	args = appendAACArgs(args, encoder, bitRate)
	args = append(args,
		"-movflags", "empty_moov+default_base_moof+skip_trailer",
		"-frag_duration", "1024000",
		"-flush_packets", "1",
		"-f", "mp4",
		"-",
	)
	return args
}

func (p *Pipeline) TranscodeAudio(ctx context.Context, opts SpatialOptions) (io.ReadCloser, error) {
	if !p.Available() {
		return nil, errors.New("mpv or ffmpeg is not available")
	}
	bitRate := opts.BitRate
	if bitRate <= 0 {
		bitRate = p.cfg.SpatialBitRate
	}
	encoder := p.AACEncoder(ctx)
	if runtime.GOOS == "windows" {
		return p.transcodeAudioTempPCM(ctx, encoder, bitRate, opts)
	}

	pcmR, pcmW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("creating pcm pipe: %w", err)
	}

	pipeCtx, cancel := context.WithCancel(ctx)
	var skipPCMBytes int64
	mpvStart := max(opts.StartSec, 0)
	hrSeek := false
	if opts.SkipHeader {
		hrSeek = true
		if mpvStart > spatialPreRollSec {
			mpvStart -= spatialPreRollSec
			skipPCMBytes = int64(math.Round(spatialPreRollSec*SpatialPCMSampleRate)) * SpatialPCMBytesPerFrame
		}
	}

	mpvArgs := p.BuildMPVArgs(opts, "/dev/fd/3", mpvStart, hrSeek)
	ffArgs := p.buildAudioFFmpegArgs("pipe:0", encoder, bitRate)

	slog.Debug("executing spatial mpv+ffmpeg pipeline",
		"codec", opts.SourceCodec,
		"startSec", mpvStart,
		"seekMode", opts.SkipHeader,
		"encoder", encoder,
		"bitRate", bitRate,
		"input", sanitizeInputForLog(opts.Input),
	)

	startedAt := time.Now()
	pr, pw := io.Pipe()

	fCmd := exec.CommandContext(pipeCtx, p.ffmpegPath, ffArgs...)
	fCmd.WaitDelay = 3 * time.Second
	fCmd.Stdin = pcmR
	fCmd.Stdout = pw
	ffStderr := &bytes.Buffer{}
	fCmd.Stderr = &limitedWriter{buf: ffStderr, limit: 4096}

	if err := fCmd.Start(); err != nil {
		cancel()
		_ = pcmR.Close()
		_ = pcmW.Close()
		_ = pw.Close()
		_ = pr.Close()
		return nil, fmt.Errorf("starting ffmpeg: %w", err)
	}
	ffStartDur := time.Since(startedAt)
	_ = pcmR.Close()

	var expectedBytes int64
	if rem := opts.Duration - mpvStart; rem > 0 {
		expectedBytes = int64(math.Round(rem*SpatialPCMSampleRate)) * SpatialPCMBytesPerFrame
	}

	closed := &atomic.Bool{}
	go func() {
		ffDone := make(chan error, 1)
		go func() {
			ffDone <- fCmd.Wait()
		}()

		var pcmDst io.Writer = pcmW
		if skipPCMBytes > 0 {
			pcmDst = &skipBytesWriter{w: pcmW, remaining: skipPCMBytes}
		}
		mpvStats, mpvErr := p.runMPVSegment(pipeCtx, mpvArgs, pcmDst, expectedBytes)
		_ = pcmW.Close()
		if mpvErr != nil {
			cancel()
		}
		ffErr := <-ffDone
		totalDur := time.Since(startedAt)
		cancel()

		slog.Info("spatial pipeline finished",
			"codec", opts.SourceCodec,
			"seekMode", opts.SkipHeader,
			"startSec", mpvStart,
			"encoder", encoder,
			"bitRate", bitRate,
			"ffStartMs", ffStartDur.Milliseconds(),
			"mpvStartMs", mpvStats.startDur.Milliseconds(),
			"firstPcmMs", mpvStats.firstPCMDur.Milliseconds(),
			"mpvMs", mpvStats.totalDur.Milliseconds(),
			"totalMs", totalDur.Milliseconds(),
			"pcmBytes", mpvStats.writtenBytes,
			"eofStalled", mpvStats.eofStalled,
			"canceled", closed.Load() || ctx.Err() != nil,
		)

		if closed.Load() {
			_ = pw.Close()
			return
		}
		if ffErr != nil {
			errMsg := fmt.Sprintf("ffmpeg spatial encode failed: %v", ffErr)
			if s := strings.TrimSpace(ffStderr.String()); s != "" {
				errMsg += ": " + s
			}
			if mpvErr != nil {
				errMsg += " (mpv: " + mpvErr.Error() + ")"
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}
		if mpvErr != nil {
			_ = pw.CloseWithError(mpvErr)
			return
		}
		_ = pw.Close()
	}()

	var reader io.Reader = pr
	if opts.SkipHeader {
		reader = NewFMP4SeekPatcher(pr, bitRate, opts.SeqOffset, uint64(opts.SeqOffset)*FMP4FragSamples)
	} else if remaining := opts.Duration - opts.StartSec; remaining > 0 {
		reader = NewFMP4DurationPatcher(pr, remaining, bitRate)
	}
	return &spatialPipeCmd{
		r:      reader,
		pr:     pr,
		cancel: cancel,
		closed: closed,
	}, nil
}

type mpvSegmentStats struct {
	startDur     time.Duration
	firstPCMDur  time.Duration
	totalDur     time.Duration
	writtenBytes int64
	eofStalled   bool
}

func (p *Pipeline) runMPVSegment(ctx context.Context, args []string, dst io.Writer, expectedBytes int64) (mpvSegmentStats, error) {
	var stats mpvSegmentStats
	mpvStartedAt := time.Now()
	segR, segW, err := os.Pipe()
	if err != nil {
		return stats, fmt.Errorf("creating segment pcm pipe: %w", err)
	}
	segCtx, segCancel := context.WithCancel(ctx)
	defer segCancel()

	mCmd := exec.CommandContext(segCtx, p.mpvPath, args...)
	mCmd.WaitDelay = 3 * time.Second
	mCmd.ExtraFiles = []*os.File{segW}
	mCmd.Stdout = io.Discard
	mpvStderr := &bytes.Buffer{}
	mCmd.Stderr = &limitedWriter{buf: mpvStderr, limit: 4096}

	if err := mCmd.Start(); err != nil {
		_ = segR.Close()
		_ = segW.Close()
		return stats, fmt.Errorf("starting mpv segment: %w", err)
	}
	stats.startDur = time.Since(mpvStartedAt)
	_ = segW.Close()

	type pcmReadItem struct {
		data []byte
		err  error
	}
	const pcmBufSize = 32 * 1024
	const pcmBufCount = 5
	freeCh := make(chan []byte, pcmBufCount)
	for range pcmBufCount {
		freeCh <- make([]byte, pcmBufSize)
	}
	readCh := make(chan pcmReadItem, pcmBufCount-1)
	stopRead := make(chan struct{})
	go func() {
		defer close(readCh)
		for {
			var buf []byte
			select {
			case buf = <-freeCh:
			case <-stopRead:
				return
			}
			n, rErr := segR.Read(buf)
			if n > 0 {
				select {
				case readCh <- pcmReadItem{data: buf[:n]}:
				case <-stopRead:
					return
				}
			} else {
				select {
				case freeCh <- buf:
				default:
				}
			}
			if rErr != nil {
				select {
				case readCh <- pcmReadItem{err: rErr}:
				case <-stopRead:
				}
				return
			}
		}
	}()

	var written int64
	var readErr error
	var writeErr error
	eofStalled := false
	gotAny := false
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()

readLoop:
	for {
		var idleLimit time.Duration
		switch {
		case !gotAny:
			idleLimit = 20 * time.Second
		case expectedBytes > 0 && written >= int64(float64(expectedBytes)*0.94):
			idleLimit = 1500 * time.Millisecond
		case expectedBytes <= 0:
			idleLimit = 5 * time.Second
		default:
			idleLimit = 10 * time.Second
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(idleLimit)

		var item pcmReadItem
		var ok bool
		select {
		case item, ok = <-readCh:
			if !ok {
				break readLoop
			}
		case <-timer.C:
			if gotAny && (expectedBytes <= 0 || written >= int64(float64(expectedBytes)*0.94)) {
				eofStalled = true
			} else {
				readErr = fmt.Errorf("mpv pcm stall after %s (written=%d, expected=%d)", idleLimit, written, expectedBytes)
			}
			break readLoop
		case <-segCtx.Done():
			readErr = segCtx.Err()
			break readLoop
		}

		if len(item.data) > 0 {
			if !gotAny {
				gotAny = true
				stats.firstPCMDur = time.Since(mpvStartedAt)
			}
			_, wErr := dst.Write(item.data)
			nWritten := len(item.data)
			buf := item.data[:cap(item.data)]
			select {
			case freeCh <- buf:
			default:
			}
			if wErr != nil {
				writeErr = wErr
				break readLoop
			}
			written += int64(nWritten)
		}
		if item.err != nil {
			if item.err != io.EOF {
				readErr = item.err
			}
			break readLoop
		}
	}

	close(stopRead)
	if eofStalled || writeErr != nil || readErr != nil {
		segCancel()
	}
	_ = segR.Close()
	waitErr := mCmd.Wait()
	stats.totalDur = time.Since(mpvStartedAt)
	stats.writtenBytes = written
	stats.eofStalled = eofStalled

	if eofStalled {
		slog.Debug("mpv EOF exit stalled, forcing release", "written", written, "expected", expectedBytes)
	}
	if writeErr != nil {
		return stats, writeErr
	}
	if readErr != nil {
		return stats, readErr
	}
	if !eofStalled && waitErr != nil {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		errMsg := fmt.Sprintf("mpv spatial decode failed: %v", waitErr)
		if s := strings.TrimSpace(mpvStderr.String()); s != "" {
			errMsg += ": " + s
		}
		return stats, errors.New(errMsg)
	}
	return stats, nil
}

func (p *Pipeline) transcodeAudioTempPCM(ctx context.Context, encoder string, bitRate int, opts SpatialOptions) (io.ReadCloser, error) {
	tmpFile, err := os.CreateTemp("", "nsp-spatial-*.pcm")
	if err != nil {
		return nil, fmt.Errorf("creating temp pcm file: %w", err)
	}
	tmpPcmPath := tmpFile.Name()
	_ = tmpFile.Close()

	var skipPCMBytes int64
	mpvStart := max(opts.StartSec, 0)
	hrSeek := false
	if opts.SkipHeader {
		hrSeek = true
		if mpvStart > spatialPreRollSec {
			mpvStart -= spatialPreRollSec
			skipPCMBytes = int64(math.Round(spatialPreRollSec*SpatialPCMSampleRate)) * SpatialPCMBytesPerFrame
		}
	}

	pipeCtx, cancel := context.WithCancel(ctx)
	mpvArgs := p.BuildMPVArgs(opts, tmpPcmPath, mpvStart, hrSeek)
	ffArgs := p.buildAudioFFmpegArgs("pipe:0", encoder, bitRate)

	pr, pw := io.Pipe()
	closed := &atomic.Bool{}

	go func() {
		defer cancel()
		defer func() { _ = os.Remove(tmpPcmPath) }()

		mCmd := exec.CommandContext(pipeCtx, p.mpvPath, mpvArgs...)
		mCmd.WaitDelay = 3 * time.Second
		mCmd.Stdout = io.Discard
		mpvStderr := &bytes.Buffer{}
		mCmd.Stderr = &limitedWriter{buf: mpvStderr, limit: 4096}
		if err := mCmd.Run(); err != nil {
			if closed.Load() {
				_ = pw.Close()
				return
			}
			errMsg := fmt.Sprintf("mpv spatial decode failed: %v", err)
			if s := strings.TrimSpace(mpvStderr.String()); s != "" {
				errMsg += ": " + s
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}

		pcmFile, err := os.Open(tmpPcmPath)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		defer func() { _ = pcmFile.Close() }()
		if skipPCMBytes > 0 {
			if _, err := pcmFile.Seek(skipPCMBytes, io.SeekStart); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}

		fCmd := exec.CommandContext(pipeCtx, p.ffmpegPath, ffArgs...)
		fCmd.WaitDelay = 3 * time.Second
		fCmd.Stdin = pcmFile
		fCmd.Stdout = pw
		ffStderr := &bytes.Buffer{}
		fCmd.Stderr = &limitedWriter{buf: ffStderr, limit: 4096}
		if err := fCmd.Run(); err != nil {
			if closed.Load() {
				_ = pw.Close()
				return
			}
			errMsg := fmt.Sprintf("ffmpeg spatial encode failed: %v", err)
			if s := strings.TrimSpace(ffStderr.String()); s != "" {
				errMsg += ": " + s
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}
		_ = pw.Close()
	}()

	var reader io.Reader = pr
	if opts.SkipHeader {
		reader = NewFMP4SeekPatcher(pr, bitRate, opts.SeqOffset, uint64(opts.SeqOffset)*FMP4FragSamples)
	} else if remaining := opts.Duration - opts.StartSec; remaining > 0 {
		reader = NewFMP4DurationPatcher(pr, remaining, bitRate)
	}
	return &spatialPipeCmd{
		r:      reader,
		pr:     pr,
		cancel: cancel,
		closed: closed,
	}, nil
}

type spatialPipeCmd struct {
	r      io.Reader
	pr     *io.PipeReader
	cancel context.CancelFunc
	closed *atomic.Bool
}

func (c *spatialPipeCmd) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *spatialPipeCmd) Close() error {
	c.closed.Store(true)
	c.cancel()
	return c.pr.Close()
}

type skipBytesWriter struct {
	w         io.Writer
	remaining int64
}

func (s *skipBytesWriter) Write(p []byte) (int, error) {
	n := len(p)
	if s.remaining > 0 {
		if int64(n) <= s.remaining {
			s.remaining -= int64(n)
			return n, nil
		}
		p = p[s.remaining:]
		s.remaining = 0
	}
	if _, err := s.w.Write(p); err != nil {
		return 0, err
	}
	return n, nil
}

type limitedWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	n := len(p)
	remaining := w.limit - w.buf.Len()
	if remaining <= 0 {
		return n, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
	}
	w.buf.Write(p)
	return n, nil
}
