"""Diagnose why a card shows up as RAW and locate every recoverable volume.

Order of attempts:
 1. Partition table (MBR / GPT) or a volume that starts at sector 0.
 2. For each volume: primary boot sector, then its backup copy.
 3. Deep scan of the first part of the card for lost boot sectors (primary or backup).
 4. FAT32 geometry reconstruction from the FAT tables alone, when every boot
    sector is gone.
"""
from __future__ import annotations

from collections import Counter
from dataclasses import dataclass, field

from .blockio import SECTOR, BlockReader
from .bootsect import BootInfo, PartEntry, parse_boot, parse_exfat, parse_fat, parse_gpt, parse_mbr, parse_ntfs

OK, WARN, BAD, INFO = "ok", "warn", "bad", "info"


@dataclass
class Volume:
    fstype: str
    start: int                     # byte offset of the volume
    size: int
    source: str                    # how we found it
    boot: BootInfo | None = None
    primary_ok: bool = False
    backup_ok: bool = False
    backup_offset: int | None = None
    geometry: dict | None = None   # for rebuilt FAT32
    label: str = ""
    from_table: bool = False

    @property
    def recoverable(self) -> bool:
        return self.fstype in ("FAT12", "FAT16", "FAT32", "exFAT")


@dataclass
class Analysis:
    path: str
    size: int
    layout: str = "unknown"              # MBR / GPT / superfloppy / none
    sector0: str = ""
    partitions: list[PartEntry] = field(default_factory=list)
    volumes: list[Volume] = field(default_factory=list)
    findings: list[tuple[str, str]] = field(default_factory=list)
    bad_bytes: int = 0

    def add(self, level: str, msg: str) -> None:
        self.findings.append((level, msg))


# ------------------------------------------------------------------ helpers
def _backup_location(bi: BootInfo, start: int, part_size: int | None) -> int | None:
    if bi.fstype == "FAT32":
        bb = bi.f.get("backup_boot", 6)
        return start + (bb or 6) * bi.bps
    if bi.fstype == "exFAT":
        return start + 12 * bi.bps
    if bi.fstype == "NTFS":
        return start + bi.total_sectors * bi.bps
    return None


def _fat_sig_ok(r: BlockReader, bi: BootInfo, start: int) -> bool:
    """Does a FAT table sit where this boot sector says it should?"""
    if bi.fstype == "exFAT":
        b = r.read(start + bi.f["fat_offset"] * bi.bps, 8)
        return b[:4] == b"\xf8\xff\xff\xff"
    if bi.fstype == "NTFS":
        b = r.read(start + bi.f["mft_cluster"] * bi.f["spc"] * bi.bps, 4)
        return b == b"FILE"
    b = r.read(start + bi.f["reserved"] * bi.bps, 4)
    return len(b) == 4 and b[0] == bi.f["media"] and b[1] == 0xFF and b[2] == 0xFF


def _probe_volume(r: BlockReader, start: int, size_hint: int | None, a: Analysis,
                  source: str, from_table: bool) -> Volume | None:
    prim_raw = r.read(start, SECTOR)
    prim = parse_boot(prim_raw)
    if prim and not _fat_sig_ok(r, prim, start):
        prim_tables_bad = True
    else:
        prim_tables_bad = False

    backup = None
    boff = None
    if prim:
        boff = _backup_location(prim, start, size_hint)
        if boff is not None:
            backup = parse_boot(r.read(boff, SECTOR))
    else:
        # Try every known backup location.
        candidates = [(6, "FAT32"), (12, "exFAT")]
        for sec, kind in candidates:
            b = parse_boot(r.read(start + sec * SECTOR, SECTOR))
            if b and b.fstype.startswith("FAT" if kind == "FAT32" else "exFAT"):
                backup, boff = b, start + sec * SECTOR
                break
        if not backup and size_hint:
            last = start + size_hint - SECTOR
            b = parse_ntfs(r.read(last, SECTOR))
            if b:
                backup, boff = b, last
    bi = prim or backup
    if not bi:
        return None
    v = Volume(bi.fstype, start, bi.size or (size_hint or 0), source, bi,
               primary_ok=bool(prim), backup_ok=bool(backup), backup_offset=boff,
               label=bi.label, from_table=from_table)
    if prim_tables_bad:
        a.add(WARN, f"Boot sector at {start // SECTOR} found, but its FAT table looks damaged.")
    return v


# ------------------------------------------------------------------ deep scan
def deep_scan(r: BlockReader, limit: int, a: Analysis) -> list[Volume]:
    """Search the first ``limit`` bytes for boot sectors (primary or backup)."""
    found: dict[int, Volume] = {}
    chunk = 4 << 20
    pos = 0
    end = min(limit, r.size)
    while pos < end:
        data = r.read(pos, min(chunk, end - pos))
        for off in range(0, len(data) - 511, SECTOR):
            if data[off + 510] != 0x55 or data[off + 511] != 0xAA:
                continue
            sec = data[off:off + 512]
            bi = parse_boot(sec)
            if not bi:
                continue
            at = pos + off
            if bi.fstype == "exFAT":
                cands = [at, at - 12 * SECTOR]
                pref = bi.hidden * SECTOR
            elif bi.fstype == "NTFS":
                cands = [at, at - bi.total_sectors * bi.bps]
                pref = bi.hidden * SECTOR
            elif bi.fstype == "FAT32":
                cands = [at, at - (bi.f.get("backup_boot") or 6) * bi.bps]
                pref = bi.hidden * SECTOR
            else:
                cands = [at]
                pref = at
            cands.sort(key=lambda s: s != pref)
            for s in cands:
                if s < 0 or s in found:
                    continue
                if _fat_sig_ok(r, bi, s):
                    is_backup = s != at
                    found[s] = Volume(bi.fstype, s, bi.size, "deep scan (backup boot sector)" if is_backup
                                      else "deep scan (boot sector)", bi,
                                      primary_ok=not is_backup, backup_ok=is_backup,
                                      backup_offset=at if is_backup else None, label=bi.label)
                    break
        pos += chunk
    # drop volumes nested inside another one (e.g. FAT16 image stored in a file)
    vols = sorted(found.values(), key=lambda v: v.start)
    out: list[Volume] = []
    for v in vols:
        if out and v.start < out[-1].start + out[-1].size:
            continue
        out.append(v)
    return out


# ------------------------------------------------------------------ FAT32 rebuild
def _is_fat32_start(b: bytes) -> bool:
    return (len(b) >= 8 and (b[0] == 0xF0 or b[0] >= 0xF8) and b[1] == 0xFF and b[2] == 0xFF
            and (b[3] & 0x0F) == 0x0F and (int.from_bytes(b[4:8], "little") & 0x0FFFFFFF) >= 0x0FFFFFF8)


def rebuild_fat32(r: BlockReader, limit: int) -> dict | None:
    """Recover FAT32 geometry when every boot sector is destroyed.

    Finds the two FAT copies (identical tables starting with the media/EOC
    signature); their distance is the FAT size. The data area follows the second
    FAT. Cluster size is solved from sub-directories: a directory at cluster c
    begins with a '.' entry pointing at c, so (offset - data_start) = (c-2)*csize.
    """
    end = min(limit, r.size)
    cands: list[int] = []
    pos = 0
    chunk = 4 << 20
    while pos < end and len(cands) < 64:
        data = r.read(pos, min(chunk, end - pos))
        for off in range(0, len(data), SECTOR):
            if _is_fat32_start(data[off:off + 8]):
                cands.append(pos + off)
        pos += chunk
    if not cands:
        return None
    pair = None
    for i, a in enumerate(cands):
        head_a = r.read(a, 4096)
        for b in cands[i + 1:]:
            if r.read(b, 4096) == head_a:
                pair = (a, b)
                break
        if pair:
            break
    if not pair:
        return None
    fat1, fat2 = pair
    fat_bytes = fat2 - fat1
    data_start = fat2 + fat_bytes
    entries = fat_bytes // 4
    # Solve cluster size from '.' entries of sub-directories.
    votes: Counter = Counter()
    scan_end = min(r.size, data_start + (256 << 20))
    pos = data_start
    while pos < scan_end and sum(votes.values()) < 40:
        data = r.read(pos, min(chunk, scan_end - pos))
        for off in range(0, len(data) - 63, SECTOR):
            e = data[off:off + 64]
            if e[:11] == b".          " and e[11] & 0x10 and e[32:43] == b"..         ":
                c = (int.from_bytes(e[20:22], "little") << 16) | int.from_bytes(e[26:28], "little")
                rel = pos + off - data_start
                if c > 2 and rel > 0 and rel % (c - 2) == 0:
                    cs = rel // (c - 2)
                    if cs >= 512 and cs & (cs - 1) == 0 and cs <= 128 * 1024:
                        votes[cs] += 1
        pos += chunk
    if votes:
        csize = votes.most_common(1)[0][0]
    else:
        # No sub-directories: estimate from card size and FAT size.
        avail = r.size - data_start
        csize = 512
        while csize < 64 * 1024 and avail / csize > entries:
            csize *= 2
    clusters = min(entries - 2, (r.size - data_start) // csize)
    return {"fat_offsets": [fat1, fat2], "fat_bytes": fat_bytes, "data_offset": data_start,
            "cluster_size": csize, "cluster_count": clusters, "root_cluster": 2,
            "votes": sum(votes.values())}


# ------------------------------------------------------------------ main entry
def analyze(r: BlockReader, scan_limit: int = 256 << 20) -> Analysis:
    a = Analysis(r.path, r.size)
    disk_sectors = r.size // SECTOR
    s0 = r.read(0, SECTOR)
    bad0 = r.bad_bytes > 0
    if bad0:
        a.add(BAD, "Sector 0 cannot be read — the card itself has read errors.")
    if not any(s0):
        a.sector0 = "empty (all zeros)"
        a.add(BAD, "Sector 0 is blank: partition table and boot record are gone.")
    vbr = parse_boot(s0)
    if vbr:
        a.layout = "superfloppy"
        a.sector0 = f"{vbr.fstype} boot sector (no partition table)"
        v = _probe_volume(r, 0, r.size, a, "boot sector at sector 0", True)
        if v:
            a.volumes.append(v)
    else:
        parts = parse_mbr(s0, disk_sectors)
        if parts is not None and parts:
            if any(p.ptype == 0xEE for p in parts):
                hdr = r.read(SECTOR, SECTOR)
                ents = r.read(2 * SECTOR, 32 * SECTOR)
                g = parse_gpt(hdr, ents)
                if g is not None:
                    a.layout, a.sector0, parts = "GPT", "protective MBR + GPT", g
                else:
                    a.add(BAD, "Protective MBR found but the GPT header is damaged.")
                    a.layout, a.sector0 = "GPT (damaged)", "protective MBR"
                    parts = []
            else:
                a.layout, a.sector0 = "MBR", "MBR partition table"
            a.partitions = parts
            for p in parts:
                if p.ptype in (0x05, 0x0F, 0xEE):
                    continue
                v = _probe_volume(r, p.start_lba * SECTOR, p.sectors * SECTOR, a,
                                  f"partition {p.index}", True)
                if v:
                    a.volumes.append(v)
                else:
                    a.add(BAD, f"Partition {p.index} ({p.type_name}) at sector {p.start_lba}: "
                               "no readable boot sector (primary and backup).")
        elif any(s0):
            a.sector0 = "unrecognised data"
            a.add(BAD, "Sector 0 holds garbage: the partition table is corrupt.")

    for v in a.volumes:
        if v.primary_ok and v.backup_ok:
            a.add(OK, f"{v.fstype} volume at sector {v.start // SECTOR}: boot sector and backup are intact.")
        elif v.backup_ok:
            a.add(WARN, f"{v.fstype} volume at sector {v.start // SECTOR}: primary boot sector damaged, "
                        "backup copy is intact → repairable.")
        elif v.fstype in ("FAT12", "FAT16"):
            a.add(OK, f"{v.fstype} volume at sector {v.start // SECTOR}: boot sector intact.")
        else:
            a.add(WARN, f"{v.fstype} volume at sector {v.start // SECTOR}: backup boot sector missing.")

    if not a.volumes:
        a.add(INFO, f"Scanning the first {scan_limit >> 20} MB for lost boot sectors…")
        for v in deep_scan(r, scan_limit, a):
            a.volumes.append(v)
            how = "backup copy" if v.backup_ok and not v.primary_ok else "boot sector"
            a.add(WARN, f"Found a lost {v.fstype} volume at sector {v.start // SECTOR} via its {how}. "
                        "The partition table no longer points to it → repairable.")

    if not a.volumes:
        g = rebuild_fat32(r, scan_limit)
        if g:
            size = r.size - g["fat_offsets"][0]
            v = Volume("FAT32", g["fat_offsets"][0], size, "rebuilt from FAT tables", None,
                       geometry=g)
            a.volumes.append(v)
            a.add(WARN, "Every boot sector is gone, but both FAT tables survived. Rebuilt the FAT32 "
                        f"geometry (cluster {g['cluster_size'] // 1024 or 0.5} KB, "
                        f"{g['votes']} directory confirmations).")
        else:
            a.add(BAD, "No filesystem structures could be found. Use the deep scan (file carving) "
                       "to pull photos, videos and documents out by their signatures.")

    for v in a.volumes:
        if v.fstype == "NTFS":
            a.add(INFO, "NTFS volume found: SDNator rebuilds its boot sector but extracts files by carving.")
    a.bad_bytes = r.bad_bytes
    if r.bad_bytes:
        a.add(BAD, f"{r.bad_bytes} bytes could not be read during analysis — the flash is failing. "
                   "Image the card before doing anything else.")
    return a


def open_volume(r: BlockReader, v: Volume):
    """Return a FatVolume / ExFatVolume for a recoverable Volume."""
    from .fat import ExFatVolume, FatVolume

    if v.geometry:
        g = v.geometry
        return FatVolume(r, fstype="FAT32", bps=512, spc=g["cluster_size"] // 512,
                         fat_offsets=g["fat_offsets"], fat_bytes=g["fat_bytes"],
                         data_offset=g["data_offset"], cluster_count=g["cluster_count"],
                         root_cluster=g["root_cluster"])
    if v.fstype == "exFAT":
        return ExFatVolume(r, v.start, v.boot)
    if v.fstype in ("FAT12", "FAT16", "FAT32"):
        return FatVolume.from_boot(r, v.start, v.boot)
    return None
