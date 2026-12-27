package main

// FAT12/16/32 and exFAT readers that work on a damaged volume.
//
// They start from a boot sector found anywhere (primary, backup or rebuilt
// geometry), merge the two FAT copies sector by sector when one is damaged,
// walk the directory tree (optionally with deleted entries) and copy files
// out while tolerating broken cluster chains and unreadable sectors.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
)

const maxDirBytes = 8 << 20

type Entry struct {
	Name     string
	IsDir    bool
	Size     int64
	First    int64
	MTime    time.Time
	Deleted  bool
	Contig   bool // exFAT NoFatChain
	Children []*Entry
}

type ExtractStats struct {
	Files, Dirs, Deleted, Partial, Failed int
	Bytes                                 int64
	Problems                              []string
	Err                                   error `json:"-"` // the output disk failed or is full
}

func (s *ExtractStats) note(m string) {
	if len(s.Problems) < 500 {
		s.Problems = append(s.Problems, m)
	}
}

type FS struct {
	r            *Reader
	Kind         string // FAT12 FAT16 FAT32 exFAT
	ClusterSize  int64
	ClusterCount int64
	DataOff      int64
	RootClus     int64
	RootDirOff   int64 // FAT12/16 fixed root
	RootDirBytes int64
	Label        string
	fat          []uint32
}

func mergeFatCopies(copies [][]byte) []byte {
	if len(copies) == 1 || bytes.Equal(copies[0], copies[1]) {
		return copies[0]
	}
	a, b := copies[0], copies[1]
	out := append([]byte(nil), a...)
	zero := make([]byte, 512)
	for i := 0; i+512 <= len(a) && i+512 <= len(b); i += 512 {
		if bytes.Equal(a[i:i+512], zero) && !bytes.Equal(b[i:i+512], zero) {
			copy(out[i:], b[i:i+512])
		}
	}
	return out
}

func (fs *FS) loadFat(offsets []int64, fatBytes int64) {
	var need int64
	switch fs.Kind {
	case "FAT12":
		need = (fs.ClusterCount+2)*3/2 + 2
	case "FAT16":
		need = (fs.ClusterCount + 2) * 2
	default:
		need = (fs.ClusterCount + 2) * 4
	}
	n := min(fatBytes, need+512)
	var copies [][]byte
	for _, o := range offsets {
		copies = append(copies, fs.r.Read(o, int(n)))
	}
	raw := mergeFatCopies(copies)
	switch fs.Kind {
	case "FAT32", "exFAT":
		fs.fat = make([]uint32, len(raw)/4)
		for i := range fs.fat {
			v := le.Uint32(raw[i*4:])
			if fs.Kind == "FAT32" {
				v &= 0x0FFFFFFF
			}
			fs.fat[i] = v
		}
	case "FAT16":
		fs.fat = make([]uint32, len(raw)/2)
		for i := range fs.fat {
			fs.fat[i] = uint32(le.Uint16(raw[i*2:]))
		}
	default:
		for c := int64(0); c < fs.ClusterCount+2; c++ {
			o := c * 3 / 2
			if o+1 >= int64(len(raw)) {
				break
			}
			v := uint32(raw[o]) | uint32(raw[o+1])<<8
			if c&1 == 1 {
				v >>= 4
			} else {
				v &= 0xFFF
			}
			fs.fat = append(fs.fat, v)
		}
	}
}

func NewFatFS(r *Reader, start int64, bi *BootInfo) *FS {
	bps := bi.Bps
	fat0 := start + bi.Res*bps
	var offs []int64
	for i := int64(0); i < bi.NFats; i++ {
		offs = append(offs, fat0+i*bi.FatSz*bps)
	}
	data := start + bi.FirstData*bps
	fs := &FS{r: r, Kind: bi.FsType, ClusterSize: bps * bi.Spc, DataOff: data, RootClus: bi.RootClus,
		RootDirOff: fat0 + bi.NFats*bi.FatSz*bps, RootDirBytes: bi.Rds * bps, Label: bi.Label}
	fs.ClusterCount = min(bi.Clusters, max(0, (r.Size-data)/fs.ClusterSize)+1)
	if fs.Kind != "FAT32" {
		fs.RootClus = 0
	}
	fs.loadFat(offs, bi.FatSz*bps)
	return fs
}

func NewFatFSGeom(r *Reader, g *Geometry) *FS {
	fs := &FS{r: r, Kind: "FAT32", ClusterSize: g.ClusterSize, ClusterCount: g.ClusterCount,
		DataOff: g.DataOff, RootClus: g.RootClus}
	fs.loadFat(g.FatOffsets, g.FatBytes)
	return fs
}

func NewExFatFS(r *Reader, start int64, bi *BootInfo) *FS {
	bps := bi.Bps
	fs := &FS{r: r, Kind: "exFAT", ClusterSize: bps * bi.Spc, DataOff: start + bi.HeapOffset*bps,
		RootClus: bi.RootClus}
	fs.ClusterCount = min(bi.ClusterCount, max(0, (r.Size-fs.DataOff)/fs.ClusterSize)+1)
	var offs []int64
	for i := int64(0); i < bi.NFats; i++ {
		offs = append(offs, start+(bi.FatOffset+i*bi.FatLen)*bps)
	}
	fs.loadFat(offs, bi.FatLen*bps)
	return fs
}

func (fs *FS) clusterOff(c int64) int64 { return fs.DataOff + (c-2)*fs.ClusterSize }
func (fs *FS) valid(c int64) bool       { return c >= 2 && c < fs.ClusterCount+2 }
func (fs *FS) next(c int64) int64 {
	if c < int64(len(fs.fat)) {
		return int64(fs.fat[c])
	}
	return 0
}

// chain follows the FAT; when the chain breaks, the rest is assumed contiguous.
func (fs *FS) chain(start, need int64) ([]int64, bool) {
	var out []int64
	seen := map[int64]bool{}
	c := start
	intact := true
	for int64(len(out)) < need {
		if !fs.valid(c) || seen[c] {
			intact = false
			break
		}
		out = append(out, c)
		seen[c] = true
		if int64(len(out)) >= need {
			break
		}
		v := fs.next(c)
		if fs.valid(v) && !seen[v] {
			c = v
			continue
		}
		intact = false
		break
	}
	if int64(len(out)) < need {
		c = start
		if len(out) > 0 {
			c = out[len(out)-1] + 1
		}
		for int64(len(out)) < need && fs.valid(c) {
			out = append(out, c)
			c++
		}
	}
	return out, intact
}

func (fs *FS) runs(clusters []int64) [][2]int64 {
	var res [][2]int64
	for _, c := range clusters {
		off := fs.clusterOff(c)
		if k := len(res); k > 0 && res[k-1][0]+res[k-1][1] == off {
			res[k-1][1] += fs.ClusterSize
		} else {
			res = append(res, [2]int64{off, fs.ClusterSize})
		}
	}
	return res
}

func (fs *FS) readRuns(clusters []int64) []byte {
	var out []byte
	for _, r := range fs.runs(clusters) {
		out = append(out, fs.r.Read(r[0], int(r[1]))...)
	}
	return out
}

func (fs *FS) fileClusters(e *Entry) ([]int64, bool) {
	need := (e.Size + fs.ClusterSize - 1) / fs.ClusterSize
	if need == 0 {
		return nil, true
	}
	if e.Contig || e.Deleted {
		var cl []int64
		for c := e.First; c < e.First+need; c++ {
			if fs.valid(c) {
				cl = append(cl, c)
			}
		}
		return cl, int64(len(cl)) == need
	}
	return fs.chain(e.First, need)
}

// ------------------------------------------------------------ tree

func (fs *FS) Root() *Entry {
	return &Entry{IsDir: true, First: fs.RootClus}
}

func (fs *FS) Tree(includeDeleted bool) *Entry {
	root := fs.Root()
	seen := map[int64]bool{}
	var walk func(d *Entry, depth int)
	walk = func(d *Entry, depth int) {
		if depth > 64 || seen[d.First] {
			return
		}
		seen[d.First] = true
		d.Children = fs.readDir(d, includeDeleted)
		for _, ch := range d.Children {
			if ch.IsDir {
				walk(ch, depth+1)
			}
		}
	}
	walk(root, 0)
	return root
}

func Count(root *Entry) (files int, size int64, deleted int) {
	stack := []*Entry{root}
	for len(stack) > 0 {
		d := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, ch := range d.Children {
			if ch.IsDir {
				stack = append(stack, ch)
			} else {
				files++
				size += ch.Size
				if ch.Deleted {
					deleted++
				}
			}
		}
	}
	return
}

func (fs *FS) readDir(d *Entry, incDel bool) []*Entry {
	if fs.Kind == "exFAT" {
		return fs.readExfatDir(d, incDel)
	}
	return fs.readFatDir(d, incDel)
}

// ------------------------------------------------------------ extract

var badName = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
var reserved = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}

func init() {
	for i := 1; i <= 9; i++ {
		reserved[fmt.Sprintf("COM%d", i)] = true
		reserved[fmt.Sprintf("LPT%d", i)] = true
	}
}

// safeName returns a filename valid on Windows, macOS and Linux.
func safeName(n string) string {
	n = strings.TrimRight(strings.TrimSpace(badName.ReplaceAllString(n, "_")), ". ")
	if n == "" {
		n = "_"
	}
	if reserved[strings.ToUpper(strings.SplitN(n, ".", 2)[0])] {
		n = "_" + n
	}
	if r := []rune(n); len(r) > 200 {
		n = string(r[:200])
	}
	return n
}

func uniquePath(p string) string {
	if _, err := os.Lstat(p); err != nil {
		return p
	}
	ext := filepath.Ext(p)
	base := strings.TrimSuffix(p, ext)
	for i := 1; ; i++ {
		q := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if _, err := os.Lstat(q); err != nil {
			return q
		}
	}
}

func (fs *FS) Extract(root *Entry, outDir, delDir string, progress func(files int, bytes int64, name string)) *ExtractStats {
	st := &ExtractStats{}
	var done int64
	write := func(e *Entry, dir string) {
		os.MkdirAll(dir, 0o755)
		path := uniquePath(filepath.Join(dir, safeName(e.Name)))
		clusters, intact := fs.fileClusters(e)
		badBefore := fs.r.BadBytes
		remaining := e.Size
		f, err := os.Create(path)
		if err != nil {
			st.Failed++
			if isNoSpace(err) {
				st.Err = err
			}
			st.note(fmt.Sprintf("%s: %v", path, err))
			return
		}
		for _, run := range fs.runs(clusters) {
			off, ln := run[0], run[1]
			for ln > 0 && remaining > 0 {
				n := min(ln, 4<<20, remaining)
				if _, err := f.Write(fs.r.Read(off, int(n))); err != nil {
					f.Close()
					os.Remove(path)
					st.Err = err
					return
				}
				off += n
				ln -= n
				remaining -= n
				done += n
				if progress != nil {
					progress(st.Files, done, e.Name)
				}
			}
		}
		f.Close()
		done += remaining
		if !e.MTime.IsZero() {
			os.Chtimes(path, e.MTime, e.MTime)
		}
		st.Files++
		st.Bytes += e.Size
		if e.Deleted {
			st.Deleted++
		}
		bad := fs.r.BadBytes - badBefore
		if remaining > 0 || (!intact && !e.Deleted) || bad > 0 {
			st.Partial++
			var why []string
			if remaining > 0 {
				why = append(why, fmt.Sprintf(T("%d bytes missing"), remaining))
			}
			if !intact && !e.Deleted {
				why = append(why, T("broken cluster chain (rest guessed)"))
			}
			if bad > 0 {
				why = append(why, fmt.Sprintf(T("%d unreadable bytes zero-filled"), bad))
			}
			rel, _ := filepath.Rel(outDir, path)
			st.note(rel + ": " + strings.Join(why, ", "))
		}
	}
	var walk func(d *Entry, rel string, inDel bool)
	walk = func(d *Entry, rel string, inDel bool) {
		for _, ch := range d.Children {
			if st.Err != nil {
				return
			}
			del := inDel || ch.Deleted
			if del && delDir == "" {
				continue
			}
			base := outDir
			if del {
				base = delDir
				ch.Deleted = true
			}
			if ch.IsDir {
				st.Dirs++
				sub := filepath.Join(rel, safeName(ch.Name))
				os.MkdirAll(filepath.Join(base, sub), 0o755)
				walk(ch, sub, del)
			} else {
				write(ch, filepath.Join(base, rel))
			}
		}
	}
	os.MkdirAll(outDir, 0o755)
	walk(root, "", false)
	return st
}

// ============================================================ FAT12/16/32

func dosTime(date, tm uint16) time.Time {
	y, mo, d := 1980+int(date>>9), int(date>>5)&0xF, int(date&0x1F)
	h, mi, s := int(tm>>11), int(tm>>5)&0x3F, int(tm&0x1F)*2
	if mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 {
		return time.Time{}
	}
	return time.Date(y, time.Month(mo), d, h, mi, min(s, 59), 0, time.Local)
}

func lfnChecksum(n []byte) byte {
	var s byte
	for _, c := range n {
		s = ((s & 1) << 7) + (s >> 1) + c
	}
	return s
}

func sfnOK(n []byte) bool {
	if n[0] == ' ' {
		return false
	}
	for i, c := range n {
		if c < 0x20 && !(i == 0 && c == 0x05) {
			return false
		}
		if strings.IndexByte(`"*+,./:;<=>?[\]|`, c) >= 0 {
			return false
		}
	}
	return true
}

func looksLikeDir(b []byte) bool {
	good, bad := 0, 0
	for i := 0; i+32 <= min(len(b), 4096); i += 32 {
		e := b[i : i+32]
		if e[0] == 0 {
			break
		}
		if e[11] == 0x0F || (e[11]&0xC0 == 0 && (e[0] == 0xE5 || e[0] == 0x2E || sfnOK(e[:11]))) {
			good++
		} else {
			bad++
		}
	}
	return good > 0 && bad <= good/4
}

func (fs *FS) fatDirBytes(d *Entry) []byte {
	if d.First == 0 {
		if fs.Kind == "FAT32" {
			return nil
		}
		return fs.r.Read(fs.RootDirOff, int(fs.RootDirBytes))
	}
	if d.Deleted {
		var out []byte
		for c := d.First; fs.valid(c) && len(out) < maxDirBytes; c++ {
			blk := fs.r.Read(fs.clusterOff(c), int(fs.ClusterSize))
			if len(out) > 0 && !looksLikeDir(blk) {
				break
			}
			out = append(out, blk...)
			end := false
			for i := 0; i < len(blk); i += 32 {
				if blk[i] == 0 {
					end = true
					break
				}
			}
			if end {
				break
			}
		}
		return out
	}
	var cl []int64
	seen := map[int64]bool{}
	for c := d.First; fs.valid(c) && !seen[c] && int64(len(cl))*fs.ClusterSize < maxDirBytes; c = fs.next(c) {
		cl = append(cl, c)
		seen[c] = true
	}
	return fs.readRuns(cl)
}

type lfnPart struct {
	ord, chk byte
	text     []uint16
}

func (fs *FS) readFatDir(d *Entry, incDel bool) []*Entry {
	data := fs.fatDirBytes(d)
	var res []*Entry
	var lfn []lfnPart
	for i := 0; i+32 <= len(data); i += 32 {
		e := data[i : i+32]
		first, attr := e[0], e[11]
		if first == 0 {
			break
		}
		deleted := first == 0xE5
		if attr&0x3F == 0x0F {
			raw := append(append(append([]byte{}, e[1:11]...), e[14:26]...), e[28:32]...)
			u := make([]uint16, 13)
			for k := range u {
				u[k] = le.Uint16(raw[2*k:])
			}
			lfn = append(lfn, lfnPart{first, e[13], u})
			continue
		}
		parts := lfn
		lfn = nil
		if attr&0x08 != 0 || attr&0xC0 != 0 || first == 0x2E || (deleted && !incDel) {
			continue
		}
		n83 := e[:11]
		if !deleted && !sfnOK(n83) {
			continue
		}
		name := longName(parts, n83, deleted)
		if name == "" {
			name = shortName(n83, e[12], deleted)
		}
		var hi int64
		if fs.Kind == "FAT32" {
			hi = int64(le.Uint16(e[20:]))
		}
		cl := hi<<16 | int64(le.Uint16(e[26:]))
		size := int64(le.Uint32(e[28:]))
		isDir := attr&0x10 != 0
		if isDir {
			size = 0
		}
		if (isDir || size > 0) && !fs.valid(cl) {
			continue
		}
		res = append(res, &Entry{Name: name, IsDir: isDir, Size: size, First: cl,
			MTime: dosTime(le.Uint16(e[24:]), le.Uint16(e[22:])), Deleted: deleted})
	}
	return res
}

func longName(parts []lfnPart, n83 []byte, deleted bool) string {
	if len(parts) == 0 {
		return ""
	}
	chk := parts[0].chk
	for _, p := range parts {
		if p.chk != chk {
			return ""
		}
	}
	if !deleted && (parts[0].ord&0x40 == 0 || chk != lfnChecksum(n83)) {
		return ""
	}
	var u []uint16
	for i := len(parts) - 1; i >= 0; i-- {
		u = append(u, parts[i].text...)
	}
	for k, c := range u {
		if c == 0 {
			u = u[:k]
			break
		}
	}
	return strings.ReplaceAll(string(utf16.Decode(u)), "￿", "")
}

// cp437 upper half, enough to show names written by cameras and phones.
var cp437 = []rune("ÇüéâäàåçêëèïîìÄÅÉæÆôöòûùÿÖÜ¢£¥₧ƒáíóúñÑªº¿⌐¬½¼¡«»░▒▓│┤╡╢╖╕╣║╗╝╜╛┐└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀αßΓπΣσµτΦΘΩδ∞φε∩≡±≥≤⌠⌡÷≈°∙·√ⁿ²■ ")

func decode437(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		if c < 128 {
			sb.WriteByte(c)
		} else {
			sb.WriteRune(cp437[c-128])
		}
	}
	return sb.String()
}

func shortName(n83 []byte, nt byte, deleted bool) string {
	b := append([]byte(nil), n83...)
	if b[0] == 0x05 {
		b[0] = 0xE5
	}
	base := strings.TrimRight(decode437(b[:8]), " ")
	ext := strings.TrimRight(decode437(b[8:]), " ")
	if nt&0x08 != 0 {
		base = strings.ToLower(base)
	}
	if nt&0x10 != 0 {
		ext = strings.ToLower(ext)
	}
	if deleted {
		base = "_" + string([]rune(base)[1:])
	}
	if ext != "" {
		return base + "." + ext
	}
	return base
}

// ============================================================ exFAT

func exfatTime(ts uint32) time.Time { return dosTime(uint16(ts>>16), uint16(ts)) }

func (fs *FS) exfatDirBytes(d *Entry) []byte {
	if d.Contig || d.Deleted {
		ln := d.Size
		if ln == 0 {
			ln = fs.ClusterSize
		}
		return fs.r.Read(fs.clusterOff(d.First), int(min(ln, maxDirBytes)))
	}
	if d.Size > 0 {
		cl, _ := fs.chain(d.First, max(1, (min(d.Size, maxDirBytes)+fs.ClusterSize-1)/fs.ClusterSize))
		return fs.readRuns(cl)
	}
	var cl []int64
	seen := map[int64]bool{}
	for c := d.First; fs.valid(c) && !seen[c] && int64(len(cl))*fs.ClusterSize < maxDirBytes; c = fs.next(c) {
		cl = append(cl, c)
		seen[c] = true
	}
	return fs.readRuns(cl)
}

func utf16le(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = le.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func (fs *FS) readExfatDir(d *Entry, incDel bool) []*Entry {
	data := fs.exfatDirBytes(d)
	var res []*Entry
	n := len(data)
	for i := 0; i+32 <= n; {
		t := data[i]
		if t == 0 {
			break
		}
		if t == 0x83 && d.First == fs.RootClus {
			cnt := min(int(data[i+1]), 11)
			fs.Label = utf16le(data[i+2 : i+2+cnt*2])
		}
		if t != 0x85 && t != 0x05 {
			i += 32
			continue
		}
		deleted := t == 0x05
		sec := int(data[i+1])
		if (deleted && !incDel) || sec < 2 || sec > 18 || i+32*(sec+1) > n {
			i += 32
			continue
		}
		attrs := le.Uint16(data[i+4:])
		mtime := exfatTime(le.Uint32(data[i+12:]))
		s := data[i+32 : i+64]
		exp, namet := byte(0xC0), byte(0xC1)
		if deleted {
			exp, namet = 0x40, 0x41
		}
		if s[0] != exp {
			i += 32
			continue
		}
		flags, nlen := s[1], int(s[3])
		first := int64(le.Uint32(s[20:]))
		size := int64(le.Uint64(s[24:]))
		var nb []byte
		for k := 2; k <= sec; k++ {
			ne := data[i+32*k : i+32*(k+1)]
			if ne[0] == namet {
				nb = append(nb, ne[2:32]...)
			}
		}
		name := []rune(utf16le(nb))
		if len(name) > nlen {
			name = name[:nlen]
		}
		if len(name) > 0 && (size == 0 || fs.valid(first)) {
			res = append(res, &Entry{Name: string(name), IsDir: attrs&0x10 != 0, Size: size, First: first,
				MTime: mtime, Deleted: deleted, Contig: flags&0x02 != 0})
		}
		i += 32 * (sec + 1)
	}
	return res
}
