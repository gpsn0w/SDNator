"""Parsers (and a few builders) for MBR, GPT and FAT/exFAT/NTFS boot sectors."""
from __future__ import annotations

import os
import struct
import uuid
from dataclasses import dataclass, field

u8 = lambda b, o: b[o]
u16 = lambda b, o: struct.unpack_from("<H", b, o)[0]
u32 = lambda b, o: struct.unpack_from("<I", b, o)[0]
u64 = lambda b, o: struct.unpack_from("<Q", b, o)[0]

FAT_PART_TYPES = {0x01: "FAT12", 0x04: "FAT16", 0x06: "FAT16", 0x0B: "FAT32", 0x0C: "FAT32",
                  0x0E: "FAT16", 0x07: "exFAT/NTFS", 0x83: "Linux", 0xEE: "GPT protective",
                  0x0F: "Extended", 0x05: "Extended", 0x1C: "FAT32 (hidden)", 0x1B: "FAT32 (hidden)"}


@dataclass
class BootInfo:
    fstype: str                # FAT12 / FAT16 / FAT32 / exFAT / NTFS
    bps: int
    total_sectors: int
    hidden: int                # partition start LBA as recorded inside the boot sector
    label: str = ""
    raw: bytes = b""
    f: dict = field(default_factory=dict)   # filesystem-specific fields

    @property
    def size(self) -> int:
        return self.total_sectors * self.bps


def _is_pow2(n: int) -> bool:
    return n > 0 and n & (n - 1) == 0


def parse_fat(b: bytes) -> BootInfo | None:
    if len(b) < 512 or b[510:512] != b"\x55\xaa":
        return None
    if b[0] not in (0xEB, 0xE9):
        return None
    bps = u16(b, 11)
    spc = b[13]
    reserved = u16(b, 14)
    nfats = b[16]
    root_ent = u16(b, 17)
    tot16 = u16(b, 19)
    media = b[21]
    fsz16 = u16(b, 22)
    hidden = u32(b, 28)
    tot32 = u32(b, 32)
    if bps not in (512, 1024, 2048, 4096) or not _is_pow2(spc) or spc > 128:
        return None
    if reserved < 1 or nfats not in (1, 2) or not (media == 0xF0 or media >= 0xF8):
        return None
    total = tot16 or tot32
    if fsz16:
        fatsz = fsz16
        label = b[43:54]
        f32 = {}
    else:
        fatsz = u32(b, 36)
        label = b[71:82]
        f32 = {"ext_flags": u16(b, 40), "root_cluster": u32(b, 44), "fsinfo": u16(b, 48),
               "backup_boot": u16(b, 50)}
        if root_ent != 0:
            return None
    if not total or not fatsz:
        return None
    rds = (root_ent * 32 + bps - 1) // bps
    first_data = reserved + nfats * fatsz + rds
    if first_data >= total:
        return None
    clusters = (total - first_data) // spc
    if clusters < 4085:
        t = "FAT12"
    elif clusters < 65525:
        t = "FAT16"
    else:
        t = "FAT32"
    if t == "FAT32" and fsz16:
        return None
    if t != "FAT32" and not fsz16:
        # FAT32 BPB but too few clusters: still treat as FAT32 (some tools do this)
        t = "FAT32"
    f = {"spc": spc, "reserved": reserved, "nfats": nfats, "root_ent": root_ent, "media": media,
         "fatsz": fatsz, "rds": rds, "first_data": first_data, "clusters": clusters}
    f.update(f32)
    return BootInfo(t, bps, total, hidden, label.decode("ascii", "replace").strip(), bytes(b[:512]), f)


def parse_exfat(b: bytes) -> BootInfo | None:
    if len(b) < 512 or b[3:11] != b"EXFAT   " or b[510:512] != b"\x55\xaa":
        return None
    if any(b[11:64]):
        return None
    bps_shift, spc_shift, nfats = b[108], b[109], b[110]
    if not 9 <= bps_shift <= 12 or spc_shift > 25 - bps_shift or nfats not in (1, 2):
        return None
    bps = 1 << bps_shift
    f = {"part_offset": u64(b, 64), "vol_len": u64(b, 72), "fat_offset": u32(b, 80),
         "fat_len": u32(b, 84), "heap_offset": u32(b, 88), "cluster_count": u32(b, 92),
         "root_cluster": u32(b, 96), "serial": u32(b, 100), "spc": 1 << spc_shift,
         "nfats": nfats, "flags": u16(b, 106)}
    if f["fat_offset"] < 24 or f["heap_offset"] < f["fat_offset"] + f["fat_len"] * nfats:
        return None
    if f["root_cluster"] < 2 or f["root_cluster"] > f["cluster_count"] + 1:
        return None
    return BootInfo("exFAT", bps, f["vol_len"], f["part_offset"], "", bytes(b[:512]), f)


def parse_ntfs(b: bytes) -> BootInfo | None:
    if len(b) < 512 or b[3:11] != b"NTFS    " or b[510:512] != b"\x55\xaa":
        return None
    bps = u16(b, 11)
    spc = b[13]
    if bps not in (512, 1024, 2048, 4096):
        return None
    f = {"spc": spc, "mft_cluster": u64(b, 48), "mftmirr_cluster": u64(b, 56)}
    return BootInfo("NTFS", bps, u64(b, 40), u32(b, 28), "", bytes(b[:512]), f)


def parse_boot(b: bytes) -> BootInfo | None:
    return parse_exfat(b) or parse_ntfs(b) or parse_fat(b)


# ------------------------------------------------------------------ MBR / GPT
@dataclass
class PartEntry:
    index: int
    ptype: int | str
    start_lba: int
    sectors: int

    @property
    def type_name(self) -> str:
        if isinstance(self.ptype, str):
            return self.ptype
        return FAT_PART_TYPES.get(self.ptype, f"0x{self.ptype:02X}")


def parse_mbr(b: bytes, disk_sectors: int) -> list[PartEntry] | None:
    """Return partition entries if sector 0 looks like a sane MBR, else None."""
    if len(b) < 512 or b[510:512] != b"\x55\xaa":
        return None
    parts = []
    for i in range(4):
        e = b[446 + i * 16: 462 + i * 16]
        status, ptype = e[0], e[4]
        start, count = u32(e, 8), u32(e, 12)
        if ptype == 0:
            if any(e):
                return None
            continue
        if status not in (0x00, 0x80):
            return None
        if start == 0 or count == 0:
            return None
        if disk_sectors and start >= disk_sectors:
            return None
        parts.append(PartEntry(i + 1, ptype, start, count))
    return parts


def parse_gpt(hdr: bytes, entries: bytes) -> list[PartEntry] | None:
    if hdr[:8] != b"EFI PART":
        return None
    n, esz = u32(hdr, 80), u32(hdr, 84)
    parts = []
    for i in range(min(n, 128)):
        e = entries[i * esz:(i + 1) * esz]
        if len(e) < 56 or not any(e[:16]):
            continue
        tguid = str(uuid.UUID(bytes_le=e[:16])).upper()
        first, last = u64(e, 32), u64(e, 40)
        name = e[56:128].decode("utf-16-le", "ignore").rstrip("\0")
        parts.append(PartEntry(i + 1, name or tguid[:8], first, last - first + 1))
    return parts


def build_mbr(old_sector0: bytes, parts: list[tuple[int, int, int]]) -> bytes:
    """parts: (type, start_lba, sectors). Keeps old boot code / disk id if present."""
    if len(old_sector0) == 512 and old_sector0[510:512] == b"\x55\xaa" and any(old_sector0[440:444]):
        mbr = bytearray(old_sector0[:446])
    else:
        mbr = bytearray(446)
        mbr[440:444] = os.urandom(4)
    for i in range(4):
        if i < len(parts):
            t, s, c = parts[i]
            ent = bytearray(16)
            ent[0] = 0x00
            ent[1:4] = b"\xfe\xff\xff"   # CHS: "use LBA"
            ent[4] = t
            ent[5:8] = b"\xfe\xff\xff"
            struct.pack_into("<II", ent, 8, s, c)
            mbr += ent
        else:
            mbr += bytes(16)
    mbr += b"\x55\xaa"
    return bytes(mbr)


def mbr_type_for(fstype: str, sectors: int) -> int:
    return {"FAT32": 0x0C, "FAT16": 0x0E, "FAT12": 0x01}.get(fstype, 0x07)


def build_fat32_boot(total_sectors: int, hidden: int, reserved: int, fatsz: int, spc: int,
                     nfats: int = 2, root_cluster: int = 2, label: str = "RECOVERED") -> bytes:
    """A fresh FAT32 boot sector (no boot code) with the given geometry."""
    b = bytearray(512)
    b[0:3] = b"\xeb\x58\x90"
    b[3:11] = b"SDNATOR "
    struct.pack_into("<HBHBHHBHHHII", b, 11, 512, spc, reserved, nfats, 0, 0, 0xF8, 0,
                     63, 255, hidden, total_sectors)
    struct.pack_into("<IHHIHH", b, 36, fatsz, 0, 0, root_cluster, 1, 6)
    b[64] = 0x80
    b[66] = 0x29
    b[67:71] = os.urandom(4)
    b[71:82] = label.upper().encode("ascii", "replace")[:11].ljust(11)
    b[82:90] = b"FAT32   "
    b[510:512] = b"\x55\xaa"
    return bytes(b)


def build_fsinfo() -> bytes:
    b = bytearray(512)
    struct.pack_into("<I", b, 0, 0x41615252)
    struct.pack_into("<I", b, 484, 0x61417272)
    struct.pack_into("<II", b, 488, 0xFFFFFFFF, 0xFFFFFFFF)   # unknown free / next free
    struct.pack_into("<I", b, 508, 0xAA550000)
    return bytes(b)
