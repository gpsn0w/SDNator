package main

// Minimal MP4 / QuickTime writer: camera frames go in untouched (no
// re-encoding), so the result opens in any normal player. The file is written
// in one pass, with the index at the end.

import (
	"bufio"
	"bytes"
	"os"
	"time"
)

const movTimescale = 90000

type movie struct {
	f     *os.File
	bw    *bufio.Writer
	pos   int64
	codec byte
	fps   int
	w, h  int

	vps, sps, pps []byte
	offs          []int64
	sizes         []uint32
	keys          []uint32
	first, last   time.Time // of the key frames
	lastKey       int       // frame index of the last key frame

	rate   int
	aOffs  []int64
	aCount []uint32
	aTotal int64
}

func newMovie(path string, f *camFrame) (*movie, error) {
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	m := &movie{f: file, bw: bufio.NewWriterSize(file, 1<<20), codec: f.codec, fps: f.fps, w: f.w, h: f.h}
	// ftyp (patched if there is sound) + mdat with a 64-bit size (patched too)
	m.write(box("ftyp", []byte("isom\x00\x00\x02\x00isommp42")))
	m.write([]byte("\x00\x00\x00\x01mdat\x00\x00\x00\x00\x00\x00\x00\x00"))
	return m, nil
}

func (m *movie) write(b []byte) error {
	n, err := m.bw.Write(b)
	m.pos += int64(n)
	return err
}

// nals splits an Annex B buffer at its start codes.
func nals(b []byte) [][]byte {
	var out [][]byte
	sc := []byte{0, 0, 1}
	i := bytes.Index(b, sc)
	for i >= 0 {
		b = b[i+3:]
		i = bytes.Index(b, sc)
		n := b
		if i >= 0 {
			n = b[:i]
		}
		if n = bytes.TrimRight(n, "\x00"); len(n) > 0 {
			out = append(out, n)
		}
	}
	return out
}

func (m *movie) add(f *camFrame) error {
	if f.kind == 'A' {
		if f.rate == 0 || (m.rate != 0 && m.rate != f.rate) || len(m.sizes) == 0 {
			return nil
		}
		m.rate = f.rate
		pcm := make([]byte, 0, len(f.data)*2)
		for _, a := range f.data {
			pcm = le.AppendUint16(pcm, uint16(alaw(a)))
		}
		m.aOffs = append(m.aOffs, m.pos)
		m.aCount = append(m.aCount, uint32(len(f.data)))
		m.aTotal += int64(len(f.data))
		return m.write(pcm)
	}
	if m.codec != 2 && m.codec != 3 {
		// unknown codec id: tell H.265 from H.264 by its VPS
		m.codec = 2
		if n := nals(f.data); len(n) > 0 && n[0][0] == 0x40 {
			m.codec = 3
		}
	}
	var sample []byte
	keep := func(dst *[]byte, n []byte) {
		if *dst == nil {
			*dst = append([]byte{}, n...)
		} else if !bytes.Equal(*dst, n) {
			sample = append(be.AppendUint32(sample, uint32(len(n))), n...)
		}
	}
	for _, n := range nals(f.data) {
		t := n[0] & 31
		if m.codec == 3 {
			t = n[0] >> 1 & 63
			switch t {
			case 32:
				keep(&m.vps, n)
				continue
			case 33:
				keep(&m.sps, n)
				continue
			case 34:
				keep(&m.pps, n)
				continue
			}
		} else if t == 7 {
			keep(&m.sps, n)
			continue
		} else if t == 8 {
			keep(&m.pps, n)
			continue
		}
		sample = append(be.AppendUint32(sample, uint32(len(n))), n...)
	}
	if len(sample) == 0 || m.sps == nil || m.pps == nil {
		return nil
	}
	if f.kind == 'I' {
		m.keys = append(m.keys, uint32(len(m.sizes)+1))
		if !f.time.IsZero() {
			if m.first.IsZero() {
				m.first = f.time
			}
			m.last, m.lastKey = f.time, len(m.sizes)
		}
	}
	m.offs = append(m.offs, m.pos)
	m.sizes = append(m.sizes, uint32(len(sample)))
	return m.write(sample)
}

func alaw(a byte) int16 {
	a ^= 0x55
	t := int(a&15)<<4 + 8
	if seg := a >> 4 & 7; seg > 0 {
		t = (t + 0x100) << (seg - 1)
	}
	if a&0x80 == 0 {
		t = -t
	}
	return int16(t)
}

// frameDur trusts the camera clock over the nominal frame rate if they are close.
func (m *movie) frameDur() uint32 {
	fps := float64(m.fps)
	if fps < 1 {
		fps = 25
	}
	if span := m.last.Sub(m.first).Seconds(); span >= 10 && m.lastKey > 0 {
		if real := float64(m.lastKey) / span; m.fps < 1 || (real > fps/3 && real < fps*3) {
			fps = real
		}
	}
	return uint32(movTimescale/fps + 0.5)
}

func box(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	b := append(be.AppendUint32(make([]byte, 0, n), uint32(n)), typ...)
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

func u32s(v ...uint32) []byte {
	b := make([]byte, 0, 4*len(v))
	for _, x := range v {
		b = be.AppendUint32(b, x)
	}
	return b
}

func u16s(v ...uint16) []byte {
	var b []byte
	for _, x := range v {
		b = be.AppendUint16(b, x)
	}
	return b
}

func co64(offs []int64) []byte {
	b := u32s(0, uint32(len(offs)))
	for _, o := range offs {
		b = be.AppendUint64(b, uint64(o))
	}
	return box("co64", b)
}

var movMatrix = u32s(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000)

func (m *movie) track(id uint32, dur, mdur uint64, scale uint32, handler, name string, mhd, stsd []byte, tables ...[]byte) []byte {
	vol, w, h := uint32(0), uint32(m.w)<<16, uint32(m.h)<<16
	if handler == "soun" {
		vol, w, h = 0x01000000, 0, 0
	}
	u64 := func(v uint64) []byte { return be.AppendUint64(nil, v) }
	stbl := box("stbl", append([][]byte{box("stsd", u32s(0, 1), stsd)}, tables...)...)
	dinf := box("dinf", box("dref", u32s(0, 1), box("url ", u32s(1))))
	return box("trak",
		box("tkhd", u32s(0x01000003), u64(0), u64(0), u32s(id, 0), u64(dur), u32s(0, 0, 0, vol), movMatrix, u32s(w, h)),
		box("mdia",
			box("mdhd", u32s(0x01000000), u64(0), u64(0), u32s(scale), u64(mdur), u32s(0x55C40000)),
			box("hdlr", u32s(0, 0), []byte(handler), u32s(0, 0, 0), []byte(name+"\x00")),
			box("minf", mhd, dinf, stbl)))
}

// finish writes the index and returns the right extension.
func (m *movie) finish() (string, error) {
	mdatEnd := m.pos
	if w, h := spsSize(m.sps, m.codec); w > 0 && h > 0 {
		m.w, m.h = w, h
	}
	n := uint32(len(m.sizes))
	fd := m.frameDur()
	vdur := uint64(n) * uint64(fd)

	entry, conf := "avc1", []byte(nil)
	if m.codec == 3 {
		entry, conf = "hvc1", box("hvcC", hvcC(m.vps, m.sps, m.pps))
	} else {
		c := append([]byte{1}, m.sps[1:4]...)
		c = append(c, 0xFF, 0xE1)
		c = append(be.AppendUint16(c, uint16(len(m.sps))), m.sps...)
		c = append(c, 1)
		conf = box("avcC", append(be.AppendUint16(c, uint16(len(m.pps))), m.pps...))
	}
	vsd := box(entry, u32s(0, 1, 0, 0, 0, 0), u16s(uint16(m.w), uint16(m.h)), u32s(0x480000, 0x480000, 0), u16s(1),
		make([]byte, 32), u16s(24, 0xFFFF), conf)
	parts := [][]byte{nil, m.track(1, vdur, vdur, movTimescale, "vide", "Video", box("vmhd", u32s(1, 0, 0)), vsd,
		box("stts", u32s(0, 1, n, fd)),
		box("stss", u32s(0, uint32(len(m.keys))), u32s(m.keys...)),
		box("stsc", u32s(0, 1, 1, 1, 1)),
		box("stsz", u32s(0, 0, n), u32s(m.sizes...)),
		co64(m.offs))}
	ext, brand := ".mp4", ""
	total := vdur
	if m.aTotal > 0 {
		ext, brand = ".mov", "qt  "
		adur := uint64(m.aTotal) * movTimescale / uint64(m.rate)
		total = max(total, adur)
		var sc []uint32
		for i, c := range m.aCount {
			if i == 0 || m.aCount[i-1] != c {
				sc = append(sc, uint32(i+1), c, 1)
			}
		}
		asd := box("sowt", u32s(0, 1, 0, 0), u16s(1, 16, 0, 0), u32s(uint32(m.rate)<<16))
		parts = append(parts, m.track(2, adur, uint64(m.aTotal), uint32(m.rate), "soun", "Sound", box("smhd", u32s(0, 0)), asd,
			box("stts", u32s(0, 1, uint32(m.aTotal), 1)),
			box("stsc", u32s(0, uint32(len(sc)/3)), u32s(sc...)),
			box("stsz", u32s(0, 2, uint32(m.aTotal))),
			co64(m.aOffs)))
	}
	parts[0] = box("mvhd", u32s(0x01000000, 0, 0, 0, 0, movTimescale), be.AppendUint64(nil, total),
		u32s(0x10000, 0x01000000, 0, 0), movMatrix, u32s(0, 0, 0, 0, 0, 0, 3))
	if err := m.write(box("moov", parts...)); err != nil {
		return "", err
	}
	if err := m.bw.Flush(); err != nil {
		return "", err
	}
	const mdatAt = 24
	if _, err := m.f.WriteAt(be.AppendUint64(nil, uint64(mdatEnd-mdatAt)), mdatAt+8); err != nil {
		return "", err
	}
	if brand != "" {
		if _, err := m.f.WriteAt([]byte(brand+"\x00\x00\x02\x00"+brand+brand), 8); err != nil {
			return "", err
		}
	}
	return ext, nil
}

// ---------------------------------------------------------------- parameter sets

func unescape(n []byte) []byte {
	var out []byte
	z := 0
	for _, b := range n {
		if z >= 2 && b == 3 {
			z = 0
			continue
		}
		if b == 0 {
			z++
		} else {
			z = 0
		}
		out = append(out, b)
	}
	return out
}

func hvcC(vps, sps, pps []byte) []byte {
	raw := append(unescape(sps), make([]byte, 16)...)
	c := append([]byte{1}, raw[3:15]...)
	layers, nested := raw[2]>>1&7+1, raw[2]&1
	c = append(c, 0xF0, 0, 0xFC, 0xFD, 0xF8, 0xF8, 0, 0, layers<<3|nested<<2|3)
	var arr []byte
	count := byte(0)
	for _, p := range []struct {
		t byte
		n []byte
	}{{32, vps}, {33, sps}, {34, pps}} {
		if p.n != nil {
			count++
			arr = append(append(arr, 0x80|p.t), u16s(1, uint16(len(p.n)))...)
			arr = append(arr, p.n...)
		}
	}
	return append(append(c, count), arr...)
}

type bitReader struct {
	b   []byte
	pos int
}

func (r *bitReader) u(n int) (v int) {
	for ; n > 0; n-- {
		v <<= 1
		if r.pos>>3 < len(r.b) {
			v |= int(r.b[r.pos>>3] >> (7 - r.pos&7) & 1)
		}
		r.pos++
	}
	return
}

func (r *bitReader) ue() int {
	z := 0
	for z < 32 && r.u(1) == 0 {
		z++
	}
	return 1<<z - 1 + r.u(z)
}

func (r *bitReader) se() int {
	v := r.ue()
	if v&1 == 1 {
		return (v + 1) / 2
	}
	return -v / 2
}

// spsSize reads the picture size out of a sequence parameter set.
func spsSize(sps []byte, codec byte) (w, h int) {
	r := &bitReader{b: unescape(sps)}
	if codec == 3 {
		r.u(16 + 4)
		sub := r.u(3)
		r.u(1 + 96)
		var flags [8][2]int
		if sub > 0 {
			for i := 0; i < 8; i++ {
				flags[i] = [2]int{r.u(1), r.u(1)}
			}
		}
		for i := 0; i < sub; i++ {
			r.u(88*flags[i][0] + 8*flags[i][1])
		}
		r.ue()
		chroma := r.ue()
		if chroma == 3 {
			r.u(1)
		}
		w, h = r.ue(), r.ue()
		if r.u(1) == 1 {
			cx, cy := 1, 1
			if chroma == 1 || chroma == 2 {
				cx = 2
			}
			if chroma == 1 {
				cy = 2
			}
			w -= cx * (r.ue() + r.ue())
			h -= cy * (r.ue() + r.ue())
		}
	} else {
		r.u(8)
		profile := r.u(8)
		r.u(16)
		r.ue()
		chroma := 1
		switch profile {
		case 100, 110, 122, 244, 44, 83, 86, 118, 128:
			if chroma = r.ue(); chroma == 3 {
				r.u(1)
			}
			r.ue()
			r.ue()
			r.u(1)
			if r.u(1) == 1 {
				lists := 8
				if chroma == 3 {
					lists = 12
				}
				for i := 0; i < lists; i++ {
					if r.u(1) == 0 {
						continue
					}
					size := 16
					if i >= 6 {
						size = 64
					}
					last, next := 8, 8
					for j := 0; j < size; j++ {
						if next != 0 {
							next = (last + r.se() + 256) % 256
						}
						if next != 0 {
							last = next
						}
					}
				}
			}
		}
		r.ue()
		switch r.ue() {
		case 0:
			r.ue()
		case 1:
			r.u(1)
			r.se()
			r.se()
			for n := min(r.ue(), 255); n > 0; n-- {
				r.se()
			}
		}
		r.ue()
		r.u(1)
		w, h = (r.ue()+1)*16, (r.ue()+1)*16
		cy := 2
		if r.u(1) == 0 {
			h *= 2
			cy = 4
			r.u(1)
		}
		r.u(1)
		if r.u(1) == 1 {
			w -= 2 * (r.ue() + r.ue())
			h -= cy * (r.ue() + r.ue())
		}
	}
	if w < 16 || h < 16 || w > 16384 || h > 16384 {
		return 0, 0
	}
	return w, h
}
