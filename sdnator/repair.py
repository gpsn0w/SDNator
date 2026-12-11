"""Make a RAW card mountable again by rewriting only the damaged metadata.

Every fix is a short list of sector writes planned up front. Before anything is
written, the sectors about to be overwritten are saved to a backup file, and
after writing they are read back: if the card silently ignores the write, its
controller has locked itself read-only (common failure mode of worn-out cards).
"""
from __future__ import annotations

import json
import os
import time
from dataclasses import dataclass, field

from .analyze import Analysis, Volume
from .blockio import SECTOR, BlockReader
from .bootsect import build_fat32_boot, build_fsinfo, build_mbr, mbr_type_for, parse_mbr


@dataclass
class Fix:
    title: str
    detail: str
    writes: list[tuple[int, bytes]] = field(default_factory=list)


def plan(r: BlockReader, a: Analysis) -> list[Fix]:
    fixes: list[Fix] = []
    s0 = r.read(0, SECTOR)
    vols = sorted(a.volumes, key=lambda v: v.start)

    for v in vols:
        if v.geometry:
            fixes.append(_rebuild_fat32_fix(r, v))
            continue
        if v.primary_ok or not v.backup_ok or v.backup_offset is None:
            continue
        bi = v.boot
        if bi.fstype == "FAT32":
            data = r.read(v.backup_offset, 3 * bi.bps)   # boot + FSInfo + spare
            fixes.append(Fix("Restore FAT32 boot sector",
                             f"Copy the intact backup (sector {v.backup_offset // SECTOR}) over the damaged "
                             f"boot sector at sector {v.start // SECTOR}.", [(v.start, data)]))
        elif bi.fstype == "exFAT":
            data = r.read(v.backup_offset, 12 * bi.bps)
            fixes.append(Fix("Restore exFAT boot region",
                             f"Copy the 12-sector backup boot region over the damaged main region at "
                             f"sector {v.start // SECTOR}.", [(v.start, data)]))
        elif bi.fstype == "NTFS":
            data = r.read(v.backup_offset, bi.bps)
            fixes.append(Fix("Restore NTFS boot sector",
                             f"Copy the backup boot sector from the end of the volume to sector "
                             f"{v.start // SECTOR}.", [(v.start, data)]))

    # Partition table: needed when volumes exist that the table does not describe.
    table = parse_mbr(s0, r.size // SECTOR) if a.layout != "superfloppy" else None
    described = {p.start_lba * SECTOR for p in (table or [])}
    lost = [v for v in vols if v.start > 0 and v.start not in described and not v.from_table]
    if a.layout != "superfloppy" and lost and not a.layout.startswith("GPT"):
        if any(v.geometry for v in lost):
            pass  # the FAT32 rebuild writes its own MBR
        else:
            entries = [(mbr_type_for(v.fstype, v.size // SECTOR), v.start // SECTOR,
                        min(v.size, r.size - v.start) // SECTOR) for v in lost[:4]]
            mbr = build_mbr(s0, entries)
            desc = ", ".join(f"{v.fstype} @ sector {v.start // SECTOR}" for v in lost[:4])
            fixes.append(Fix("Rebuild partition table",
                             f"Write a new MBR that points to the volume(s) found: {desc}.",
                             [(0, mbr)]))
    return fixes


def _rebuild_fat32_fix(r: BlockReader, v: Volume) -> Fix:
    g = v.geometry
    fat1 = g["fat_offsets"][0] // SECTOR
    reserved = 32 if fat1 > 32 else fat1 - 1
    start = fat1 - reserved
    fatsz = g["fat_bytes"] // SECTOR
    spc = g["cluster_size"] // SECTOR
    data_lba = g["data_offset"] // SECTOR
    total = min(r.size // SECTOR - start, (data_lba - start) + g["cluster_count"] * spc)
    boot = build_fat32_boot(total, start, reserved, fatsz, spc, 2, g["root_cluster"])
    fsinfo = build_fsinfo()
    writes = [(start * SECTOR, boot + fsinfo), ((start + 6) * SECTOR, boot + fsinfo)]
    if start > 0:
        s0 = r.read(0, SECTOR)
        writes.insert(0, (0, build_mbr(s0, [(0x0C, start, total)])))
    return Fix("Rebuild FAT32 boot sector + partition table",
               f"Write a new FAT32 boot sector at sector {start} (FAT at {fat1}, "
               f"{g['cluster_size'] // 1024 or 0.5} KB clusters) and an MBR pointing to it.", writes)


def apply(dev_path: str, r: BlockReader, fixes: list[Fix], backup_dir: str) -> dict:
    from .devices import WriteSession

    os.makedirs(backup_dir, exist_ok=True)
    stamp = time.strftime("%Y%m%d_%H%M%S")
    bpath = os.path.join(backup_dir, f"repair-backup-{stamp}.bin")
    meta = {"device": dev_path, "created": stamp, "regions": []}
    with open(bpath, "wb") as bf:
        pos = 0
        for fx in fixes:
            for off, data in fx.writes:
                old = r.read(off, len(data))
                bf.write(old)
                meta["regions"].append({"offset": off, "length": len(data), "backup_pos": pos,
                                        "fix": fx.title})
                pos += len(old)
    with open(bpath + ".json", "w") as f:
        json.dump(meta, f, indent=2)

    result = {"backup": bpath, "written": 0, "verified": True, "error": None}
    r.close()
    try:
        with WriteSession(dev_path) as ws:
            for fx in fixes:
                for off, data in fx.writes:
                    ws.write(off, data)
                    result["written"] += len(data)
    except OSError as e:
        result["error"] = str(e)
        result["verified"] = False
        return result
    time.sleep(1)
    with BlockReader(dev_path) as rr:
        for fx in fixes:
            for off, data in fx.writes:
                if rr.read(off, len(data)) != data:
                    result["verified"] = False
    return result
