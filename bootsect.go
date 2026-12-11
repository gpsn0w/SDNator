package main

// Parsers (and a few builders) for MBR, GPT and FAT/exFAT/NTFS boot sectors.

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"strings"
	"unicode/utf16"
)

var le = binary.LittleEndian
var be = binary.BigEndian

type BootInfo struct {
	FsType     string // FAT12 / FAT16 / FAT32 / exFAT / NTFS
	Bps        int64
	Total      int64 // sectors
	Hidden     int64 // partition start as recorded inside the boot sector
	Label      string
	Raw        []byte
	Spc        int64
	Res        int64 // FAT: reserved sectors
	NFats      int64
	RootEnt    int64
	Media      byte
	FatSz      int64 // sectors
	Rds        int64 // root dir sectors (FAT12/16)
	FirstData  int64
	Clusters   int64
	RootClus   int64
	BackupBoot int64
	// exFAT
	FatOffset, FatLen, HeapOffset, ClusterCount int64
	// NTFS
	MftCluster int64
}

func (b *BootInfo) Bytes() int64 { return b.Total * b.Bps }

func pow2(n int64) bool { return n > 0 && n&(n-1) == 0 }

func hasSig(b []byte) bool { return len(b) >= 512 && b[510] == 0x55 && b[511] == 0xAA }

func ParseFAT(b []byte) *BootInfo {
	if !hasSig(b) || (b[0] != 0xEB && b[0] != 0xE9) {
		return nil
	}
	bps := int64(le.Uint16(b[11:]))
	spc := int64(b[13])
	res := int64(le.Uint16(b[14:]))
	nf := int64(b[16])
	rootEnt := int64(le.Uint16(b[17:]))
	tot16 := int64(le.Uint16(b[19:]))
	media := b[21]
	fsz16 := int64(le.Uint16(b[22:]))
	hidden := int64(le.Uint32(b[28:]))
	tot32 := int64(le.Uint32(b[32:]))
	switch bps {
	case 512, 1024, 2048, 4096:
	default:
		return nil
	}
	if !pow2(spc) || spc > 128 || res < 1 || (nf != 1 && nf != 2) || !(media == 0xF0 || media >= 0xF8) {
		return nil
	}
	total := tot16
	if total == 0 {
		total = tot32
	}
	bi := &BootInfo{Bps: bps, Spc: spc, Res: res, NFats: nf, RootEnt: rootEnt, Media: media, Hidden: hidden}
	var label []byte
	if fsz16 != 0 {
		bi.FatSz = fsz16
		label = b[43:54]
	} else {
		if rootEnt != 0 {
			return nil
		}
		bi.FatSz = int64(le.Uint32(b[36:]))
		bi.RootClus = int64(le.Uint32(b[44:]))
		bi.BackupBoot = int64(le.Uint16(b[50:]))
		label = b[71:82]
	}
	if total == 0 || bi.FatSz == 0 {
		return nil
	}
	bi.Rds = (rootEnt*32 + bps - 1) / bps
	bi.FirstData = res + nf*bi.FatSz + bi.Rds
	if bi.FirstData >= total {
		return nil
	}
	bi.Clusters = (total - bi.FirstData) / spc
	switch {
	case fsz16 == 0:
		bi.FsType = "FAT32"
	case bi.Clusters < 4085:
		bi.FsType = "FAT12"
	case bi.Clusters < 65525:
		bi.FsType = "FAT16"
	default:
		return nil
	}
	bi.Total = total
	bi.Label = strings.TrimSpace(string(bytes.Map(func(r rune) rune {
		if r < 32 || r > 126 {
			return -1
		}
		return r
	}, label)))
	bi.Raw = append([]byte(nil), b[:512]...)
	return bi
}

func ParseExFAT(b []byte) *BootInfo {
	if !hasSig(b) || string(b[3:11]) != "EXFAT   " {
		return nil
	}
	for _, c := range b[11:64] {
		if c != 0 {
			return nil
		}
	}
	bpsShift, spcShift, nf := b[108], b[109], int64(b[110])
	if bpsShift < 9 || bpsShift > 12 || int(spcShift) > 25-int(bpsShift) || (nf != 1 && nf != 2) {
		return nil
	}
	bi := &BootInfo{FsType: "exFAT", Bps: 1 << bpsShift, Spc: 1 << spcShift, NFats: nf,
		Hidden: int64(le.Uint64(b[64:])), Total: int64(le.Uint64(b[72:])),
		FatOffset: int64(le.Uint32(b[80:])), FatLen: int64(le.Uint32(b[84:])),
		HeapOffset: int64(le.Uint32(b[88:])), ClusterCount: int64(le.Uint32(b[92:])),
		RootClus: int64(le.Uint32(b[96:]))}
	if bi.FatOffset < 24 || bi.HeapOffset < bi.FatOffset+bi.FatLen*nf {
		return nil
	}
	if bi.RootClus < 2 || bi.RootClus > bi.ClusterCount+1 {
		return nil
	}
	bi.Raw = append([]byte(nil), b[:512]...)
	return bi
}

func ParseNTFS(b []byte) *BootInfo {
	if !hasSig(b) || string(b[3:11]) != "NTFS    " {
		return nil
	}
	bps := int64(le.Uint16(b[11:]))
	switch bps {
	case 512, 1024, 2048, 4096:
	default:
		return nil
	}
	return &BootInfo{FsType: "NTFS", Bps: bps, Spc: int64(b[13]), Total: int64(le.Uint64(b[40:])),
		Hidden: int64(le.Uint32(b[28:])), MftCluster: int64(le.Uint64(b[48:])),
		Raw: append([]byte(nil), b[:512]...)}
}

func ParseBoot(b []byte) *BootInfo {
	if len(b) < 512 {
		return nil
	}
	if bi := ParseExFAT(b); bi != nil {
		return bi
	}
	if bi := ParseNTFS(b); bi != nil {
		return bi
	}
	return ParseFAT(b)
}

// ------------------------------------------------------------ MBR / GPT

type PartEntry struct {
	Index    int
	Type     int
	Name     string
	StartLBA int64
	Sectors  int64
}

var partTypes = map[int]string{0x01: "FAT12", 0x04: "FAT16", 0x06: "FAT16", 0x0B: "FAT32", 0x0C: "FAT32",
	0x0E: "FAT16", 0x07: "exFAT/NTFS", 0x83: "Linux", 0xEE: "GPT protective", 0x0F: "Extended", 0x05: "Extended"}

func (p PartEntry) TypeName() string {
	if p.Name != "" {
		return p.Name
	}
	if s, ok := partTypes[p.Type]; ok {
		return s
	}
	return fmt.Sprintf("0x%02X", p.Type)
}

// ParseMBR returns entries when sector 0 is a sane MBR, nil otherwise.
func ParseMBR(b []byte, diskSectors int64) ([]PartEntry, bool) {
	if !hasSig(b) {
		return nil, false
	}
	var parts []PartEntry
	for i := 0; i < 4; i++ {
		e := b[446+i*16 : 462+i*16]
		status, pt := e[0], int(e[4])
		start, count := int64(le.Uint32(e[8:])), int64(le.Uint32(e[12:]))
		if pt == 0 {
			for _, c := range e {
				if c != 0 {
					return nil, false
				}
			}
			continue
		}
		if (status != 0 && status != 0x80) || start == 0 || count == 0 || (diskSectors > 0 && start >= diskSectors) {
			return nil, false
		}
		parts = append(parts, PartEntry{Index: i + 1, Type: pt, StartLBA: start, Sectors: count})
	}
	return parts, true
}

func ParseGPT(hdr, entries []byte) ([]PartEntry, bool) {
	if len(hdr) < 92 || string(hdr[:8]) != "EFI PART" {
		return nil, false
	}
	n, esz := int(le.Uint32(hdr[80:])), int(le.Uint32(hdr[84:]))
	if esz < 128 {
		return nil, false
	}
	var parts []PartEntry
	for i := 0; i < min(n, 128); i++ {
		if (i+1)*esz > len(entries) {
			break
		}
		e := entries[i*esz : (i+1)*esz]
		if bytes.Equal(e[:16], make([]byte, 16)) {
			continue
		}
		first, last := int64(le.Uint64(e[32:])), int64(le.Uint64(e[40:]))
		u := make([]uint16, 36)
		for k := range u {
			u[k] = le.Uint16(e[56+2*k:])
		}
		name := strings.TrimRight(string(utf16.Decode(u)), "\x00")
		if name == "" {
			name = "GPT partition"
		}
		parts = append(parts, PartEntry{Index: i + 1, Name: name, StartLBA: first, Sectors: last - first + 1})
	}
	return parts, true
}

type MBRPart struct {
	Type         byte
	Start, Count int64
}

// BuildMBR keeps the old boot code / disk id when present.
func BuildMBR(old []byte, parts []MBRPart) []byte {
	mbr := make([]byte, 512)
	if hasSig(old) && !bytes.Equal(old[440:444], make([]byte, 4)) {
		copy(mbr, old[:446])
	} else {
		rand.Read(mbr[440:444])
	}
	for i, p := range parts {
		if i >= 4 {
			break
		}
		e := mbr[446+i*16:]
		copy(e[1:4], []byte{0xFE, 0xFF, 0xFF})
		e[4] = p.Type
		copy(e[5:8], []byte{0xFE, 0xFF, 0xFF})
		le.PutUint32(e[8:], uint32(p.Start))
		le.PutUint32(e[12:], uint32(p.Count))
	}
	mbr[510], mbr[511] = 0x55, 0xAA
	return mbr
}

func MBRTypeFor(fs string) byte {
	switch fs {
	case "FAT32":
		return 0x0C
	case "FAT16":
		return 0x0E
	case "FAT12":
		return 0x01
	}
	return 0x07
}

// BuildFAT32Boot creates a fresh FAT32 boot sector (no boot code).
func BuildFAT32Boot(total, hidden, reserved, fatsz, spc, nfats, rootClus int64, label string) []byte {
	b := make([]byte, 512)
	copy(b, []byte{0xEB, 0x58, 0x90})
	copy(b[3:], "SDNATOR ")
	le.PutUint16(b[11:], 512)
	b[13] = byte(spc)
	le.PutUint16(b[14:], uint16(reserved))
	b[16] = byte(nfats)
	b[21] = 0xF8
	le.PutUint16(b[24:], 63)
	le.PutUint16(b[26:], 255)
	le.PutUint32(b[28:], uint32(hidden))
	le.PutUint32(b[32:], uint32(total))
	le.PutUint32(b[36:], uint32(fatsz))
	le.PutUint32(b[44:], uint32(rootClus))
	le.PutUint16(b[48:], 1)
	le.PutUint16(b[50:], 6)
	b[64] = 0x80
	b[66] = 0x29
	rand.Read(b[67:71])
	lab := []byte(strings.ToUpper(label) + "           ")
	copy(b[71:82], lab[:11])
	copy(b[82:], "FAT32   ")
	b[510], b[511] = 0x55, 0xAA
	return b
}

func BuildFSInfo() []byte {
	b := make([]byte, 512)
	le.PutUint32(b[0:], 0x41615252)
	le.PutUint32(b[484:], 0x61417272)
	le.PutUint32(b[488:], 0xFFFFFFFF)
	le.PutUint32(b[492:], 0xFFFFFFFF)
	le.PutUint32(b[508:], 0xAA550000)
	return b
}
