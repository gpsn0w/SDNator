package main

// Sector-aligned, read-only access to raw devices and image files.
//
// Raw devices on Windows (\\.\PhysicalDriveN) and macOS (/dev/rdiskN) only
// accept reads that start on a sector boundary and are a whole number of
// sectors long. Reader hides that and survives unreadable sectors: Read()
// returns zeros for them and records where they were.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

const Sector = 512

func isDevicePath(p string) bool {
	if runtime.GOOS == "windows" {
		return strings.HasPrefix(strings.ReplaceAll(p, "/", `\`), `\\.\`)
	}
	return strings.HasPrefix(p, "/dev/")
}

type Reader struct {
	Path      string
	IsDevice  bool
	Size      int64
	BadBytes  int64
	BadRanges [][2]int64
	f         *os.File
}

func OpenReader(path string) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := &Reader{Path: path, IsDevice: isDevicePath(path), f: f}
	if r.IsDevice {
		r.Size, err = deviceSize(f)
	} else {
		var st os.FileInfo
		st, err = f.Stat()
		if err == nil {
			r.Size = st.Size()
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf(T("cannot get size of %s: %w"), path, err)
	}
	if r.Size <= 0 {
		f.Close()
		return nil, errors.New(T("no media in the reader (size is 0)"))
	}
	return r, nil
}

func (r *Reader) Close() { r.f.Close() }

// ReadRaw reads with alignment and returns an error on any I/O failure.
func (r *Reader) ReadRaw(off int64, n int) ([]byte, error) {
	if n <= 0 || off >= r.Size {
		return nil, nil
	}
	if off+int64(n) > r.Size {
		n = int(r.Size - off)
	}
	start := off - off%Sector
	end := off + int64(n)
	endAl := (end + Sector - 1) / Sector * Sector
	if lim := (r.Size + Sector - 1) / Sector * Sector; endAl > lim {
		endAl = lim
	}
	buf := make([]byte, endAl-start)
	got, err := r.f.ReadAt(buf, start)
	if err != nil && !(errors.Is(err, io.EOF) && int64(got) >= end-start) {
		return nil, err
	}
	return buf[off-start : off-start+int64(n)], nil
}

func (r *Reader) markBad(off, n int64) {
	r.BadBytes += n
	if k := len(r.BadRanges); k > 0 && r.BadRanges[k-1][0]+r.BadRanges[k-1][1] == off {
		r.BadRanges[k-1][1] += n
	} else if len(r.BadRanges) < 100000 {
		r.BadRanges = append(r.BadRanges, [2]int64{off, n})
	}
}

// Read never fails: unreadable sectors come back as zeros.
func (r *Reader) Read(off int64, n int) []byte {
	if n <= 0 || off >= r.Size {
		return nil
	}
	if off+int64(n) > r.Size {
		n = int(r.Size - off)
	}
	if b, err := r.ReadRaw(off, n); err == nil && len(b) == n {
		return b
	}
	start := off - off%Sector
	end := off + int64(n)
	out := make([]byte, 0, end-start)
	for pos := start; pos < end; pos += Sector {
		k := int64(Sector)
		if pos+k > r.Size {
			k = r.Size - pos
		}
		b, err := r.ReadRaw(pos, int(k))
		if err != nil || int64(len(b)) < k {
			b = make([]byte, k)
			r.markBad(pos, k)
		}
		out = append(out, b...)
	}
	return out[off-start : off-start+int64(n)]
}

func human(n int64) string {
	f := float64(n)
	units := []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}
