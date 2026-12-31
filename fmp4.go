package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"slices"
)

const (
	FMP4Timescale        = 48000
	FMP4FragSamples      = 49152
	FMP4HeaderPrefixSize = 2048
)

var m4aFtypBox = []byte{
	0x00, 0x00, 0x00, 0x24,
	'f', 't', 'y', 'p',
	'M', '4', 'A', ' ',
	0x00, 0x00, 0x00, 0x01,
	'M', '4', 'A', ' ',
	'm', 'p', '4', '2',
	'i', 's', 'o', 'm',
	'i', 's', 'o', '5',
	'i', 's', 'o', '6',
}

type FMP4Layout struct {
	HeaderSize int64
	Stride     int64
	SegCount   int
	Total      int64
}

func SpatialFMP4Stride(bitRate int) int64 {
	if bitRate <= 0 {
		bitRate = 256
	}
	s := int64(math.Ceil(float64(bitRate)*128.0*1.30)) + 1024
	if s < 8192 {
		s = 8192
	}
	return (s + 15) &^ 15
}

func CalcFMP4Layout(durationSec float64, bitRate int) (FMP4Layout, bool) {
	if durationSec <= 0 || bitRate <= 0 {
		return FMP4Layout{}, false
	}
	stride := SpatialFMP4Stride(bitRate)
	totalSamples := int64(math.Round(durationSec * FMP4Timescale))
	if totalSamples <= 0 {
		return FMP4Layout{}, false
	}
	segCount := int((totalSamples + FMP4FragSamples - 1) / FMP4FragSamples)
	if segCount < 1 {
		segCount = 1
	}
	if segCount > math.MaxUint16 {
		segCount = math.MaxUint16
	}
	sidxSize := int64(40 + 12*segCount)
	headerSize := int64(FMP4HeaderPrefixSize) + sidxSize
	total := headerSize + int64(segCount)*stride
	return FMP4Layout{
		HeaderSize: headerSize,
		Stride:     stride,
		SegCount:   segCount,
		Total:      total,
	}, true
}

func BuildFixedStrideSIDX(durationSec float64, stride int64) ([]byte, int) {
	if durationSec <= 0 || stride <= 0 {
		return nil, 0
	}
	totalSamples := int64(math.Round(durationSec * FMP4Timescale))
	if totalSamples <= 0 {
		return nil, 0
	}
	segCount := int((totalSamples + FMP4FragSamples - 1) / FMP4FragSamples)
	if segCount < 1 {
		segCount = 1
	}
	if segCount > math.MaxUint16 {
		segCount = math.MaxUint16
	}
	boxSize := 40 + 12*segCount
	sidx := make([]byte, boxSize)
	binary.BigEndian.PutUint32(sidx[0:4], uint32(boxSize))
	copy(sidx[4:8], "sidx")
	binary.BigEndian.PutUint32(sidx[8:12], 0x01000000)
	binary.BigEndian.PutUint32(sidx[12:16], 1)
	binary.BigEndian.PutUint32(sidx[16:20], FMP4Timescale)
	binary.BigEndian.PutUint16(sidx[38:40], uint16(segCount))
	refSize := uint32(stride) & 0x7fffffff
	rem := totalSamples
	for i := range segCount {
		dur := int64(FMP4FragSamples)
		if i == segCount-1 && rem > 0 && rem < dur {
			dur = rem
		}
		rem -= dur
		off := 40 + i*12
		binary.BigEndian.PutUint32(sidx[off:off+4], refSize)
		binary.BigEndian.PutUint32(sidx[off+4:off+8], uint32(dur))
		binary.BigEndian.PutUint32(sidx[off+8:off+12], 0x90000000)
	}
	return sidx, segCount
}

type FMP4DurationPatcher struct {
	src              io.Reader
	duration         float64
	stride           int64
	skipHeader       bool
	seqOffset        uint32
	decodeTimeOffset uint64
	headerDone       bool
	eof              bool
	buf              []byte
	pos              int
}

func NewFMP4DurationPatcher(src io.Reader, duration float64, bitRate int) *FMP4DurationPatcher {
	return &FMP4DurationPatcher{
		src:      src,
		duration: duration,
		stride:   SpatialFMP4Stride(bitRate),
	}
}

func NewFMP4SeekPatcher(src io.Reader, bitRate int, seqOffset uint32, decodeTimeOffset uint64) *FMP4DurationPatcher {
	return &FMP4DurationPatcher{
		src:              src,
		stride:           SpatialFMP4Stride(bitRate),
		skipHeader:       true,
		seqOffset:        seqOffset,
		decodeTimeOffset: decodeTimeOffset,
	}
}

func PatchFMP4Moof(moof []byte, seqOffset uint32, decodeTimeOffset uint64) {
	for pos := 8; pos+8 <= len(moof); {
		sz := int(binary.BigEndian.Uint32(moof[pos : pos+4]))
		if sz < 8 || pos+sz > len(moof) {
			break
		}
		switch string(moof[pos+4 : pos+8]) {
		case "mfhd":
			if seqOffset > 0 && sz >= 16 {
				seq := binary.BigEndian.Uint32(moof[pos+12 : pos+16])
				binary.BigEndian.PutUint32(moof[pos+12:pos+16], seq+seqOffset)
			}
		case "traf":
			if decodeTimeOffset > 0 {
				for tpos := pos + 8; tpos+8 <= pos+sz; {
					tsz := int(binary.BigEndian.Uint32(moof[tpos : tpos+4]))
					if tsz < 8 || tpos+tsz > pos+sz {
						break
					}
					if string(moof[tpos+4:tpos+8]) == "tfdt" {
						ver := moof[tpos+8]
						if ver == 0 && tsz >= 16 {
							cur := uint64(binary.BigEndian.Uint32(moof[tpos+12 : tpos+16]))
							binary.BigEndian.PutUint32(moof[tpos+12:tpos+16], uint32(cur+decodeTimeOffset))
						} else if ver == 1 && tsz >= 20 {
							cur := binary.BigEndian.Uint64(moof[tpos+12 : tpos+20])
							binary.BigEndian.PutUint64(moof[tpos+12:tpos+20], cur+decodeTimeOffset)
						}
						break
					}
					tpos += tsz
				}
			}
		}
		pos += sz
	}
}

func (p *FMP4DurationPatcher) Read(b []byte) (int, error) {
	for {
		if p.pos < len(p.buf) {
			n := copy(b, p.buf[p.pos:])
			p.pos += n
			if p.pos >= len(p.buf) {
				p.buf = nil
				p.pos = 0
			}
			return n, nil
		}
		if p.eof {
			return 0, io.EOF
		}
		if !p.headerDone {
			p.headerDone = true
			if err := p.loadAndPatch(); err != nil && len(p.buf) == 0 {
				return 0, err
			}
			continue
		}
		if err := p.loadNextFragment(); err != nil {
			if len(p.buf) > 0 {
				if err == io.EOF {
					p.eof = true
				}
				continue
			}
			return 0, err
		}
	}
}

func readMP4Box(src io.Reader) (string, []byte, error) {
	var hdr [8]byte
	n, err := io.ReadFull(src, hdr[:])
	if err != nil {
		if n > 0 {
			return "", hdr[:n], err
		}
		return "", nil, err
	}
	boxSize := int(binary.BigEndian.Uint32(hdr[0:4]))
	boxType := string(hdr[4:8])
	if boxSize < 8 || boxSize > 16*1024*1024 {
		return boxType, hdr[:], nil
	}
	box := make([]byte, boxSize)
	copy(box, hdr[:])
	rn, rErr := io.ReadFull(src, box[8:])
	if rErr != nil {
		return boxType, box[:8+rn], rErr
	}
	return boxType, box, nil
}

func (p *FMP4DurationPatcher) loadAndPatch() error {
	const maxHeaderBytes = 64 * 1024
	if p.skipHeader {
		skipped := 0
		for skipped < maxHeaderBytes {
			boxType, box, err := readMP4Box(p.src)
			if len(box) > 0 {
				skipped += len(box)
				if boxType == "ftyp" && err == nil {
					continue
				}
				if boxType == "moov" && err == nil {
					return nil
				}
				if boxType == "moof" || boxType == "mdat" {
					if boxType == "moof" && (p.seqOffset > 0 || p.decodeTimeOffset > 0) {
						PatchFMP4Moof(box, p.seqOffset, p.decodeTimeOffset)
					}
					p.buf = append(p.buf, box...)
					return err
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	for len(p.buf) < maxHeaderBytes {
		boxType, box, err := readMP4Box(p.src)
		if len(box) > 0 {
			if boxType == "ftyp" && err == nil {
				p.buf = append(p.buf, m4aFtypBox...)
				continue
			}
			if boxType == "moov" && err == nil {
				targetMoov := max(FMP4HeaderPrefixSize-len(p.buf), 0)
				p.buf = append(p.buf, PatchFMP4Moov(box, p.duration, targetMoov)...)
				if sidx, _ := BuildFixedStrideSIDX(p.duration, p.stride); len(sidx) > 0 {
					p.buf = append(p.buf, sidx...)
				}
				return nil
			}
			p.buf = append(p.buf, box...)
		}
		if err != nil {
			return err
		}
		if boxType == "moof" || boxType == "mdat" {
			return nil
		}
	}
	return nil
}

func (p *FMP4DurationPatcher) loadNextFragment() error {
	boxType, box, err := readMP4Box(p.src)
	if len(box) == 0 {
		return err
	}
	if boxType != "moof" || err != nil {
		p.buf = box
		p.pos = 0
		return err
	}
	if p.seqOffset > 0 || p.decodeTimeOffset > 0 {
		PatchFMP4Moof(box, p.seqOffset, p.decodeTimeOffset)
	}
	nextType, nextBox, nextErr := readMP4Box(p.src)
	pairLen := int64(len(box) + len(nextBox))
	capLen := pairLen
	var pad int64
	if nextType == "mdat" && nextErr == nil && p.stride > 0 {
		if pairLen > p.stride {
			return fmt.Errorf("fmp4 fragment size %d exceeds stride %d", pairLen, p.stride)
		}
		pad = p.stride - pairLen
		capLen = p.stride
	}
	out := make([]byte, 0, capLen)
	out = append(out, box...)
	mdatStart := len(out)
	out = append(out, nextBox...)
	if pad >= 8 {
		freeBox := make([]byte, pad)
		binary.BigEndian.PutUint32(freeBox[0:4], uint32(pad))
		copy(freeBox[4:8], "free")
		out = append(out, freeBox...)
	} else if pad > 0 && len(nextBox) >= 8 && int(binary.BigEndian.Uint32(nextBox[0:4])) == len(nextBox) {
		binary.BigEndian.PutUint32(out[mdatStart:mdatStart+4], uint32(len(nextBox))+uint32(pad))
		out = append(out, make([]byte, pad)...)
	}
	p.buf = out
	p.pos = 0
	return nextErr
}

func patchTrakDurations(trak []byte, mvhdDur uint64, durationSec float64) []byte {
	buf := slices.Clone(trak)
	for pos := 8; pos+8 <= len(buf); {
		sz := int(binary.BigEndian.Uint32(buf[pos : pos+4]))
		if sz < 8 || pos+sz > len(buf) {
			break
		}
		switch string(buf[pos+4 : pos+8]) {
		case "tkhd":
			ver := buf[pos+8]
			if ver == 0 && sz >= 32 && mvhdDur <= math.MaxUint32 {
				binary.BigEndian.PutUint32(buf[pos+28:pos+32], uint32(mvhdDur))
			} else if ver == 1 && sz >= 44 {
				binary.BigEndian.PutUint64(buf[pos+36:pos+44], mvhdDur)
			}
		case "mdia":
			for mpos := pos + 8; mpos+8 <= pos+sz; {
				msz := int(binary.BigEndian.Uint32(buf[mpos : mpos+4]))
				if msz < 8 || mpos+msz > pos+sz {
					break
				}
				if string(buf[mpos+4:mpos+8]) == "mdhd" {
					ver := buf[mpos+8]
					if ver == 0 && msz >= 28 {
						mdTS := binary.BigEndian.Uint32(buf[mpos+20 : mpos+24])
						if mdTS > 0 {
							mdDur := uint64(math.Round(durationSec * float64(mdTS)))
							if mdDur <= math.MaxUint32 {
								binary.BigEndian.PutUint32(buf[mpos+24:mpos+28], uint32(mdDur))
							}
						}
					} else if ver == 1 && msz >= 40 {
						mdTS := binary.BigEndian.Uint32(buf[mpos+28 : mpos+32])
						if mdTS > 0 {
							mdDur := uint64(math.Round(durationSec * float64(mdTS)))
							binary.BigEndian.PutUint64(buf[mpos+32:mpos+40], mdDur)
						}
					}
					break
				}
				mpos += msz
			}
		}
		pos += sz
	}
	return buf
}

func PatchFMP4Moov(moov []byte, durationSec float64, targetSize int) []byte {
	if len(moov) < 16 || durationSec <= 0 {
		return moov
	}
	var timescale uint32
	for pos := 8; pos+8 <= len(moov); {
		sz := int(binary.BigEndian.Uint32(moov[pos : pos+4]))
		if sz < 8 || pos+sz > len(moov) {
			return moov
		}
		if string(moov[pos+4:pos+8]) == "mvhd" {
			if sz >= 28 && moov[pos+8] == 0 {
				timescale = binary.BigEndian.Uint32(moov[pos+20 : pos+24])
			} else if sz >= 40 && moov[pos+8] == 1 {
				timescale = binary.BigEndian.Uint32(moov[pos+28 : pos+32])
			}
			break
		}
		pos += sz
	}
	if timescale == 0 {
		return moov
	}
	dur := uint64(math.Round(durationSec * float64(timescale)))
	if dur == 0 {
		return moov
	}

	capSize := len(moov) + 20
	if targetSize > capSize {
		capSize = targetSize
	}
	out := make([]byte, 0, capSize)
	out = append(out, moov[:8]...)
	var newMvex []byte

	for pos := 8; pos+8 <= len(moov); {
		sz := int(binary.BigEndian.Uint32(moov[pos : pos+4]))
		if sz < 8 || pos+sz > len(moov) {
			return moov
		}
		typ := string(moov[pos+4 : pos+8])
		child := moov[pos : pos+sz]
		switch typ {
		case "mvhd":
			mb := slices.Clone(child)
			if mb[8] == 0 && sz >= 28 && dur <= math.MaxUint32 {
				binary.BigEndian.PutUint32(mb[24:28], uint32(dur))
			} else if mb[8] == 1 && sz >= 40 {
				binary.BigEndian.PutUint64(mb[32:40], dur)
			}
			out = append(out, mb...)
		case "trak":
			out = append(out, patchTrakDurations(child, dur, durationSec)...)
		case "mvex":
			mehd := make([]byte, 20)
			binary.BigEndian.PutUint32(mehd[0:4], 20)
			copy(mehd[4:8], "mehd")
			binary.BigEndian.PutUint32(mehd[8:12], 0x01000000)
			binary.BigEndian.PutUint64(mehd[12:20], dur)
			mv := make([]byte, 0, len(child)+20)
			mv = append(mv, child[:8]...)
			mv = append(mv, mehd...)
			for mpos := 8; mpos+8 <= len(child); {
				msz := int(binary.BigEndian.Uint32(child[mpos : mpos+4]))
				if msz < 8 || mpos+msz > len(child) {
					break
				}
				if string(child[mpos+4:mpos+8]) != "mehd" {
					mv = append(mv, child[mpos:mpos+msz]...)
				}
				mpos += msz
			}
			binary.BigEndian.PutUint32(mv[0:4], uint32(len(mv)))
			newMvex = mv
		case "udta":
		default:
			out = append(out, child...)
		}
		pos += sz
	}

	if newMvex == nil {
		return moov
	}
	if targetSize > 0 {
		if pad := targetSize - (len(out) + len(newMvex)); pad >= 8 {
			freeBox := make([]byte, pad)
			binary.BigEndian.PutUint32(freeBox[0:4], uint32(pad))
			copy(freeBox[4:8], "free")
			out = append(out, freeBox...)
		}
	}
	out = append(out, newMvex...)
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	return out
}

func PadSegmentFree(segBuf []byte, n int) {
	rem := len(segBuf) - n
	if rem <= 0 {
		return
	}
	clear(segBuf[n:])
	if rem >= 8 {
		binary.BigEndian.PutUint32(segBuf[n:n+4], uint32(rem))
		copy(segBuf[n+4:n+8], "free")
	}
}

type ZeroReader struct{}

func (ZeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func WriteMP4FreePadding(w io.Writer, gap int64) (int64, error) {
	if gap <= 0 {
		return 0, nil
	}
	var written int64
	if gap >= 8 && gap <= math.MaxUint32 {
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(gap))
		copy(hdr[4:8], "free")
		nw, err := w.Write(hdr[:])
		written += int64(nw)
		if err != nil {
			return written, err
		}
		gap -= 8
	}
	if gap > 0 {
		n, err := io.CopyN(w, ZeroReader{}, gap)
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}
