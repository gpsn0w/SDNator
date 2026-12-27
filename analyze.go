package main

// Diagnose why a card shows up as RAW and locate every recoverable volume:
//  1. Partition table (MBR / GPT) or a volume that starts at sector 0.
//  2. For each volume: primary boot sector, then its backup copy.
//  3. Deep scan of the start of the card for lost boot sectors.
//  4. FAT32 geometry rebuilt from the FAT tables alone, when every boot
//     sector is gone.

import (
	"bytes"
	"fmt"
	"sort"
)

const (
	LvlOK   = "ok"
	LvlWarn = "warn"
	LvlBad  = "bad"
	LvlInfo = "info"
)

type Geometry struct {
	FatOffsets   []int64
	FatBytes     int64
	DataOff      int64
	ClusterSize  int64
	ClusterCount int64
	RootClus     int64
	Votes        int // sub-directories that confirm ClusterSize; 0 = it is a guess
}

type Volume struct {
	FsType    string
	Start     int64
	Size      int64
	Source    string
	Boot      *BootInfo
	PrimaryOK bool
	BackupOK  bool
	BackupOff int64 // -1 if none
	Geom      *Geometry
	Label     string
	FromTable bool
}

func (v *Volume) Recoverable() bool {
	switch v.FsType {
	case "FAT12", "FAT16", "FAT32", "exFAT":
		return true
	}
	return false
}

type Finding struct{ Level, Msg string }

type Analysis struct {
	Path       string
	Size       int64
	Layout     string
	Sector0    string
	Partitions []PartEntry
	Volumes    []*Volume
	Findings   []Finding
	BadBytes   int64
	Foreign    string // a healthy filesystem this computer cannot mount
	WFS        *WFS
}

func (a *Analysis) add(l, f string, args ...any) {
	a.Findings = append(a.Findings, Finding{l, fmt.Sprintf(T(f), args...)})
}

func backupLocation(bi *BootInfo, start int64) int64 {
	switch bi.FsType {
	case "FAT32":
		bb := bi.BackupBoot
		if bb == 0 {
			bb = 6
		}
		return start + bb*bi.Bps
	case "exFAT":
		return start + 12*bi.Bps
	case "NTFS":
		return start + bi.Total*bi.Bps
	}
	return -1
}

// fatSigOK checks that a FAT table (or MFT) sits where the boot sector says.
func fatSigOK(r *Reader, bi *BootInfo, start int64) bool {
	switch bi.FsType {
	case "exFAT":
		return bytes.Equal(r.Read(start+bi.FatOffset*bi.Bps, 4), []byte{0xF8, 0xFF, 0xFF, 0xFF})
	case "NTFS":
		return string(r.Read(start+bi.MftCluster*bi.Spc*bi.Bps, 4)) == "FILE"
	}
	b := r.Read(start+bi.Res*bi.Bps, 4)
	return len(b) == 4 && b[0] == bi.Media && b[1] == 0xFF && b[2] == 0xFF
}

func probeVolume(r *Reader, start, sizeHint int64, a *Analysis, source string, fromTable bool) *Volume {
	prim := ParseBoot(r.Read(start, Sector))
	if prim != nil && !fatSigOK(r, prim, start) {
		a.add(LvlWarn, "Boot sector at %d found, but its FAT table looks damaged.", start/Sector)
	}
	var backup *BootInfo
	boff := int64(-1)
	if prim != nil {
		boff = backupLocation(prim, start)
		if boff >= 0 {
			backup = ParseBoot(r.Read(boff, Sector))
		}
	} else {
		for _, sec := range []int64{6, 12} {
			if b := ParseBoot(r.Read(start+sec*Sector, Sector)); b != nil {
				backup, boff = b, start+sec*Sector
				break
			}
		}
		if backup == nil && sizeHint > 0 {
			last := start + sizeHint - Sector
			if b := ParseNTFS(r.Read(last, Sector)); b != nil {
				backup, boff = b, last
			}
		}
	}
	bi := prim
	if bi == nil {
		bi = backup
	}
	if bi == nil {
		return nil
	}
	size := bi.Bytes()
	if size == 0 {
		size = sizeHint
	}
	if backup == nil {
		boff = -1
	}
	return &Volume{FsType: bi.FsType, Start: start, Size: size, Source: source, Boot: bi,
		PrimaryOK: prim != nil, BackupOK: backup != nil, BackupOff: boff, Label: bi.Label, FromTable: fromTable}
}

// DeepScan searches the first `limit` bytes for boot sectors (primary or backup).
func DeepScan(r *Reader, limit int64) []*Volume {
	found := map[int64]*Volume{}
	const chunk = 4 << 20
	end := min(limit, r.Size)
	for pos := int64(0); pos < end; pos += chunk {
		data := r.Read(pos, int(min(chunk, end-pos)))
		for off := 0; off+512 <= len(data); off += Sector {
			if data[off+510] != 0x55 || data[off+511] != 0xAA {
				continue
			}
			bi := ParseBoot(data[off : off+512])
			if bi == nil {
				continue
			}
			at := pos + int64(off)
			var cands []int64
			pref := bi.Hidden * Sector
			switch bi.FsType {
			case "exFAT":
				cands = []int64{at, at - 12*Sector}
			case "NTFS":
				cands = []int64{at, at - bi.Total*bi.Bps}
			case "FAT32":
				bb := bi.BackupBoot
				if bb == 0 {
					bb = 6
				}
				cands = []int64{at, at - bb*bi.Bps}
			default:
				cands = []int64{at}
				pref = at
			}
			sort.SliceStable(cands, func(i, j int) bool { return cands[i] == pref && cands[j] != pref })
			for _, s := range cands {
				if s < 0 || found[s] != nil {
					continue
				}
				if fatSigOK(r, bi, s) {
					isBackup := s != at
					src := "deep scan (boot sector)"
					boff := int64(-1)
					if isBackup {
						src, boff = "deep scan (backup boot sector)", at
					}
					found[s] = &Volume{FsType: bi.FsType, Start: s, Size: bi.Bytes(), Source: src, Boot: bi,
						PrimaryOK: !isBackup, BackupOK: isBackup, BackupOff: boff, Label: bi.Label}
					break
				}
			}
		}
	}
	var vols []*Volume
	for _, v := range found {
		vols = append(vols, v)
	}
	sort.Slice(vols, func(i, j int) bool { return vols[i].Start < vols[j].Start })
	var out []*Volume
	for _, v := range vols {
		if k := len(out); k > 0 && v.Start < out[k-1].Start+out[k-1].Size {
			continue // nested (e.g. a disk image stored as a file)
		}
		out = append(out, v)
	}
	return out
}

func isFat32Start(b []byte) bool {
	// A run of 0xFF (erased flash) must not pass for a FAT, hence b[0] != 0xFF.
	return len(b) >= 8 && (b[0] == 0xF0 || b[0] >= 0xF8) && b[0] != 0xFF && b[1] == 0xFF && b[2] == 0xFF &&
		b[3]&0x0F == 0x0F && le.Uint32(b[4:])&0x0FFFFFFF >= 0x0FFFFFF8
}

// RebuildFAT32 recovers FAT32 geometry when every boot sector is destroyed.
// The two identical FAT copies give the FAT size; the data area follows the
// second copy; the cluster size is solved from sub-directories, whose "."
// entry points at their own cluster: (offset - dataStart) = (c-2)*csize.
func RebuildFAT32(r *Reader, limit int64) *Geometry {
	const chunk = 4 << 20
	end := min(limit, r.Size)
	var cands []int64
	for pos := int64(0); pos < end && len(cands) < 64; pos += chunk {
		data := r.Read(pos, int(min(chunk, end-pos)))
		for off := 0; off+8 <= len(data); off += Sector {
			if isFat32Start(data[off : off+8]) {
				cands = append(cands, pos+int64(off))
			}
		}
	}
	var fat1, fat2 int64 = -1, -1
outer:
	for i, a := range cands {
		ha := r.Read(a, 4096)
		for _, b := range cands[i+1:] {
			if bytes.Equal(r.Read(b, 4096), ha) {
				fat1, fat2 = a, b
				break outer
			}
		}
	}
	if fat1 < 0 {
		return nil
	}
	fatBytes := fat2 - fat1
	data := fat2 + fatBytes
	entries := fatBytes / 4
	votes := map[int64]int{}
	total := 0
	scanEnd := min(r.Size, data+(256<<20))
	for pos := data; pos < scanEnd && total < 40; pos += chunk {
		buf := r.Read(pos, int(min(chunk, scanEnd-pos)))
		for off := 0; off+64 <= len(buf); off += Sector {
			e := buf[off : off+64]
			if string(e[:11]) == ".          " && e[11]&0x10 != 0 && string(e[32:43]) == "..         " {
				c := int64(le.Uint16(e[20:]))<<16 | int64(le.Uint16(e[26:]))
				rel := pos + int64(off) - data
				if c > 2 && rel > 0 && rel%(c-2) == 0 {
					cs := rel / (c - 2)
					if cs >= 512 && pow2(cs) && cs <= 128<<10 {
						votes[cs]++
						total++
					}
				}
			}
		}
	}
	var csize int64
	best := 0
	for cs, n := range votes {
		if n > best {
			csize, best = cs, n
		}
	}
	if csize == 0 {
		avail := r.Size - data
		csize = 512
		for csize < 64<<10 && avail/csize > entries {
			csize *= 2
		}
	}
	g := &Geometry{FatOffsets: []int64{fat1, fat2}, FatBytes: fatBytes, DataOff: data, ClusterSize: csize,
		ClusterCount: min(entries-2, (r.Size-data)/csize), RootClus: 2, Votes: total}
	if total == 0 {
		// Nothing confirms this is FAT32 at all: accept it only if files show up.
		if g.ClusterCount < 1 {
			return nil
		}
		if files, _, _ := Count(NewFatFSGeom(r, g).Tree(false)); files == 0 {
			return nil
		}
	}
	return g
}

// foreignFS names a filesystem that is fine but unknown to this computer.
func foreignFS(r *Reader, at int64) string {
	b := r.Read(at, 68<<10)
	is := func(off int, magic string) bool {
		return len(b) >= off+len(magic) && string(b[off:off+len(magic)]) == magic
	}
	switch {
	case is(0x438, "\x53\xEF"):
		return "ext4 (Linux)"
	case is(0x400, "\x10\x20\xF5\xF2"):
		return "F2FS (Android)"
	case is(0, "XFSB"):
		return "XFS (Linux)"
	case is(0x10040, "_BHRfS_M"):
		return "Btrfs (Linux)"
	case is(0, "LUKS\xBA\xBE"):
		return "LUKS (Linux)"
	case is(0x20, "NXSB"):
		return "APFS (Mac)"
	case is(0x400, "H+\x00\x04"), is(0x400, "HX\x00\x05"):
		return "HFS+ (Mac)"
	}
	return ""
}

// cameraCard recognises cards formatted by security cameras and DVRs.
func cameraCard(r *Reader, a *Analysis) bool {
	s := r.Read(0, 1024)
	name := ""
	switch {
	case len(s) < 1024:
		return false
	case string(s[:5]) == "WFS0.":
		name = string(s[:6])
	case string(s[:4]) == "DHFS":
		name = "Dahua DHFS"
	case bytes.Contains(s, []byte("HIKVISION@HANGZHOU")):
		name = "Hikvision"
	}
	a.WFS = OpenWFS(r)
	if a.WFS != nil && name == "" {
		name = "WFS"
	}
	if name == "" {
		return false
	}
	a.Foreign, a.Layout, a.Sector0 = name, name, "security camera / DVR signature"
	a.add(LvlOK, "This card is not broken: a security camera or DVR formatted it (%s). Computers cannot open that format, so they call it RAW.", name)
	switch {
	case a.WFS == nil:
		a.add(LvlWarn, "SDNator cannot read this camera format by itself yet. Put the card back in the camera, or try the deep scan.")
	case a.WFS.Version == "":
		a.add(LvlWarn, "Sector 0 was overwritten, but the camera's video index is intact. `sdnator undo` can put sector 0 back from a repair backup.")
	}
	return true
}

func Analyze(r *Reader, scanLimit int64) *Analysis {
	a := &Analysis{Path: r.Path, Size: r.Size, Layout: "unknown"}
	s0 := r.Read(0, Sector)
	if r.BadBytes > 0 {
		a.add(LvlBad, "Sector 0 cannot be read — the card itself has read errors.")
	}
	if cameraCard(r, a) {
		a.BadBytes = r.BadBytes
		return a
	}
	if bytes.Equal(s0, make([]byte, len(s0))) {
		a.Sector0 = "empty (all zeros)"
		a.add(LvlBad, "Sector 0 is blank: partition table and boot record are gone.")
	}
	if vbr := ParseBoot(s0); vbr != nil {
		a.Layout = "superfloppy"
		a.Sector0 = vbr.FsType + " boot sector (no partition table)"
		if v := probeVolume(r, 0, r.Size, a, "boot sector at sector 0", true); v != nil {
			a.Volumes = append(a.Volumes, v)
		}
	} else if parts, ok := ParseMBR(s0, r.Size/Sector); ok && len(parts) > 0 {
		a.Layout, a.Sector0 = "MBR", "MBR partition table"
		for _, p := range parts {
			if p.Type == 0xEE {
				g, ok := ParseGPT(r.Read(Sector, Sector), r.Read(2*Sector, 32*Sector))
				if ok {
					a.Layout, a.Sector0, parts = "GPT", "protective MBR + GPT", g
				} else {
					a.add(LvlBad, "Protective MBR found but the GPT header is damaged.")
					a.Layout, a.Sector0, parts = "GPT (damaged)", "protective MBR", nil
				}
				break
			}
		}
		a.Partitions = parts
		for _, p := range parts {
			if p.Type == 0x05 || p.Type == 0x0F {
				continue
			}
			v := probeVolume(r, p.StartLBA*Sector, p.Sectors*Sector, a, fmt.Sprintf("partition %d", p.Index), true)
			if v != nil {
				a.Volumes = append(a.Volumes, v)
			} else if fs := foreignFS(r, p.StartLBA*Sector); fs != "" {
				a.Foreign = fs
				a.add(LvlOK, "Partition %d is healthy, but formatted as %s. This computer may not be able to open it.", p.Index, fs)
			} else {
				a.add(LvlBad, "Partition %d (%s) at sector %d: no readable boot sector (primary and backup).",
					p.Index, p.TypeName(), p.StartLBA)
			}
		}
	} else if a.Sector0 == "" {
		a.Sector0 = "unrecognised data"
		a.add(LvlBad, "Sector 0 holds garbage: the partition table is corrupt.")
	}

	for _, v := range a.Volumes {
		at := v.Start / Sector
		switch {
		case v.PrimaryOK && v.BackupOK:
			a.add(LvlOK, "%s volume at sector %d: boot sector and backup are intact.", v.FsType, at)
		case v.BackupOK:
			a.add(LvlWarn, "%s volume at sector %d: primary boot sector damaged, backup copy is intact → repairable.", v.FsType, at)
		case v.FsType == "FAT12" || v.FsType == "FAT16":
			a.add(LvlOK, "%s volume at sector %d: boot sector intact.", v.FsType, at)
		default:
			a.add(LvlWarn, "%s volume at sector %d: backup boot sector missing.", v.FsType, at)
		}
	}

	if len(a.Volumes) == 0 && a.Foreign == "" {
		a.add(LvlInfo, "Scanned the first %d MB for lost boot sectors.", scanLimit>>20)
		for _, v := range DeepScan(r, scanLimit) {
			a.Volumes = append(a.Volumes, v)
			how := "Found a lost %s volume at sector %d via its boot sector. The partition table no longer points to it → repairable."
			if v.BackupOK && !v.PrimaryOK {
				how = "Found a lost %s volume at sector %d via its backup copy. The partition table no longer points to it → repairable."
			}
			a.add(LvlWarn, how, v.FsType, v.Start/Sector)
		}
	}
	if len(a.Volumes) == 0 && a.Foreign == "" {
		if a.Foreign = foreignFS(r, 0); a.Foreign != "" {
			a.add(LvlOK, "The card is healthy, but formatted as %s. This computer may not be able to open it.", a.Foreign)
		}
	}
	if len(a.Volumes) == 0 && a.Foreign == "" {
		if g := RebuildFAT32(r, scanLimit); g != nil {
			a.Volumes = append(a.Volumes, &Volume{FsType: "FAT32", Start: g.FatOffsets[0], Size: r.Size - g.FatOffsets[0],
				Source: "rebuilt from FAT tables", Geom: g, BackupOff: -1})
			a.add(LvlWarn, "Every boot sector is gone, but both FAT tables survived. Rebuilt the FAT32 geometry (%s clusters, %d directory confirmations).",
				human(g.ClusterSize), g.Votes)
		} else {
			a.add(LvlBad, "No filesystem structures found. Use the deep scan to pull photos, videos and documents out by their content.")
		}
	}
	for _, v := range a.Volumes {
		if v.FsType == "NTFS" {
			a.add(LvlInfo, "NTFS volume: SDNator can restore its boot sector; files are pulled out with the deep scan.")
		}
	}
	a.BadBytes = r.BadBytes
	if r.BadBytes > 0 {
		a.add(LvlBad, "%s could not be read during analysis — the flash is failing. Image the card before anything else.", human(r.BadBytes))
	}
	return a
}

func OpenVolume(r *Reader, v *Volume) *FS {
	switch {
	case v.Geom != nil:
		return NewFatFSGeom(r, v.Geom)
	case v.FsType == "exFAT":
		return NewExFatFS(r, v.Start, v.Boot)
	case v.FsType == "FAT12" || v.FsType == "FAT16" || v.FsType == "FAT32":
		return NewFatFS(r, v.Start, v.Boot)
	}
	return nil
}
