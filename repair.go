package main

// Make a RAW card mountable again by rewriting only the damaged metadata.
// Every fix is a short list of sector writes planned up front. Before writing,
// the sectors about to change are saved to a backup file; afterwards they are
// read back — if the card silently ignores writes, its controller has locked
// itself read-only (a common end-of-life failure).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Write struct {
	Off  int64
	Data []byte
}

type Fix struct {
	Title, Detail string
	Writes        []Write
}

func PlanRepair(r *Reader, a *Analysis) []Fix {
	var fixes []Fix
	if a.Foreign != "" {
		return nil // not broken: writing would only destroy it
	}
	s0 := r.Read(0, Sector)
	for _, v := range a.Volumes {
		if v.Geom != nil {
			if v.Geom.Votes > 0 { // never write a guessed cluster size
				fixes = append(fixes, rebuildFat32Fix(r, v.Geom))
			}
			continue
		}
		if v.PrimaryOK || !v.BackupOK || v.BackupOff < 0 {
			continue
		}
		bi := v.Boot
		at, from := v.Start/Sector, v.BackupOff/Sector
		switch bi.FsType {
		case "FAT32":
			fixes = append(fixes, Fix{T("Restore FAT32 boot sector"),
				fmt.Sprintf(T("Copy the intact backup (sector %d) over the damaged boot sector at sector %d."), from, at),
				[]Write{{v.Start, r.Read(v.BackupOff, int(3*bi.Bps))}}})
		case "exFAT":
			fixes = append(fixes, Fix{T("Restore exFAT boot region"),
				fmt.Sprintf(T("Copy the 12-sector backup boot region over the damaged main region at sector %d."), at),
				[]Write{{v.Start, r.Read(v.BackupOff, int(12*bi.Bps))}}})
		case "NTFS":
			fixes = append(fixes, Fix{T("Restore NTFS boot sector"),
				fmt.Sprintf(T("Copy the backup boot sector from the end of the volume to sector %d."), at),
				[]Write{{v.Start, r.Read(v.BackupOff, int(bi.Bps))}}})
		}
	}
	if a.Layout == "superfloppy" || strings.HasPrefix(a.Layout, "GPT") {
		return fixes
	}
	described := map[int64]bool{}
	if parts, ok := ParseMBR(s0, r.Size/Sector); ok {
		for _, p := range parts {
			described[p.StartLBA*Sector] = true
		}
	}
	var lost []*Volume
	for _, v := range a.Volumes {
		if v.Geom != nil {
			return fixes // the FAT32 rebuild writes its own MBR
		}
		if v.Start > 0 && !described[v.Start] && !v.FromTable {
			lost = append(lost, v)
		}
	}
	if len(lost) > 0 {
		var parts []MBRPart
		var desc []string
		for _, v := range lost[:min(4, len(lost))] {
			parts = append(parts, MBRPart{MBRTypeFor(v.FsType), v.Start / Sector, min(v.Size, r.Size-v.Start) / Sector})
			desc = append(desc, fmt.Sprintf(T("%s @ sector %d"), v.FsType, v.Start/Sector))
		}
		fixes = append(fixes, Fix{T("Rebuild partition table"),
			T("Write a new MBR pointing to the volume(s) found: ") + strings.Join(desc, ", ") + ".",
			[]Write{{0, BuildMBR(s0, parts)}}})
	}
	return fixes
}

func rebuildFat32Fix(r *Reader, g *Geometry) Fix {
	fat1 := g.FatOffsets[0] / Sector
	reserved := int64(32)
	if fat1 <= 32 {
		reserved = fat1 - 1
	}
	start := fat1 - reserved
	spc := g.ClusterSize / Sector
	total := min(r.Size/Sector-start, g.DataOff/Sector-start+g.ClusterCount*spc)
	boot := append(BuildFAT32Boot(total, start, reserved, g.FatBytes/Sector, spc, 2, g.RootClus, "RECOVERED"), BuildFSInfo()...)
	ws := []Write{{start * Sector, boot}, {(start + 6) * Sector, boot}}
	if start > 0 {
		ws = append([]Write{{0, BuildMBR(r.Read(0, Sector), []MBRPart{{0x0C, start, total}})}}, ws...)
	}
	return Fix{T("Rebuild FAT32 boot sector + partition table"),
		fmt.Sprintf(T("Write a new FAT32 boot sector at sector %d (FAT at %d, %s clusters) and an MBR pointing to it."),
			start, fat1, human(g.ClusterSize)), ws}
}

type RepairResult struct {
	Device   string
	Backup   string
	Written  int64
	Verified bool
	Partial  bool // the card kept some of the changes
	Err      error
}

func ApplyRepair(devPath string, r *Reader, fixes []Fix, backupDir string) RepairResult {
	os.MkdirAll(backupDir, 0o755)
	stamp := time.Now().Format("20060102_150405")
	bpath := filepath.Join(backupDir, "repair-backup-"+stamp+".bin")
	var regions []backupRegion
	var old []Write
	var buf bytes.Buffer
	for _, fx := range fixes {
		for _, w := range fx.Writes {
			before := r.Read(w.Off, len(w.Data))
			old = append(old, Write{w.Off, before})
			regions = append(regions, backupRegion{w.Off, int64(len(w.Data)), int64(buf.Len()), fx.Title})
			buf.Write(before)
		}
	}
	res := RepairResult{Device: devPath, Backup: bpath}
	if err := os.WriteFile(bpath, buf.Bytes(), 0o644); err != nil {
		res.Err = fmt.Errorf(T("cannot save backup, nothing written: %w"), err)
		return res
	}
	meta, _ := json.MarshalIndent(backupMeta{stamp, devPath, r.Size, regions}, "", "  ")
	if err := os.WriteFile(bpath+".json", meta, 0o644); err != nil {
		res.Err = fmt.Errorf(T("cannot save backup, nothing written: %w"), err)
		return res
	}

	r.Close()
	ws, err := OpenForWrite(devPath)
	if err != nil {
		res.Err = err
		return res
	}
	for _, fx := range fixes {
		for _, w := range fx.Writes {
			if err := ws.Write(w.Off, w.Data); err != nil {
				res.Err = err
				ws.Close()
				return res
			}
			res.Written += int64(len(w.Data))
		}
	}
	ws.Close()
	time.Sleep(time.Second)
	rr, err := OpenReader(devPath)
	if err != nil {
		res.Err = err
		return res
	}
	defer rr.Close()
	res.Verified = true
	for _, fx := range fixes {
		for _, w := range fx.Writes {
			if !bytes.Equal(rr.Read(w.Off, len(w.Data)), w.Data) {
				res.Verified = false
			}
		}
	}
	res.Partial = !res.Verified && !sameOnMedia(rr, old)
	return res
}
