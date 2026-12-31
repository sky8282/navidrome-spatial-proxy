package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type Result struct {
	HasVideo   bool    `json:"hasVideo"`
	VideoCodec string  `json:"videoCodec,omitempty"`
	AudioCodec string  `json:"audioCodec,omitempty"`
	IsSpatial  bool    `json:"isSpatial"`
	Duration   float64 `json:"duration,omitempty"`
	SampleRate int     `json:"sampleRate,omitempty"`
	Channels   int     `json:"channels,omitempty"`
}

func IsMP4Suffix(suffix string) bool {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(suffix), ".")) {
	case "m4a", "mp4", "m4v", "mov", "m4b":
		return true
	}
	return false
}

func IsSpatialCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "ac3", "ac-3", "eac3", "eac3joc", "ec3", "ec-3", "e-ac3", "e-ac-3", "eac-3", "ac4", "ac-4":
		return true
	}
	return false
}

func IsAC4Codec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "ac4", "ac-4":
		return true
	}
	return false
}

func NormalizeCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "ec-3", "ec3", "e-ac3", "e-ac-3", "eac-3":
		return "eac3"
	case "ac-3":
		return "ac3"
	case "ac-4":
		return "ac4"
	case "mp4a":
		return "aac"
	case "avc1", "avc3":
		return "h264"
	case "hvc1", "hev1":
		return "hevc"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

func ProbeFile(path string) (*Result, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return ProbeReader(f, info.Size())
}

func ProbeReader(ra io.ReaderAt, size int64) (*Result, error) {
	if size < 16 {
		return nil, errors.New("file too small")
	}
	const maxMoovSize = 16 * 1024 * 1024
	var offset int64
	var hdr [16]byte
	for offset+8 <= size {
		readLen := int64(16)
		if size-offset < readLen {
			readLen = size - offset
		}
		n, err := ra.ReadAt(hdr[:readLen], offset)
		if err != nil && err != io.EOF {
			return nil, err
		}
		if n < 8 {
			break
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		hdrSize := int64(8)
		if boxSize == 1 {
			if n < 16 {
				return nil, errors.New("truncated 64-bit box header")
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
			hdrSize = 16
		} else if boxSize == 0 {
			boxSize = size - offset
		}
		if boxSize < hdrSize || boxSize > size-offset {
			return nil, fmt.Errorf("invalid box %q size %d", boxType, boxSize)
		}
		if boxType == "moov" {
			if boxSize > maxMoovSize {
				return nil, errors.New("moov box exceeds size limit")
			}
			moov := make([]byte, boxSize)
			if _, err := readFullAt(ra, moov, offset); err != nil {
				return nil, err
			}
			return parseMoov(moov[hdrSize:])
		}
		offset += boxSize
	}
	return nil, errors.New("moov box not found")
}

func readFullAt(ra io.ReaderAt, buf []byte, off int64) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := ra.ReadAt(buf[total:], off+int64(total))
		total += n
		if err != nil {
			if err == io.EOF && total == len(buf) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	return total, nil
}

func parseMoov(data []byte) (*Result, error) {
	res := &Result{}
	walkBoxes(data, func(boxType string, payload []byte) {
		switch boxType {
		case "mvhd":
			if dur := parseMvhdDuration(payload); dur > 0 {
				res.Duration = dur
			}
		case "trak":
			parseTrak(payload, res)
		}
	})
	res.IsSpatial = IsSpatialCodec(res.AudioCodec)
	if !res.HasVideo && res.AudioCodec == "" {
		return nil, errors.New("no media tracks found in moov")
	}
	return res, nil
}

func parseMvhdDuration(payload []byte) float64 {
	if len(payload) < 20 {
		return 0
	}
	ver := payload[0]
	if ver == 0 && len(payload) >= 20 {
		ts := binary.BigEndian.Uint32(payload[12:16])
		dur := binary.BigEndian.Uint32(payload[16:20])
		if ts > 0 && dur > 0 {
			return float64(dur) / float64(ts)
		}
	} else if ver == 1 && len(payload) >= 32 {
		ts := binary.BigEndian.Uint32(payload[20:24])
		dur := binary.BigEndian.Uint64(payload[24:32])
		if ts > 0 && dur > 0 {
			return float64(dur) / float64(ts)
		}
	}
	return 0
}

func parseTrak(data []byte, res *Result) {
	var handler string
	var stsdData []byte
	walkBoxes(data, func(boxType string, payload []byte) {
		if boxType != "mdia" {
			return
		}
		walkBoxes(payload, func(mType string, mPayload []byte) {
			switch mType {
			case "hdlr":
				if len(mPayload) >= 12 {
					handler = string(mPayload[8:12])
				}
			case "minf":
				walkBoxes(mPayload, func(minfType string, minfPayload []byte) {
					if minfType != "stbl" {
						return
					}
					walkBoxes(minfPayload, func(stblType string, stblPayload []byte) {
						if stblType == "stsd" {
							stsdData = stblPayload
						}
					})
				})
			}
		})
	})
	if len(stsdData) < 16 {
		return
	}
	entryCount := binary.BigEndian.Uint32(stsdData[4:8])
	if entryCount == 0 {
		return
	}
	entry := stsdData[8:]
	if len(entry) < 8 {
		return
	}
	fourCC := NormalizeCodec(string(entry[4:8]))
	switch handler {
	case "vide":
		if !isImageFourCC(fourCC) {
			res.HasVideo = true
			if res.VideoCodec == "" {
				res.VideoCodec = fourCC
			}
		}
	case "soun":
		if res.AudioCodec == "" || (IsSpatialCodec(fourCC) && !IsSpatialCodec(res.AudioCodec)) {
			res.AudioCodec = fourCC
			if len(entry) >= 26 {
				ch := int(binary.BigEndian.Uint16(entry[24:26]))
				if ch > 0 {
					res.Channels = ch
				}
			}
			if len(entry) >= 36 {
				sr := int(binary.BigEndian.Uint32(entry[32:36]) >> 16)
				if sr > 0 {
					res.SampleRate = sr
				}
			}
		}
	}
}

func isImageFourCC(c string) bool {
	switch c {
	case "jpeg", "mjpa", "mjpb", "png ", "png", "gif ", "gif", "tiff", "bmp ":
		return true
	}
	return false
}

func walkBoxes(data []byte, fn func(boxType string, payload []byte)) {
	for pos := 0; pos+8 <= len(data); {
		sz := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdr := 8
		if sz == 1 {
			if pos+16 > len(data) {
				return
			}
			sz = int(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdr = 16
		} else if sz == 0 {
			sz = len(data) - pos
		}
		if sz < hdr || sz > len(data)-pos {
			return
		}
		fn(typ, data[pos+hdr:pos+sz])
		pos += sz
	}
}

type ffprobeOutput struct {
	Streams []struct {
		CodecName      string `json:"codec_name"`
		CodecType      string `json:"codec_type"`
		CodecTagString string `json:"codec_tag_string"`
		SampleRate     string `json:"sample_rate"`
		Channels       int    `json:"channels"`
		Disposition    struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func ProbeFFprobe(ctx context.Context, ffprobePath, target string) (*Result, error) {
	if strings.TrimSpace(ffprobePath) == "" {
		ffprobePath = "ffprobe"
	}
	cmd := exec.CommandContext(ctx, ffprobePath,
		"-v", "error",
		"-print_format", "json",
		"-show_streams",
		"-show_format",
		target,
	)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var parsed ffprobeOutput
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, err
	}
	res := &Result{}
	if parsed.Format.Duration != "" {
		if d, err := strconv.ParseFloat(parsed.Format.Duration, 64); err == nil && d > 0 {
			res.Duration = d
		}
	}
	for _, s := range parsed.Streams {
		switch s.CodecType {
		case "video":
			if s.Disposition.AttachedPic == 0 && !isImageFourCC(strings.ToLower(s.CodecName)) {
				res.HasVideo = true
				if res.VideoCodec == "" {
					res.VideoCodec = NormalizeCodec(s.CodecName)
				}
			}
		case "audio":
			codec := NormalizeCodec(s.CodecName)
			if codec == "" || codec == "unknown" || codec == "none" {
				codec = NormalizeCodec(s.CodecTagString)
			}
			if res.AudioCodec == "" || (IsSpatialCodec(codec) && !IsSpatialCodec(res.AudioCodec)) {
				res.AudioCodec = codec
				if s.Channels > 0 {
					res.Channels = s.Channels
				}
				if s.SampleRate != "" {
					if sr, err := strconv.Atoi(s.SampleRate); err == nil && sr > 0 {
						res.SampleRate = sr
					}
				}
			}
		}
	}
	res.IsSpatial = IsSpatialCodec(res.AudioCodec)
	return res, nil
}
