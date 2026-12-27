package main

// Signature-based file carving ("deep scan"). Works without any filesystem:
// every sector start is checked for a known header, then the file's real
// length is worked out from its own structure (JPEG markers, PNG chunks, MP4
// boxes, TIFF/RAW IFDs, ZIP central directory …), so files come out whole.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const mib = int64(1 << 20)

// buf gives windowed random access relative to a file's start.
type buf struct {
	r      *Reader
	base   int64
	ws     int64
	wd     []byte
	window int64
}

func newBuf(r *Reader, base int64) *buf { return &buf{r: r, base: base, ws: -1, window: mib} }

func (b *buf) avail() int64 { return b.r.Size - b.base }

// get returns n bytes at relative offset off (shorter at end of media).
func (b *buf) get(off int64, n int) []byte {
	if off < 0 || n <= 0 {
		return nil
	}
	if b.ws >= 0 && b.ws <= off && off+int64(n) <= b.ws+int64(len(b.wd)) {
		return b.wd[off-b.ws : off-b.ws+int64(n)]
	}
	if int64(n) > b.window {
		return b.r.Read(b.base+off, n)
	}
	start := off - off%Sector
	b.ws = start
	b.wd = b.r.Read(b.base+start, int(b.window))
	if off-start >= int64(len(b.wd)) {
		return nil
	}
	return b.wd[off-start : min(off-start+int64(n), int64(len(b.wd)))]
}

func (b *buf) u16(off int64, big bool) int64 {
	x := b.get(off, 2)
	if len(x) < 2 {
		return -1
	}
	if big {
		return int64(be.Uint16(x))
	}
	return int64(le.Uint16(x))
}

func (b *buf) u32(off int64, big bool) int64 {
	x := b.get(off, 4)
	if len(x) < 4 {
		return -1
	}
	if big {
		return int64(be.Uint32(x))
	}
	return int64(le.Uint32(x))
}

type carved struct {
	size int64
	ext  string
	date string
}

// ---------------------------------------------------------------- JPEG

func exifDate(t []byte) string {
	defer func() { recover() }()
	if len(t) < 8 {
		return ""
	}
	big := t[0] == 'M'
	u16 := func(o int) int {
		if big {
			return int(be.Uint16(t[o:]))
		}
		return int(le.Uint16(t[o:]))
	}
	u32 := func(o int) int {
		if big {
			return int(be.Uint32(t[o:]))
		}
		return int(le.Uint32(t[o:]))
	}
	var best string
	exif := 0
	scan := func(o int, want int) {
		n := u16(o)
		for i := 0; i < min(n, 300); i++ {
			e := o + 2 + 12*i
			tag, cnt, val := u16(e), u32(e+4), u32(e+8)
			if tag == 0x8769 {
				exif = val
			}
			if (tag == want || tag == 0x9003) && cnt >= 19 && val+19 <= len(t) {
				best = string(t[val : val+19])
			}
		}
	}
	scan(u32(4), 0x0132)
	if exif > 0 {
		scan(exif, 0x9003)
	}
	if d, err := time.Parse("2006:01:02 15:04:05", best); err == nil {
		return d.Format("20060102_150405")
	}
	return ""
}

// jpegMarker finds the next real marker (0xFF followed by something other
// than 0x00 stuffing, a restart marker or a fill byte) in entropy-coded data.
func jpegMarker(b []byte) int {
	for i := 0; i+1 < len(b); {
		k := bytes.IndexByte(b[i:], 0xFF)
		if k < 0 || i+k+1 >= len(b) {
			return -1
		}
		i += k
		n := b[i+1]
		if n != 0x00 && n != 0xFF && (n < 0xD0 || n > 0xD7) {
			return i
		}
		i++
	}
	return -1
}

func carveJPEG(b *buf) *carved {
	switch b.get(3, 1)[0] {
	case 0xE0, 0xE1, 0xE2, 0xE8, 0xED, 0xEE, 0xDB, 0xFE, 0xC0, 0xC4:
	default:
		return nil
	}
	pos := int64(2)
	limit := min(b.avail(), 80*mib)
	date := ""
	sos := false
	for pos < limit {
		m := b.get(pos, 4)
		if len(m) < 2 || m[0] != 0xFF {
			return nil
		}
		mk := m[1]
		switch {
		case mk == 0xD9:
			if sos {
				return &carved{pos + 2, "jpg", date}
			}
			return nil
		case mk == 0xFF:
			pos++
			continue
		case (mk >= 0xD0 && mk <= 0xD7) || mk == 0x01:
			pos += 2
			continue
		case mk == 0xD8 || len(m) < 4:
			return nil
		}
		ln := int64(m[2])<<8 | int64(m[3])
		if ln < 2 {
			return nil
		}
		if mk == 0xE1 && date == "" {
			seg := b.get(pos+4, int(min(ln-2, 65536)))
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				date = exifDate(seg[6:])
			}
		}
		pos += 2 + ln
		if mk == 0xDA {
			sos = true
			for pos < limit {
				chunk := b.get(pos, 256<<10)
				if len(chunk) < 2 {
					return nil
				}
				if k := jpegMarker(chunk); k >= 0 {
					pos += int64(k)
					break
				}
				pos += int64(len(chunk) - 1)
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------- PNG / GIF / BMP

func isAlpha4(t []byte) bool {
	for _, c := range t {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return len(t) == 4
}

func carvePNG(b *buf) *carved {
	pos := int64(8)
	first := true
	for pos < min(b.avail(), 512*mib) {
		h := b.get(pos, 8)
		if len(h) < 8 {
			return nil
		}
		ln := int64(be.Uint32(h))
		typ := h[4:8]
		if !isAlpha4(typ) || ln > 256*mib || (first && string(typ) != "IHDR") {
			return nil
		}
		first = false
		pos += 12 + ln
		if string(typ) == "IEND" {
			return &carved{pos, "png", ""}
		}
	}
	return nil
}

func carveGIF(b *buf) *carved {
	h := b.get(0, 13)
	if len(h) < 13 {
		return nil
	}
	pos := int64(13)
	if h[10]&0x80 != 0 {
		pos += 3 << ((h[10] & 7) + 1)
	}
	limit := min(b.avail(), 64*mib)
	skip := func(p int64) int64 {
		for p < limit {
			n := b.get(p, 1)
			if len(n) == 0 {
				return -1
			}
			if n[0] == 0 {
				return p + 1
			}
			p += 1 + int64(n[0])
		}
		return -1
	}
	frames := 0
	for pos >= 0 && pos < limit {
		t := b.get(pos, 1)
		if len(t) == 0 {
			return nil
		}
		switch t[0] {
		case 0x3B:
			if frames > 0 {
				return &carved{pos + 1, "gif", ""}
			}
			return nil
		case 0x21:
			pos = skip(pos + 2)
		case 0x2C:
			d := b.get(pos, 10)
			if len(d) < 10 {
				return nil
			}
			pos += 11
			if d[9]&0x80 != 0 {
				pos += 3 << ((d[9] & 7) + 1)
			}
			pos = skip(pos)
			frames++
		default:
			return nil
		}
	}
	return nil
}

func carveBMP(b *buf) *carved {
	h := b.get(0, 30)
	if len(h) < 30 {
		return nil
	}
	size, res, dataoff, dib := int64(le.Uint32(h[2:])), le.Uint32(h[6:]), le.Uint32(h[10:]), le.Uint32(h[14:])
	if res != 0 || dataoff < 26 || dataoff > 2048 || size < 64 || size > 512*mib || size > b.avail() {
		return nil
	}
	switch dib {
	case 40, 52, 56, 108, 124:
		w, hh := int32(le.Uint32(h[18:])), int32(le.Uint32(h[22:]))
		if hh < 0 {
			hh = -hh
		}
		if w <= 0 || w >= 65536 || hh == 0 || hh >= 65536 {
			return nil
		}
	case 12:
	default:
		return nil
	}
	return &carved{size, "bmp", ""}
}

// ---------------------------------------------------------------- PDF / ZIP / 7z

func carvePDF(b *buf) *carved {
	last := int64(-1)
	limit := min(b.avail(), 1024*mib)
	for pos := int64(0); pos < limit; pos += mib {
		chunk := b.get(pos, int(mib+8))
		if len(chunk) == 0 {
			break
		}
		if pos > 0 && bytes.HasPrefix(chunk, []byte("%PDF-")) {
			break
		}
		if i := bytes.LastIndex(chunk[:min(len(chunk), int(mib+5))], []byte("%%EOF")); i >= 0 {
			last = pos + int64(i) + 5
		} else if last >= 0 && pos-last > 2*mib {
			break
		}
	}
	if last < 0 {
		return nil
	}
	t := b.get(last, 2)
	if bytes.HasPrefix(t, []byte("\r\n")) {
		last += 2
	} else if len(t) > 0 && (t[0] == '\n' || t[0] == '\r') {
		last++
	}
	return &carved{last, "pdf", ""}
}

func carveZIP(b *buf) *carved {
	limit := min(b.avail(), 4096*mib)
	sig := []byte("PK\x05\x06")
	for pos := int64(0); pos < limit; pos += mib {
		chunk := b.get(pos, int(mib+22))
		if len(chunk) < 22 {
			return nil
		}
		for i := 0; ; {
			k := bytes.Index(chunk[i:], sig)
			if k < 0 || i+k >= int(mib) {
				break
			}
			i += k
			e := b.get(pos+int64(i), 22)
			if len(e) < 22 {
				return nil
			}
			cdSize, cdOff, clen := int64(le.Uint32(e[12:])), int64(le.Uint32(e[16:])), int64(le.Uint16(e[20:]))
			here := pos + int64(i)
			if cdOff+cdSize == here || cdOff == 0xFFFFFFFF {
				end := here + 22 + clen
				return &carved{end, zipExt(b, cdOff, cdSize), ""}
			}
			i++
		}
	}
	return nil
}

func zipExt(b *buf, cdOff, cdSize int64) string {
	if first := b.get(30, 64); bytes.HasPrefix(first, []byte("mimetype")) {
		mt := string(b.get(38, 80))
		switch {
		case strings.Contains(mt, "opendocument.text"):
			return "odt"
		case strings.Contains(mt, "opendocument.spreadsheet"):
			return "ods"
		case strings.Contains(mt, "opendocument.presentation"):
			return "odp"
		case strings.Contains(mt, "epub"):
			return "epub"
		}
	}
	if cdOff != 0xFFFFFFFF && cdSize < 16*mib {
		cd := b.get(cdOff, int(cdSize))
		for _, kv := range [][2]string{{"word/", "docx"}, {"xl/", "xlsx"}, {"ppt/", "pptx"},
			{"AndroidManifest.xml", "apk"}, {"META-INF/MANIFEST.MF", "jar"}} {
			if bytes.Contains(cd, []byte(kv[0])) {
				return kv[1]
			}
		}
	}
	return "zip"
}

func carve7z(b *buf) *carved {
	h := b.get(0, 32)
	if len(h) < 32 {
		return nil
	}
	off, size := int64(le.Uint64(h[12:])), int64(le.Uint64(h[20:]))
	total := 32 + off + size
	if size <= 0 || size > 64*mib || off < 0 || total > b.avail() {
		return nil
	}
	return &carved{total, "7z", ""}
}

// ---------------------------------------------------------------- ISO-BMFF

var brands = map[string]string{"qt  ": "mov", "heic": "heic", "heix": "heic", "hevc": "heic", "heim": "heic",
	"heis": "heic", "mif1": "heic", "msf1": "heic", "avif": "avif", "M4A ": "m4a", "M4B ": "m4b",
	"M4V ": "m4v", "3gp4": "3gp", "3gp5": "3gp", "3gp6": "3gp", "3g2a": "3g2", "crx ": "cr3"}

func boxType(t []byte) bool {
	if len(t) != 4 {
		return false
	}
	for _, c := range t {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == ' ' || c == 0xA9 || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func carveISOBMFF(b *buf) *carved {
	h := b.get(0, 16)
	if len(h) < 16 {
		return nil
	}
	fsz := int64(be.Uint32(h))
	if fsz < 8 || fsz > 512 {
		return nil
	}
	ext := brands[string(h[8:12])]
	if ext == "" {
		ext = "mp4"
	}
	var pos int64
	payload := false
	for pos < b.avail() {
		bh := b.get(pos, 16)
		if len(bh) < 8 || !boxType(bh[4:8]) {
			break
		}
		sz := int64(be.Uint32(bh))
		if sz == 1 {
			if len(bh) < 16 {
				break
			}
			sz = int64(be.Uint64(bh[8:]))
		} else if sz == 0 {
			break
		}
		if sz < 8 || pos+sz > b.avail() {
			break
		}
		switch string(bh[4:8]) {
		case "moov", "mdat", "meta", "moof":
			payload = true
		}
		pos += sz
	}
	if !payload || pos <= fsz {
		return nil
	}
	return &carved{pos, ext, ""}
}

// ---------------------------------------------------------------- RIFF

func carveRIFF(b *buf) *carved {
	h := b.get(0, 12)
	if len(h) < 12 {
		return nil
	}
	ext := map[string]string{"AVI ": "avi", "WAVE": "wav", "WEBP": "webp", "RMID": "mid"}[string(h[8:12])]
	if ext == "" {
		return nil
	}
	size := int64(le.Uint32(h[4:])) + 8
	if size < 44 || size > b.avail() {
		return nil
	}
	total := size + size&1
	for ext == "avi" { // OpenDML: more RIFF AVIX chunks may follow
		nh := b.get(total, 12)
		if len(nh) == 12 && string(nh[:4]) == "RIFF" && string(nh[8:12]) == "AVIX" {
			total += int64(le.Uint32(nh[4:])) + 8
		} else {
			break
		}
	}
	return &carved{total, ext, ""}
}

// ---------------------------------------------------------------- TIFF & camera RAW

var tsize = map[int64]int64{1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 1, 7: 1, 8: 2, 9: 4, 10: 8, 11: 4, 12: 8, 13: 4}

func carveTIFF(b *buf) *carved {
	h := b.get(0, 16)
	if len(h) < 16 {
		return nil
	}
	big := h[0] == 'M'
	first := b.u32(4, big)
	if first < 8 || first >= 64*mib {
		return nil
	}
	end := int64(8)
	var make_ string
	dng := false
	date := ""
	todo := []int64{first}
	seen := map[int64]bool{}
	ifds := 0
	arr := func(typ, cnt, val int64, raw []byte) []int64 {
		w := map[int64]int64{3: 2, 4: 4, 13: 4}[typ]
		if w == 0 {
			return nil
		}
		data := raw
		if w*cnt > 4 {
			data = b.get(val, int(w*cnt))
		}
		if int64(len(data)) < w*cnt {
			return nil
		}
		out := make([]int64, cnt)
		for i := range out {
			if w == 2 {
				if big {
					out[i] = int64(be.Uint16(data[2*i:]))
				} else {
					out[i] = int64(le.Uint16(data[2*i:]))
				}
			} else if big {
				out[i] = int64(be.Uint32(data[4*i:]))
			} else {
				out[i] = int64(le.Uint32(data[4*i:]))
			}
		}
		return out
	}
	for len(todo) > 0 && ifds < 64 {
		o := todo[0]
		todo = todo[1:]
		if seen[o] || o <= 0 || o >= b.avail() {
			continue
		}
		seen[o] = true
		ifds++
		n := b.u16(o, big)
		if n <= 0 || n > 1000 {
			if ifds == 1 {
				return nil
			}
			continue
		}
		blk := b.get(o+2, int(12*n+4))
		if int64(len(blk)) < 12*n {
			continue
		}
		end = max(end, o+2+12*n+4)
		offs := map[int64][]int64{}
		for i := int64(0); i < n; i++ {
			e := blk[12*i:]
			var tag, typ, cnt, val int64
			if big {
				tag, typ, cnt, val = int64(be.Uint16(e)), int64(be.Uint16(e[2:])), int64(be.Uint32(e[4:])), int64(be.Uint32(e[8:]))
			} else {
				tag, typ, cnt, val = int64(le.Uint16(e)), int64(le.Uint16(e[2:])), int64(le.Uint32(e[4:])), int64(le.Uint32(e[8:]))
			}
			raw := e[8:12]
			w, ok := tsize[typ]
			if !ok {
				if ifds == 1 {
					return nil
				}
				continue
			}
			sz := w * cnt
			if sz > 4 && val+sz <= b.avail() {
				end = max(end, val+sz)
			}
			switch tag {
			case 0x010F:
				if sz > 4 {
					make_ = strings.ToUpper(string(b.get(val, int(min(cnt, 32)))))
				} else {
					make_ = strings.ToUpper(string(raw[:min(cnt, 4)]))
				}
			case 0xC612:
				dng = true
			case 0x0111, 0x0117, 0x0144, 0x0145, 0x0201, 0x0202:
				offs[tag] = arr(typ, min(cnt, 100000), val, raw)
			case 0x014A, 0x8769:
				t := typ
				if t != 4 && t != 13 {
					t = 4
				}
				todo = append(todo, arr(t, min(cnt, 32), val, raw)...)
			case 0x0132:
				if date == "" && cnt >= 19 {
					if d, err := time.Parse("2006:01:02 15:04:05", string(b.get(val, 19))); err == nil {
						date = d.Format("20060102_150405")
					}
				}
			}
		}
		for _, p := range [][2]int64{{0x0111, 0x0117}, {0x0144, 0x0145}, {0x0201, 0x0202}} {
			so, sc := offs[p[0]], offs[p[1]]
			for i := 0; i < min(len(so), len(sc)); i++ {
				if so[i]+sc[i] <= b.avail() {
					end = max(end, so[i]+sc[i])
				}
			}
		}
		if int64(len(blk)) >= 12*n+4 {
			var nxt int64
			if big {
				nxt = int64(be.Uint32(blk[12*n:]))
			} else {
				nxt = int64(le.Uint32(blk[12*n:]))
			}
			if nxt > 0 {
				todo = append(todo, nxt)
			}
		}
	}
	if end < 1024 {
		return nil
	}
	ext := "tif"
	switch {
	case string(h[:4]) == "IIRO" || string(h[:4]) == "IIRS" || strings.Contains(make_, "OLYMPUS"):
		ext = "orf"
	case string(h[8:10]) == "CR":
		ext = "cr2"
	case dng:
		ext = "dng"
	case strings.Contains(make_, "NIKON"):
		ext = "nef"
	case strings.Contains(make_, "SONY"):
		ext = "arw"
	case strings.Contains(make_, "PENTAX") || strings.Contains(make_, "RICOH"):
		ext = "pef"
	}
	return &carved{end, ext, date}
}

func carveRAF(b *buf) *carved {
	h := b.get(0, 108)
	if len(h) < 108 || string(h[:16]) != "FUJIFILMCCD-RAW " {
		return nil
	}
	var end int64
	for i := 0; i < 3; i++ {
		o, l := int64(be.Uint32(h[84+8*i:])), int64(be.Uint32(h[88+8*i:]))
		end = max(end, o+l)
	}
	if end > b.avail() || end < 1024 {
		return nil
	}
	return &carved{end, "raf", ""}
}

// ---------------------------------------------------------------- MP3

var br1 = []int64{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
var br2 = []int64{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}
var srs = map[byte][]int64{3: {44100, 48000, 32000}, 2: {22050, 24000, 16000}, 0: {11025, 12000, 8000}}

func carveMP3(b *buf) *carved {
	h := b.get(0, 10)
	if len(h) < 10 || h[3] > 4 || (h[6]|h[7]|h[8]|h[9])&0x80 != 0 {
		return nil
	}
	pos := 10 + (int64(h[6])<<21 | int64(h[7])<<14 | int64(h[8])<<7 | int64(h[9]))
	if h[5]&0x10 != 0 {
		pos += 10
	}
	frames := 0
	limit := min(b.avail(), 256*mib)
	for pos < limit {
		f := b.get(pos, 4)
		if len(f) < 4 {
			break
		}
		if string(f[:3]) == "TAG" {
			pos += 128
			break
		}
		if f[0] != 0xFF || f[1]&0xE0 != 0xE0 {
			break
		}
		ver, layer, bri, sri, pad := (f[1]>>3)&3, (f[1]>>1)&3, f[2]>>4, (f[2]>>2)&3, int64((f[2]>>1)&1)
		if ver == 1 || layer != 1 || bri == 0 || bri == 15 || sri == 3 {
			break
		}
		table, k := br2, int64(72)
		if ver == 3 {
			table, k = br1, 144
		}
		ln := k*table[bri]*1000/srs[ver][sri] + pad
		if ln < 24 {
			break
		}
		pos += ln
		frames++
	}
	if frames < 10 {
		return nil
	}
	return &carved{pos, "mp3", ""}
}

// ---------------------------------------------------------------- Matroska / WebM

func vint(b []byte, o int, keepMarker bool) (int64, int) {
	if o >= len(b) || b[o] == 0 {
		return -1, 0
	}
	first := b[o]
	ln, mask := 1, byte(0x80)
	for first&mask == 0 {
		mask >>= 1
		ln++
	}
	if o+ln > len(b) {
		return -1, 0
	}
	v := int64(first)
	if !keepMarker {
		v = int64(first & (mask - 1))
	}
	for i := 1; i < ln; i++ {
		v = v<<8 | int64(b[o+i])
	}
	return v, ln
}

func carveEBML(b *buf) *carved {
	h := b.get(0, 64)
	_, idl := vint(h, 0, true)
	hsz, sl := vint(h, idl, false)
	if hsz < 0 || hsz > 256 {
		return nil
	}
	hdr := b.get(0, idl+sl+int(hsz))
	ext := ""
	if bytes.Contains(hdr, []byte("webm")) {
		ext = "webm"
	} else if bytes.Contains(hdr, []byte("matroska")) {
		ext = "mkv"
	} else {
		return nil
	}
	pos := int64(idl + sl + int(hsz))
	s := b.get(pos, 16)
	sid, l1 := vint(s, 0, true)
	if sid != 0x18538067 {
		return nil
	}
	ssz, l2 := vint(s, l1, false)
	if ssz < 0 || ssz == int64(1)<<(7*l2)-1 {
		return nil
	}
	total := pos + int64(l1+l2) + ssz
	if total > b.avail() {
		return nil
	}
	return &carved{total, ext, ""}
}

// ---------------------------------------------------------------- registry

type sig struct {
	magic []byte
	at    int
	fn    func(*buf) *carved
}

var sigs = []sig{
	{[]byte("\xff\xd8\xff"), 0, carveJPEG},
	{[]byte("\x89PNG\r\n\x1a\n"), 0, carvePNG},
	{[]byte("GIF87a"), 0, carveGIF},
	{[]byte("GIF89a"), 0, carveGIF},
	{[]byte("BM"), 0, carveBMP},
	{[]byte("%PDF-"), 0, carvePDF},
	{[]byte("PK\x03\x04"), 0, carveZIP},
	{[]byte("7z\xbc\xaf\x27\x1c"), 0, carve7z},
	{[]byte("ftyp"), 4, carveISOBMFF},
	{[]byte("RIFF"), 0, carveRIFF},
	{[]byte("II*\x00"), 0, carveTIFF},
	{[]byte("MM\x00*"), 0, carveTIFF},
	{[]byte("IIRO"), 0, carveTIFF},
	{[]byte("IIRS"), 0, carveTIFF},
	{[]byte("FUJIFILMCCD-RAW "), 0, carveRAF},
	{[]byte("ID3"), 0, carveMP3},
	{[]byte("\x1a\x45\xdf\xa3"), 0, carveEBML},
}

var category = map[string]string{
	"jpg": "Photos", "png": "Photos", "gif": "Photos", "bmp": "Photos", "heic": "Photos", "avif": "Photos",
	"webp": "Photos", "tif": "Photos",
	"cr2": "RAW", "cr3": "RAW", "nef": "RAW", "arw": "RAW", "dng": "RAW", "orf": "RAW", "pef": "RAW", "raf": "RAW",
	"mp4": "Videos", "mov": "Videos", "avi": "Videos", "3gp": "Videos", "3g2": "Videos", "m4v": "Videos",
	"mkv": "Videos", "webm": "Videos",
	"mp3": "Audio", "wav": "Audio", "m4a": "Audio", "m4b": "Audio", "mid": "Audio",
	"pdf": "Documents", "docx": "Documents", "xlsx": "Documents", "pptx": "Documents", "odt": "Documents",
	"ods": "Documents", "odp": "Documents", "epub": "Documents",
	"zip": "Archives", "7z": "Archives", "apk": "Archives", "jar": "Archives",
}

type CarveStats struct {
	Found int
	Bytes int64
	ByExt map[string]int
	Err   error `json:"-"`
}

func (c *CarveStats) Summary() string {
	var parts []string
	for _, k := range sortedKeys(c.ByExt) {
		parts = append(parts, fmt.Sprintf("%s:%d", k, c.ByExt[k]))
	}
	return strings.Join(parts, "  ")
}

// Carve scans [start,end) and writes every file found under outDir.
// types may contain extensions ("jpg") or categories ("Videos"); empty = all.
func Carve(r *Reader, outDir string, types map[string]bool, progress func(done, total int64, st *CarveStats), stop func() bool) *CarveStats {
	st := &CarveStats{ByExt: map[string]int{}}
	by2 := map[string][]sig{}
	var ftyp []sig
	for _, s := range sigs {
		if s.at == 0 {
			by2[string(s.magic[:2])] = append(by2[string(s.magic[:2])], s)
		} else {
			ftyp = append(ftyp, s)
		}
	}
	const chunk = 8 << 20
	var skipUntil int64
	for pos := int64(0); pos < r.Size; {
		if stop != nil && stop() {
			break
		}
		data := r.Read(pos, int(min(chunk, r.Size-pos)))
		if len(data) == 0 {
			break
		}
		for off := 0; off < len(data); off += Sector {
			abs := pos + int64(off)
			if abs < skipUntil || off+8 > len(data) {
				continue
			}
			cands := by2[string(data[off:off+2])]
			if string(data[off+4:off+8]) == "ftyp" {
				cands = append(append([]sig{}, cands...), ftyp...)
			}
			for _, s := range cands {
				if s.at == 0 {
					hdr := data[off:min(off+len(s.magic), len(data))]
					if len(hdr) < len(s.magic) {
						hdr = r.Read(abs, len(s.magic))
					}
					if !bytes.Equal(hdr, s.magic) {
						continue
					}
				}
				res := safeCarve(s.fn, newBuf(r, abs))
				if res == nil || res.size <= 0 {
					continue
				}
				if len(types) > 0 && !types[res.ext] && !types[category[res.ext]] && !types[T(category[res.ext])] {
					break
				}
				if saveCarved(r, outDir, abs, res, st); st.Err != nil {
					return st
				}
				skipUntil = abs + res.size
				break
			}
		}
		pos += int64(len(data))
		if progress != nil {
			progress(min(pos, r.Size), r.Size, st)
		}
	}
	return st
}

func safeCarve(fn func(*buf) *carved, b *buf) (res *carved) {
	defer func() {
		if recover() != nil {
			res = nil
		}
	}()
	return fn(b)
}

func saveCarved(r *Reader, outDir string, off int64, c *carved, st *CarveStats) {
	cat := category[c.ext]
	if cat == "" {
		cat = "Other"
	}
	dir := filepath.Join(outDir, T(cat), strings.ToUpper(c.ext))
	os.MkdirAll(dir, 0o755)
	stem := fmt.Sprintf("f%09d", off/Sector)
	if c.date != "" {
		stem = fmt.Sprintf("%s_%09d", c.date, off/Sector)
	}
	path := filepath.Join(dir, stem+"."+c.ext)
	f, err := os.Create(path)
	if err != nil {
		st.Err = err
		return
	}
	for p, left := off, c.size; left > 0; {
		n := min(left, 8*mib)
		if _, err := f.Write(r.Read(p, int(n))); err != nil {
			f.Close()
			os.Remove(path)
			st.Err = err
			return
		}
		p += n
		left -= n
	}
	f.Close()
	if c.date != "" {
		if t, err := time.ParseInLocation("20060102_150405", c.date, time.Local); err == nil {
			os.Chtimes(path, t, t)
		}
	}
	st.Found++
	st.Bytes += c.size
	st.ByExt[c.ext]++
}
