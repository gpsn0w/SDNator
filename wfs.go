package main

// WFS 0.4 / 0.5: the filesystem of Xiongmai-type security cameras and DVRs.
// Such a card is healthy, but no computer can mount it, so it looks RAW.
//
// Superblock at 0x3000, then an index of 32-byte descriptors (one per
// fragment), then the fragments themselves. A recording is a chain of
// fragments; its data is a stream of frames, each with a small header.
// Layout: G. Batista, "Analysis and recovery of videos from the WFS file system".

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	wfsSuper    = 0x3000
	wfsDescSize = 32
	wfsMaxFrame = 8 << 20
)

type WFS struct {
	r         *Reader
	Version   string // "" when sector 0 no longer carries the signature
	Block     int64
	FragBytes int64
	Index     int64
	Data      int64
	Count     int64
	desc      []byte
}

type Recording struct {
	Camera     int
	Start, End time.Time
	Frags      []int64
	LastBytes  int64
	Size       int64
	Deleted    bool
	Incomplete bool
}

func wfsTime(v uint32) time.Time {
	y, mo, d := 2000+int(v>>26), int(v>>22&15), int(v>>17&31)
	h, mi, s := int(v>>12&31), int(v>>6&63), int(v&63)
	if mo < 1 || mo > 12 || d < 1 || h > 23 || mi > 59 || s > 59 {
		return time.Time{}
	}
	t := time.Date(y, time.Month(mo), d, h, mi, s, 0, time.Local)
	if t.Day() != d {
		return time.Time{}
	}
	return t
}

// OpenWFS returns nil if the media does not hold a usable WFS index.
func OpenWFS(r *Reader) *WFS {
	w := &WFS{r: r}
	if s := r.Read(0, 6); len(s) == 6 && string(s[:5]) == "WFS0." {
		w.Version = string(s[3:])
	}
	sb := r.Read(wfsSuper, 512)
	if len(sb) < 512 {
		return nil
	}
	f := func(o int) int64 { return int64(le.Uint32(sb[o:])) }
	w.Block = f(0x2C)
	if w.Block < 512 || w.Block > 64<<10 || !pow2(w.Block) || f(0x30) == 0 || f(0x30) > (64<<20)/w.Block {
		return nil
	}
	w.FragBytes = f(0x30) * w.Block
	w.Index, w.Data = f(0x44)*w.Block, f(0x48)*w.Block
	if w.Index <= wfsSuper || w.Data <= w.Index || w.Data >= r.Size {
		return nil
	}
	fits := min((r.Size-w.Data+w.FragBytes-1)/w.FragBytes, (w.Data-w.Index)/wfsDescSize)
	w.Count = f(0x4C)
	if w.Count == 0 || w.Count > fits {
		w.Count = f(0x20)
	}
	if w.Count == 0 || w.Count > fits {
		w.Count = fits
	}
	w.desc = r.Read(w.Index, int(w.Count*wfsDescSize))
	w.Count = int64(len(w.desc)) / wfsDescSize
	if w.Version == "" && len(w.Recordings(false)) == 0 {
		return nil // no signature: demand real recordings as proof
	}
	return w
}

func (w *WFS) d(i int64) []byte { return w.desc[i*wfsDescSize : (i+1)*wfsDescSize] }

func wfsCamera(b byte) int { return (int(b) + 2) / 4 }

// Recordings lists the videos, newest first.
func (w *WFS) Recordings(deleted bool) []*Recording {
	used := make([]bool, w.Count)
	children := map[int64][]int64{} // main descriptor -> its secondary ones
	for i := int64(0); i < w.Count; i++ {
		if d := w.d(i); d[1] == 1 {
			m := int64(le.Uint32(d[24:]))
			children[m] = append(children[m], i)
		}
	}
	begin := func(i int64) uint32 { return le.Uint32(w.d(i)[12:]) }
	var out []*Recording
	finish := func(rec *Recording) {
		last := w.d(rec.Frags[len(rec.Frags)-1])
		rec.LastBytes = int64(le.Uint16(last[22:])) * w.Block
		if rec.LastBytes == 0 || rec.LastBytes > w.FragBytes {
			rec.LastBytes = w.FragBytes
		}
		rec.Size = int64(len(rec.Frags)-1)*w.FragBytes + rec.LastBytes
		out = append(out, rec)
	}
	for i := int64(0); i < w.Count; i++ {
		d := w.d(i)
		if d[1] != 2 && d[1] != 3 {
			continue
		}
		start := wfsTime(begin(i))
		if start.IsZero() {
			continue
		}
		rec := &Recording{Camera: wfsCamera(d[31]), Start: start, End: wfsTime(le.Uint32(d[16:])), Frags: []int64{i}}
		used[i] = true
		want := int64(le.Uint16(d[2:])) + 1
		mine := func(n int64) bool {
			return n < w.Count && !used[n] && w.d(n)[1] == 1 && int64(le.Uint32(w.d(n)[24:])) == i && begin(n) >= begin(i)
		}
		for at := i; int64(len(rec.Frags)) < want; {
			at = int64(le.Uint32(w.d(at)[8:]))
			if !mine(at) {
				break
			}
			used[at] = true
			rec.Frags = append(rec.Frags, at)
		}
		// The camera lost power, or the chain is damaged: collect the rest by owner.
		if int64(len(rec.Frags)) < want || want == 1 {
			var rest []int64
			for _, n := range children[i] {
				if mine(n) {
					rest = append(rest, n)
				}
			}
			sort.Slice(rest, func(a, b int) bool { return begin(rest[a]) < begin(rest[b]) })
			for _, n := range rest {
				used[n] = true
			}
			rec.Frags = append(rec.Frags, rest...)
		}
		rec.Incomplete = int64(len(rec.Frags)) < want
		if e := wfsTime(le.Uint32(w.d(rec.Frags[len(rec.Frags)-1])[16:])); e.After(rec.End) {
			rec.End = e
		}
		finish(rec)
	}
	if deleted {
		// Fragments nobody owns any more. A new recording begins at a key frame.
		var cur *Recording
		flush := func() {
			if cur != nil {
				finish(cur)
			}
			cur = nil
		}
		for i := int64(0); i < w.Count; i++ {
			if a := w.d(i)[1]; used[i] || (a != 0 && a != 1) {
				flush()
				continue
			}
			h := w.r.Read(w.Data+i*w.FragBytes, 16)
			if len(h) == 16 && bytes.Equal(h[:4], []byte{0, 0, 1, 0xFC}) {
				flush()
				if t := wfsTime(le.Uint32(h[8:])); !t.IsZero() {
					cur = &Recording{Start: t, Deleted: true}
				}
			}
			if cur != nil {
				cur.Frags = append(cur.Frags, i)
			}
		}
		flush()
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Start.After(out[b].Start) })
	return out
}

// chainReader streams a recording's fragments one after another.
type chainReader struct {
	w    *WFS
	rec  *Recording
	i    int
	off  int64
	read func(n int64)
}

func (c *chainReader) Read(p []byte) (int, error) {
	if c.i >= len(c.rec.Frags) {
		return 0, io.EOF
	}
	size := c.w.FragBytes
	if c.i == len(c.rec.Frags)-1 {
		size = c.rec.LastBytes
	}
	b := c.w.r.Read(c.w.Data+c.rec.Frags[c.i]*c.w.FragBytes+c.off, int(min(int64(len(p)), size-c.off)))
	if len(b) == 0 {
		c.i, c.off = c.i+1, 0
		return 0, nil
	}
	copy(p, b)
	if c.off += int64(len(b)); c.off >= size {
		c.i, c.off = c.i+1, 0
	}
	if c.read != nil {
		c.read(int64(len(b)))
	}
	return len(b), nil
}

type camFrame struct {
	kind  byte // 'I', 'P' or 'A'
	codec byte // video: 1 MPEG4, 2 H.264, 3 H.265
	fps   int
	w, h  int
	time  time.Time
	rate  int // audio
	data  []byte
}

var camRates = map[byte]int{1: 4000, 2: 8000, 3: 11025, 4: 16000, 5: 20000, 6: 22050, 7: 32000, 8: 44100, 9: 48000}

func startsNAL(b []byte) bool {
	return bytes.HasPrefix(b, []byte{0, 0, 1}) || bytes.HasPrefix(b, []byte{0, 0, 0, 1})
}

// nextFrame returns the next camera frame, resynchronising over damaged data.
func nextFrame(br *bufio.Reader) (*camFrame, error) {
	for {
		win, err := br.Peek(4096)
		if len(win) < 8 {
			if err == nil {
				err = io.EOF
			}
			return nil, err
		}
		i := bytes.Index(win, []byte{0, 0, 1})
		if i != 0 {
			if i < 0 {
				i = len(win) - 2
			}
			br.Discard(i)
			continue
		}
		f := &camFrame{}
		hdr, n := 8, int64(0)
		switch win[3] {
		case 0xFC, 0xFE:
			if len(win) < 16 {
				return nil, io.EOF
			}
			hdr = 16
			n = int64(le.Uint32(win[12:]))
			f.kind, f.codec, f.fps = 'I', win[4]&15, int(win[5]&31)
			f.w, f.h, f.time = int(win[6])*8, int(win[7])*8, wfsTime(le.Uint32(win[8:]))
		case 0xFD:
			n, f.kind = int64(le.Uint32(win[4:])), 'P'
		case 0xFA:
			n, f.kind, f.rate = int64(le.Uint16(win[6:])), 'A', camRates[win[5]]
			if win[4] != 0x0E {
				f.kind = 0 // only G.711 A-law is known
			}
		case 0xF9:
			n = int64(le.Uint16(win[6:]))
		default:
			br.Discard(3)
			continue
		}
		video := f.kind == 'I' || f.kind == 'P'
		if n > wfsMaxFrame || (video && (n < 5 || len(win) < hdr+4 || !startsNAL(win[hdr:]))) {
			br.Discard(3)
			continue
		}
		br.Discard(hdr)
		f.data = make([]byte, n)
		if _, err := io.ReadFull(br, f.data); err != nil {
			return nil, io.EOF
		}
		if f.kind != 0 {
			return f, nil
		}
	}
}

// saveRecording writes one video. ok is false if it holds no playable frames.
func (w *WFS) saveRecording(rec *Recording, stem string, read func(int64), stop func() bool) (path string, size int64, ok bool, err error) {
	br := bufio.NewReaderSize(&chainReader{w: w, rec: rec, read: read}, 1<<20)
	tmp := stem + ".part"
	var m *movie
	defer func() {
		if m != nil {
			m.f.Close()
		}
		if err != nil || !ok {
			os.Remove(tmp)
		}
	}()
	for {
		if stop != nil && stop() {
			break
		}
		f, e := nextFrame(br)
		if e != nil {
			break
		}
		if m == nil {
			if f.kind != 'I' {
				continue // nothing can be decoded before the first key frame
			}
			if err = os.MkdirAll(filepath.Dir(stem), 0o755); err != nil {
				return
			}
			if m, err = newMovie(tmp, f); err != nil {
				return
			}
		}
		if err = m.add(f); err != nil {
			return
		}
	}
	if m == nil || len(m.sizes) == 0 {
		return
	}
	ext, e := m.finish()
	if err = e; err != nil {
		return
	}
	size = m.pos
	if err = m.f.Close(); err != nil {
		return
	}
	m = nil
	path = uniquePath(stem + ext)
	if err = os.Rename(tmp, path); err != nil {
		return
	}
	if !rec.End.IsZero() {
		os.Chtimes(path, rec.End, rec.End)
	}
	return path, size, true, nil
}

// Extract saves the recordings, one folder per camera and day.
func (w *WFS) Extract(recs []*Recording, outDir string, progress func(files int, done int64), stop func() bool) *ExtractStats {
	st := &ExtractStats{}
	var done int64
	for _, rec := range recs {
		if stop != nil && stop() {
			break
		}
		if freeSpace(outDir) < rec.Size+50<<20 {
			st.Err = errNoSpace
			break
		}
		dir := filepath.Join(outDir, fmt.Sprintf(T("Camera %d"), rec.Camera))
		if rec.Deleted {
			dir = filepath.Join(outDir, T("Deleted"))
		}
		name := rec.Start.Format("15-04-05")
		if rec.End.After(rec.Start) {
			name += rec.End.Format("_15-04-05")
		}
		stem := filepath.Join(dir, rec.Start.Format("2006-01-02"), name)
		before, bad := done, w.r.BadBytes
		_, size, ok, err := w.saveRecording(rec, stem, func(n int64) {
			done += n
			if progress != nil {
				progress(st.Files, done)
			}
		}, stop)
		done = before + rec.Size
		if err != nil {
			st.Err = err
			break
		}
		if !ok {
			if !rec.Deleted && !(stop != nil && stop()) {
				st.Failed++
				st.note(rec.Start.Format("2006-01-02 15:04:05") + ": " + T("no readable video inside"))
			}
			continue
		}
		st.Files++
		st.Bytes += size
		if rec.Deleted {
			st.Deleted++
		}
		if rec.Incomplete || w.r.BadBytes > bad {
			st.Partial++
			st.note(rec.Start.Format("2006-01-02 15:04:05") + ": " + T("parts of the recording are missing"))
		}
	}
	return st
}
