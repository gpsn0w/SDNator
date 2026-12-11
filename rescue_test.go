package main

// End-to-end tests on synthetic, deliberately damaged card images.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"compress/zlib"
)

const (
	tStart    = 2048
	tRes      = 32
	tClusters = 70000
)

var tFatSz = int64(((tClusters+2)*4 + 511) / 512)

func rnd(n int) []byte { b := make([]byte, n); rand.Read(b); return b }

var tContent = rnd(1000)
var tSub = rnd(5000)

func dirent(name string, attr byte, cl uint32, size uint32) []byte {
	e := make([]byte, 32)
	copy(e, name)
	e[11] = attr
	binary.LittleEndian.PutUint16(e[20:], uint16(cl>>16))
	binary.LittleEndian.PutUint16(e[26:], uint16(cl))
	binary.LittleEndian.PutUint32(e[28:], size)
	binary.LittleEndian.PutUint16(e[22:], 0x6000)
	binary.LittleEndian.PutUint16(e[24:], 0x5A21)
	return e
}

func makeCard(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "card.img")
	total := int64(tRes) + 2*tFatSz + tClusters
	dataLBA := int64(tStart) + tRes + 2*tFatSz
	off := func(c int64) int64 { return (dataLBA + c - 2) * 512 }
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Truncate((tStart + total) * 512)
	f.WriteAt(BuildMBR(nil, []MBRPart{{0x0C, tStart, total}}), 0)
	boot := append(BuildFAT32Boot(total, tStart, tRes, tFatSz, 1, 2, 2, "TESTCARD"), BuildFSInfo()...)
	f.WriteAt(boot, tStart*512)
	f.WriteAt(boot, (tStart+6)*512)
	fat := []uint32{0x0FFFFFF8, 0x0FFFFFFF, 0x0FFFFFFF, 4, 0x0FFFFFFF, 0x0FFFFFFF,
		7, 8, 9, 10, 11, 12, 13, 14, 15, 0x0FFFFFFF}
	fb := make([]byte, len(fat)*4)
	for i, v := range fat {
		binary.LittleEndian.PutUint32(fb[i*4:], v)
	}
	f.WriteAt(fb, (tStart+tRes)*512)
	f.WriteAt(fb, (tStart+tRes+tFatSz)*512)
	root := bytes.Join([][]byte{dirent("HELLO   TXT", 0x20, 3, uint32(len(tContent))),
		dirent("DCIM       ", 0x10, 5, 0), dirent("\xe5ONE    BIN", 0x20, 20, 600)}, nil)
	f.WriteAt(root, off(2))
	f.WriteAt(tContent, off(3))
	f.WriteAt(bytes.Join([][]byte{dirent(".          ", 0x10, 5, 0), dirent("..         ", 0x10, 0, 0),
		dirent("IMG_0001JPG", 0x20, 6, uint32(len(tSub)))}, nil), off(5))
	f.WriteAt(tSub, off(6))
	f.WriteAt(bytes.Repeat([]byte("D"), 600), off(20))
	return p
}

func damage(t *testing.T, p string, sector, count int64) {
	f, _ := os.OpenFile(p, os.O_RDWR, 0)
	defer f.Close()
	f.WriteAt(bytes.Repeat([]byte{0xAB}, int(count*512)), sector*512)
}

func recoverCard(t *testing.T, p string, deleted bool) (*Analysis, string) {
	out := t.TempDir()
	r, err := OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	a := Analyze(r, 256<<20)
	if len(a.Volumes) == 0 {
		t.Fatalf("no volume found: %+v", a.Findings)
	}
	fs := OpenVolume(r, a.Volumes[0])
	del := ""
	if deleted {
		del = filepath.Join(out, "Deleted")
	}
	fs.Extract(fs.Tree(deleted), filepath.Join(out, "Files"), del, nil)
	return a, out
}

func checkFiles(t *testing.T, out string) {
	t.Helper()
	for name, want := range map[string][]byte{
		filepath.Join("Files", "HELLO.TXT"):            tContent,
		filepath.Join("Files", "DCIM", "IMG_0001.JPG"): tSub,
	} {
		got, err := os.ReadFile(filepath.Join(out, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s not recovered correctly (%v)", name, err)
		}
	}
}

func TestIntact(t *testing.T) {
	a, out := recoverCard(t, makeCard(t), true)
	if a.Layout != "MBR" {
		t.Errorf("layout %s", a.Layout)
	}
	checkFiles(t, out)
	if _, err := os.Stat(filepath.Join(out, "Deleted", "_ONE.BIN")); err != nil {
		t.Error("deleted file not recovered")
	}
}

func TestLostPartitionTable(t *testing.T) {
	p := makeCard(t)
	damage(t, p, 0, 1)
	a, out := recoverCard(t, p, false)
	if a.Volumes[0].Source != "deep scan (boot sector)" {
		t.Errorf("source %s", a.Volumes[0].Source)
	}
	checkFiles(t, out)
}

func TestDamagedBootSector(t *testing.T) {
	p := makeCard(t)
	damage(t, p, tStart, 1)
	a, out := recoverCard(t, p, false)
	if !a.Volumes[0].BackupOK || a.Volumes[0].PrimaryOK {
		t.Error("expected backup boot sector to be used")
	}
	checkFiles(t, out)
}

func TestEveryBootSectorGone(t *testing.T) {
	p := makeCard(t)
	damage(t, p, 0, 1)
	damage(t, p, tStart, 12)
	a, out := recoverCard(t, p, false)
	if a.Volumes[0].Geom == nil {
		t.Fatal("expected FAT32 geometry rebuild")
	}
	checkFiles(t, out)
}

func TestRepair(t *testing.T) {
	for _, tc := range []struct {
		name string
		dmg  [][2]int64
	}{
		{"mbr+boot", [][2]int64{{0, 1}, {tStart, 1}}},
		{"everything", [][2]int64{{0, 1}, {tStart, 12}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := makeCard(t)
			for _, d := range tc.dmg {
				damage(t, p, d[0], d[1])
			}
			r, _ := OpenReader(p)
			fixes := PlanRepair(r, Analyze(r, 256<<20))
			if len(fixes) == 0 {
				t.Fatal("no fixes planned")
			}
			res := ApplyRepair(p, r, fixes, t.TempDir())
			if !res.Verified || res.Err != nil {
				t.Fatalf("repair failed: %+v", res)
			}
			r2, _ := OpenReader(p)
			defer r2.Close()
			a := Analyze(r2, 256<<20)
			if a.Layout != "MBR" || !a.Volumes[0].PrimaryOK {
				t.Fatalf("card still not readable: %+v", a.Findings)
			}
			fs := OpenVolume(r2, a.Volumes[0])
			out := t.TempDir()
			fs.Extract(fs.Tree(false), filepath.Join(out, "Files"), "", nil)
			checkFiles(t, out)
		})
	}
}

func pngFile() []byte {
	chunk := func(typ string, d []byte) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(len(d)))
		b = append(b, typ...)
		b = append(b, d...)
		return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(append([]byte(typ), d...)))
	}
	ihdr := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 10), 10)
	ihdr = append(ihdr, 8, 2, 0, 0, 0)
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	for i := 0; i < 10; i++ {
		w.Write(append([]byte{0}, rnd(30)...))
	}
	w.Close()
	out := []byte("\x89PNG\r\n\x1a\n")
	out = append(out, chunk("IHDR", ihdr)...)
	out = append(out, chunk("IDAT", z.Bytes())...)
	return append(out, chunk("IEND", nil)...)
}

func pad(b []byte) []byte { return append(b, make([]byte, (512-len(b)%512)%512)...) }

func TestCarving(t *testing.T) {
	png := pngFile()
	jpg := append([]byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00\xff\xda\x00\x08\x01\x01\x00\x00?\x00"),
		bytes.Repeat([]byte{0x12, 0x34, 0xFF, 0x00}, 3000)...)
	jpg = append(jpg, 0xFF, 0xD9)
	var img []byte
	img = append(img, rnd(512*7)...)
	img = append(img, pad(png)...)
	img = append(img, rnd(512*3)...)
	img = append(img, pad(jpg)...)
	img = append(img, rnd(2048)...)
	dir := t.TempDir()
	p := filepath.Join(dir, "raw.img")
	os.WriteFile(p, img, 0o644)
	r, _ := OpenReader(p)
	defer r.Close()
	st := Carve(r, filepath.Join(dir, "c"), nil, nil, nil)
	got := map[string][]byte{}
	filepath.Walk(filepath.Join(dir, "c"), func(path string, info os.FileInfo, _ error) error {
		if !info.IsDir() {
			b, _ := os.ReadFile(path)
			got[filepath.Ext(path)] = b
		}
		return nil
	})
	if st.Found != 2 || !bytes.Equal(got[".png"], png) || !bytes.Equal(got[".jpg"], jpg) {
		t.Fatalf("carving mismatch: found=%d keys=%v", st.Found, len(got))
	}
}

func TestImager(t *testing.T) {
	p := makeCard(t)
	out := filepath.Join(t.TempDir(), "copy.img")
	r, _ := OpenReader(p)
	defer r.Close()
	im := NewImager(r, out, 1, nil)
	if err := im.Run(false, func() bool { return false }); err != nil {
		t.Fatal(err)
	}
	if im.St.Phase != 3 || len(im.St.Bad) != 0 {
		t.Fatalf("imaging state %+v", im.St)
	}
	a, _ := os.ReadFile(p)
	b, _ := os.ReadFile(out)
	if sha256.Sum256(a) != sha256.Sum256(b) {
		t.Fatal("image differs from source")
	}
}
