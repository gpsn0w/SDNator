package main

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	tFrag  = 64 << 10
	tIndex = 0x17600
	tData  = 0x40000
)

func camTime(t time.Time) uint32 {
	return uint32((t.Year()-2000)<<26 | int(t.Month())<<22 | t.Day()<<17 | t.Hour()<<12 | t.Minute()<<6 | t.Second())
}

// camStream wraps an Annex B file (with access unit delimiters) the way the camera does.
func camStream(raw []byte, codec byte, fps, w, h int, start time.Time, sound bool) []byte {
	aud := []byte{0, 0, 0, 1, 9}
	if codec == 3 {
		aud = []byte{0, 0, 0, 1, 0x46}
	}
	var out []byte
	for i, au := range bytes.Split(raw, aud)[1:] {
		au = append(append([]byte{}, aud...), au...)
		key := false
		for _, n := range nals(au) {
			key = key || (codec == 2 && n[0]&31 == 5) || (codec == 3 && n[0]>>1&63 >= 16 && n[0]>>1&63 <= 21)
		}
		if key {
			out = append(out, 0, 0, 1, 0xFC, codec, byte(fps), byte(w/8), byte(h/8))
			out = le.AppendUint32(out, camTime(start.Add(time.Duration(i)*time.Second/time.Duration(fps))))
		} else {
			out = append(out, 0, 0, 1, 0xFD)
		}
		out = append(le.AppendUint32(out, uint32(len(au))), au...)
		if sound {
			n := 8000 / fps
			out = append(out, 0, 0, 1, 0xFA, 0x0E, 2, byte(n), byte(n>>8))
			for k := 0; k < n; k++ {
				v := byte(0x55 ^ 0xA0)
				if math.Sin(float64(k)*0.35) < 0 {
					v = 0x55 ^ 0x20
				}
				out = append(out, v)
			}
		}
	}
	return out
}

type camVideo struct {
	cam     int
	start   time.Time
	end     time.Time
	data    []byte
	deleted bool
}

// makeWFS builds a camera card with the fragments of all videos interleaved.
func makeWFS(t *testing.T, path string, videos []camVideo) {
	const reserved, frags = 2, 400
	img := make([]byte, tData+frags*tFrag)
	copy(img, "WFS0.4")
	copy(img[510:], "XM")
	put := func(o int, v uint32) { le.PutUint32(img[wfsSuper+o:], v) }
	put(0x20, frags)
	put(0x2C, 512)
	put(0x30, tFrag/512)
	put(0x38, reserved)
	put(0x44, tIndex/512)
	put(0x48, tData/512)
	put(0x4C, frags)
	desc := func(i int) []byte { return img[tIndex+i*32 : tIndex+i*32+32] }
	for i := 0; i < reserved; i++ {
		desc(i)[1] = 0xFE
	}
	slots := make([][]int, len(videos))
	next := reserved
	for more := true; more; {
		more = false
		for v := range videos {
			if len(slots[v])*tFrag < len(videos[v].data) {
				slots[v] = append(slots[v], next)
				next, more = next+1, true
			}
		}
	}
	if next > frags {
		t.Fatal("test card too small")
	}
	for v, vid := range videos {
		s := slots[v]
		for k, i := range s {
			part := vid.data[k*tFrag : min((k+1)*tFrag, len(vid.data))]
			copy(img[tData+i*tFrag:], part)
			if vid.deleted {
				continue
			}
			d := desc(i)
			d[1] = 1
			if k == 0 {
				d[1] = 2
				le.PutUint16(d[2:], uint16(len(s)-1))
			} else {
				le.PutUint16(d[2:], uint16(k))
				le.PutUint32(d[4:], uint32(s[k-1]))
			}
			if k+1 < len(s) {
				le.PutUint32(d[8:], uint32(s[k+1]))
			} else {
				le.PutUint16(d[22:], uint16((len(part)+511)/512))
			}
			le.PutUint32(d[12:], camTime(vid.start))
			le.PutUint32(d[16:], camTime(vid.end))
			le.PutUint32(d[24:], uint32(s[0]))
			d[31] = byte(vid.cam*4 - 2)
		}
	}
	// Erased flash: this is what an older version mistook for two FAT tables.
	copy(img[len(img)-12*tFrag:], bytes.Repeat([]byte{0xFF}, 12*tFrag))
	if err := os.WriteFile(path, img, 0o644); err != nil {
		t.Fatal(err)
	}
}

func day(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.Local) }

func TestCameraCard(t *testing.T) {
	raw, err := os.ReadFile("testdata/tiny.h264")
	if err != nil {
		t.Fatal(err)
	}
	long := bytes.Repeat(raw, 12)
	vid := func(cam, d int, sound, del bool) camVideo {
		return camVideo{cam, day(d, 10, 30), day(d, 10, 31), camStream(long, 2, 10, 160, 120, day(d, 10, 30), sound), del}
	}
	p := filepath.Join(t.TempDir(), "cam.img")
	makeWFS(t, p, []camVideo{vid(1, 20, false, false), vid(2, 20, true, false), vid(1, 21, false, false), vid(1, 5, false, true)})

	check := func(t *testing.T) {
		r, _ := OpenReader(p)
		defer r.Close()
		a := Analyze(r, 256<<20)
		if a.WFS == nil || a.Foreign == "" {
			t.Fatalf("camera card not recognised: %+v", a.Findings)
		}
		if f := PlanRepair(r, a); len(f) != 0 {
			t.Fatalf("a healthy camera card must never be repaired: %+v", f)
		}
		recs := a.WFS.Recordings(false)
		if len(recs) != 3 || recs[0].Start != day(21, 10, 30) || recs[0].Camera != 1 || len(recs[0].Frags) < 2 {
			t.Fatalf("recordings: %+v", recs)
		}
		out := t.TempDir()
		if n := recoverWFS(a.WFS, out, true, 0); n < 4 {
			t.Fatalf("only %d videos saved", n)
		}
		found := map[string]int{}
		filepath.Walk(out, func(path string, info os.FileInfo, _ error) error {
			if ext := filepath.Ext(path); ext == ".mp4" || ext == ".mov" {
				b, _ := os.ReadFile(path)
				found[ext]++
				// every frame of the source must be in the index
				i := bytes.Index(b, []byte("stsz"))
				if got := be.Uint32(b[i+12:]); got != 240 && !strings.Contains(path, T("Deleted")) {
					t.Errorf("%s: %d frames, want 240", path, got)
				}
			} else if ext == ".part" {
				t.Errorf("left over %s", path)
			}
			return nil
		})
		if found[".mov"] != 1 || found[".mp4"] < 3 {
			t.Errorf("files: %v", found)
		}
	}
	t.Run("intact", check)
	damage(t, p, 0, 1) // sector 0 overwritten by a mistaken repair
	t.Run("sector 0 lost", check)
}

func TestOneDayOnly(t *testing.T) {
	raw, _ := os.ReadFile("testdata/tiny.h264")
	var vs []camVideo
	for d := 1; d <= 4; d++ {
		vs = append(vs, camVideo{1, day(d, 9, 0), day(d, 9, 1), camStream(raw, 2, 10, 160, 120, day(d, 9, 0), false), false})
	}
	p := filepath.Join(t.TempDir(), "cam.img")
	makeWFS(t, p, vs)
	r, _ := OpenReader(p)
	defer r.Close()
	if n := recoverWFS(OpenWFS(r), t.TempDir(), false, 2); n != 2 {
		t.Fatalf("saved %d videos, want 2", n)
	}
}

// Random data with erased (0xFF) areas must not look like FAT32.
func TestNoFalseFAT32(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.img")
	b := rnd(8 << 20)
	b[0] = 'x'
	copy(b[1<<20:], bytes.Repeat([]byte{0xFF}, 1<<20))
	copy(b[4<<20:], bytes.Repeat([]byte{0xFF}, 1<<20))
	os.WriteFile(p, b, 0o644)
	r, _ := OpenReader(p)
	defer r.Close()
	a := Analyze(r, 256<<20)
	if len(a.Volumes) != 0 || len(PlanRepair(r, a)) != 0 {
		t.Fatalf("invented a volume: %+v", a.Findings)
	}
}

func TestUndo(t *testing.T) {
	p := makeCard(t)
	damage(t, p, tStart, 1)
	before, _ := os.ReadFile(p)
	r, _ := OpenReader(p)
	res := ApplyRepair(p, r, PlanRepair(r, Analyze(r, 256<<20)), t.TempDir())
	if !res.Verified {
		t.Fatalf("repair: %+v", res)
	}
	if err := cmdUndo([]string{"--yes", p, res.Backup}); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(p); !bytes.Equal(before, after) {
		t.Fatal("undo did not restore the card")
	}
}

// SDN_CAM=folder with a.h264 and b.h265 writes cam.img there for manual checks.
func TestMakeCameraImage(t *testing.T) {
	dir := os.Getenv("SDN_CAM")
	if dir == "" {
		t.Skip()
	}
	a, _ := os.ReadFile(filepath.Join(dir, "a.h264"))
	b, _ := os.ReadFile(filepath.Join(dir, "b.h265"))
	makeWFS(t, filepath.Join(dir, "cam.img"), []camVideo{
		{1, day(20, 10, 30), day(20, 10, 30).Add(20 * time.Second), camStream(a, 2, 15, 640, 360, day(20, 10, 30), true), false},
		{2, day(21, 8, 0), day(21, 8, 0).Add(12 * time.Second), camStream(b, 3, 15, 2560, 1440, day(21, 8, 0), false), false},
	})
}
