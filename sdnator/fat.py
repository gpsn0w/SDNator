"""FAT12/16/32 and exFAT readers that work from a damaged volume.

Both can start from a boot sector found anywhere (primary, backup, or rebuilt
geometry), merge the two FAT copies sector by sector when one is damaged, walk
the directory tree (optionally including deleted entries) and copy files out
while tolerating broken cluster chains and unreadable sectors.
"""
from __future__ import annotations

import os
from array import array
from typing import Callable

from .blockio import BlockReader
from .bootsect import BootInfo
from .fs_common import Entry, ExtractStats, dos_datetime, safe_name, unique_path

MAX_DIR_BYTES = 8 << 20
ProgressCB = Callable[[int, int, str], None]


def _merge_fat_copies(copies: list[bytes]) -> bytes:
    if len(copies) == 1:
        return copies[0]
    a, b = copies[0], copies[1]
    if a == b:
        return a
    out = bytearray(a)
    zero = bytes(512)
    for i in range(0, min(len(a), len(b)), 512):
        if a[i:i + 512] == zero and b[i:i + 512] != zero:
            out[i:i + 512] = b[i:i + 512]
    return bytes(out)


class VolumeBase:
    """Common tree-walk and extraction logic."""

    fstype = "?"
    cluster_size = 512
    cluster_count = 0
    data_offset = 0

    def __init__(self, reader: BlockReader):
        self.r = reader
        self.fat: array = array("I")

    # implemented by subclasses
    def root(self) -> Entry: ...
    def read_dir(self, ent: Entry, include_deleted: bool) -> list[Entry]: ...
    def eoc(self, v: int) -> bool: ...

    def cluster_offset(self, c: int) -> int:
        return self.data_offset + (c - 2) * self.cluster_size

    def valid_cluster(self, c: int) -> bool:
        return 2 <= c < self.cluster_count + 2

    def chain(self, start: int, need: int) -> tuple[list[int], bool]:
        """Follow the FAT. Returns (clusters, intact). Falls back to contiguous."""
        out: list[int] = []
        seen = set()
        c = start
        intact = True
        while len(out) < need:
            if not self.valid_cluster(c) or c in seen:
                intact = False
                break
            out.append(c)
            seen.add(c)
            if len(out) >= need:
                break
            v = self.fat[c] if c < len(self.fat) else 0
            if self.valid_cluster(v) and v not in seen:
                c = v
                continue
            intact = False
            break
        if len(out) < need:
            # Chain broken: assume the rest follows contiguously (most common layout).
            c = (out[-1] + 1) if out else start
            while len(out) < need and self.valid_cluster(c):
                out.append(c)
                c += 1
        return out, intact

    def runs(self, clusters: list[int]) -> list[tuple[int, int]]:
        res: list[tuple[int, int]] = []
        cs = self.cluster_size
        for c in clusters:
            off = self.cluster_offset(c)
            if res and res[-1][0] + res[-1][1] == off:
                res[-1] = (res[-1][0], res[-1][1] + cs)
            else:
                res.append((off, cs))
        return res

    def file_clusters(self, e: Entry) -> tuple[list[int], bool]:
        need = -(-e.size // self.cluster_size)
        if need == 0:
            return [], True
        if e.contiguous or e.deleted:
            cl = [c for c in range(e.first_cluster, e.first_cluster + need) if self.valid_cluster(c)]
            return cl, len(cl) == need
        return self.chain(e.first_cluster, need)

    # ------------------------------------------------------------ tree
    def tree(self, include_deleted: bool = False) -> Entry:
        root = self.root()
        seen: set[int] = set()

        def walk(d: Entry, depth: int) -> None:
            if depth > 64 or d.first_cluster in seen:
                return
            seen.add(d.first_cluster)
            try:
                d.children = self.read_dir(d, include_deleted)
            except Exception:
                d.children = []
            for ch in d.children:
                if ch.is_dir:
                    walk(ch, depth + 1)

        walk(root, 0)
        return root

    @staticmethod
    def count(root: Entry) -> tuple[int, int, int]:
        files = size = deleted = 0
        stack = [root]
        while stack:
            d = stack.pop()
            for ch in d.children:
                if ch.is_dir:
                    stack.append(ch)
                else:
                    files += 1
                    size += ch.size
                    deleted += ch.deleted
        return files, size, deleted

    # ------------------------------------------------------------ extract
    def extract(self, root: Entry, out_dir: str, deleted_dir: str | None,
                progress: ProgressCB | None = None, stats: ExtractStats | None = None) -> ExtractStats:
        st = stats or ExtractStats()
        done = [0]

        def write_file(e: Entry, dest_dir: str) -> None:
            os.makedirs(dest_dir, exist_ok=True)
            path = unique_path(os.path.join(dest_dir, safe_name(e.name)))
            clusters, intact = self.file_clusters(e)
            bad_before = self.r.bad_bytes
            remaining = e.size
            try:
                with open(path, "wb") as f:
                    for off, ln in self.runs(clusters):
                        while ln > 0 and remaining > 0:
                            n = min(ln, 4 << 20, remaining)
                            f.write(self.r.read(off, n))
                            off += n
                            ln -= n
                            remaining -= n
                            done[0] += n
                            if progress:
                                progress(st.files, done[0], e.name)
            except OSError as ex:
                st.failed += 1
                st.note(f"{path}: write failed ({ex})")
                return
            if e.mtime:
                try:
                    os.utime(path, (e.mtime, e.mtime))
                except (OSError, OverflowError):
                    pass
            st.files += 1
            st.bytes += e.size
            if e.deleted:
                st.deleted += 1
            bad = self.r.bad_bytes - bad_before
            if remaining > 0 or not intact or bad:
                st.partial += 1
                why = []
                if remaining > 0:
                    why.append(f"{remaining} bytes missing")
                if not intact and not e.deleted:
                    why.append("broken cluster chain (rest guessed)")
                if bad:
                    why.append(f"{bad} unreadable bytes zero-filled")
                if why:
                    st.note(f"{os.path.relpath(path, out_dir)}: " + ", ".join(why))
            # done[0] accounting for skipped tail
            done[0] += max(remaining, 0)

        def walk(d: Entry, rel: str, in_deleted: bool) -> None:
            for ch in d.children:
                deleted = in_deleted or ch.deleted
                if deleted and deleted_dir is None:
                    continue
                base = deleted_dir if deleted else out_dir
                if ch.is_dir:
                    st.dirs += 1
                    sub = os.path.join(rel, safe_name(ch.name))
                    os.makedirs(os.path.join(base, sub), exist_ok=True)
                    walk(ch, sub, deleted)
                else:
                    if deleted and not ch.deleted:
                        ch.deleted = True
                    write_file(ch, os.path.join(base, rel))

        os.makedirs(out_dir, exist_ok=True)
        walk(root, "", False)
        return st


# ============================================================ FAT12/16/32
def _lfn_checksum(name83: bytes) -> int:
    s = 0
    for c in name83:
        s = (((s & 1) << 7) + (s >> 1) + c) & 0xFF
    return s


_SFN_BAD = set(b'"*+,./:;<=>?[\\]|')


def _sfn_ok(n: bytes) -> bool:
    for i, c in enumerate(n):
        if c < 0x20 and not (i == 0 and c == 0x05):
            return False
        if c in _SFN_BAD:
            return False
    return n[0] != 0x20


class FatVolume(VolumeBase):
    def __init__(self, reader: BlockReader, *, fstype: str, bps: int, spc: int,
                 fat_offsets: list[int], fat_bytes: int, data_offset: int, cluster_count: int,
                 root_cluster: int = 2, root_dir_offset: int = 0, root_dir_bytes: int = 0,
                 label: str = ""):
        super().__init__(reader)
        self.fstype = fstype
        self.bps = bps
        self.cluster_size = bps * spc
        self.fat_offsets = fat_offsets
        self.fat_bytes = fat_bytes
        self.data_offset = data_offset
        self.cluster_count = cluster_count
        self.root_cluster = root_cluster
        self.root_dir_offset = root_dir_offset
        self.root_dir_bytes = root_dir_bytes
        self.label = label
        self._load_fat()

    @classmethod
    def from_boot(cls, reader: BlockReader, start: int, bi: BootInfo) -> "FatVolume":
        f = bi.f
        bps = bi.bps
        fat0 = start + f["reserved"] * bps
        fats = [fat0 + i * f["fatsz"] * bps for i in range(f["nfats"])]
        root_off = fat0 + f["nfats"] * f["fatsz"] * bps
        data = start + f["first_data"] * bps
        # clamp to media size (card may report less than the boot sector claims)
        max_clusters = max(0, (reader.size - data) // (bps * f["spc"]))
        cc = min(f["clusters"], max_clusters + 1)
        return cls(reader, fstype=bi.fstype, bps=bps, spc=f["spc"], fat_offsets=fats,
                   fat_bytes=f["fatsz"] * bps, data_offset=data, cluster_count=cc,
                   root_cluster=f.get("root_cluster", 0), root_dir_offset=root_off,
                   root_dir_bytes=f["rds"] * bps, label=bi.label)

    def _load_fat(self) -> None:
        need = {"FAT12": (self.cluster_count + 2) * 3 // 2 + 2,
                "FAT16": (self.cluster_count + 2) * 2,
                "FAT32": (self.cluster_count + 2) * 4}[self.fstype]
        n = min(self.fat_bytes, need + 512)
        copies = [self.r.read(o, n) for o in self.fat_offsets]
        raw = _merge_fat_copies(copies)
        if self.fstype == "FAT32":
            a = array("I")
            a.frombytes(raw[: len(raw) // 4 * 4])
            if a.itemsize != 4:
                raise RuntimeError("unexpected array size")
            for i in range(len(a)):
                a[i] &= 0x0FFFFFFF
            self.fat = a
        elif self.fstype == "FAT16":
            h = array("H")
            h.frombytes(raw[: len(raw) // 2 * 2])
            self.fat = array("I", h)
        else:
            a = array("I")
            for c in range(self.cluster_count + 2):
                o = c * 3 // 2
                if o + 1 >= len(raw):
                    break
                v = raw[o] | (raw[o + 1] << 8)
                a.append((v >> 4) if c & 1 else (v & 0xFFF))
            self.fat = a
        import sys
        if sys.byteorder != "little":
            self.fat.byteswap()

    def eoc(self, v: int) -> bool:
        return v >= {"FAT12": 0xFF8, "FAT16": 0xFFF8, "FAT32": 0x0FFFFFF8}[self.fstype]

    def root(self) -> Entry:
        return Entry("", True, 0, self.root_cluster if self.fstype == "FAT32" else 0)

    def _dir_bytes(self, d: Entry) -> bytes:
        if d.first_cluster == 0:
            return self.r.read(self.root_dir_offset, self.root_dir_bytes) if self.fstype != "FAT32" else b""
        cs = self.cluster_size
        maxc = MAX_DIR_BYTES // cs or 1
        if d.deleted:
            out = bytearray()
            c = d.first_cluster
            while self.valid_cluster(c) and len(out) < MAX_DIR_BYTES:
                blk = self.r.read(self.cluster_offset(c), cs)
                if out and not self._looks_like_dir(blk):
                    break
                out += blk
                if 0 in blk[::32]:
                    break
                c += 1
            return bytes(out)
        clusters = []
        seen = set()
        c = d.first_cluster
        while self.valid_cluster(c) and c not in seen and len(clusters) < maxc:
            clusters.append(c)
            seen.add(c)
            v = self.fat[c] if c < len(self.fat) else 0
            if not self.valid_cluster(v):
                break
            c = v
        return b"".join(self.r.read(o, l) for o, l in self.runs(clusters))

    @staticmethod
    def _looks_like_dir(blk: bytes) -> bool:
        good = bad = 0
        for i in range(0, min(len(blk), 4096), 32):
            e = blk[i:i + 32]
            if e[0] == 0:
                break
            if e[11] == 0x0F or (e[11] & 0xC0 == 0 and (e[0] in (0xE5, 0x2E) or _sfn_ok(e[:11]))):
                good += 1
            else:
                bad += 1
        return good > 0 and bad <= good // 4

    def read_dir(self, d: Entry, include_deleted: bool) -> list[Entry]:
        data = self._dir_bytes(d)
        res: list[Entry] = []
        lfn: list[tuple[int, int, str]] = []
        for i in range(0, len(data) - 31, 32):
            e = data[i:i + 32]
            first, attr = e[0], e[11]
            if first == 0x00:
                break
            deleted = first == 0xE5
            if attr & 0x3F == 0x0F:
                txt = (e[1:11] + e[14:26] + e[28:32]).decode("utf-16-le", "replace")
                lfn.append((first, e[13], txt))
                continue
            parts, lfn = lfn, []
            if attr & 0x08 or attr & 0xC0:
                continue
            if e[0] == 0x2E:
                continue
            if deleted and not include_deleted:
                continue
            n83 = e[:11]
            if not deleted and not _sfn_ok(n83):
                continue
            name = self._long_name(parts, n83, deleted) or self._short_name(n83, e[12], deleted)
            hi = int.from_bytes(e[20:22], "little") if self.fstype == "FAT32" else 0
            cl = (hi << 16) | int.from_bytes(e[26:28], "little")
            size = int.from_bytes(e[28:32], "little")
            is_dir = bool(attr & 0x10)
            mtime = dos_datetime(int.from_bytes(e[24:26], "little"), int.from_bytes(e[22:24], "little"))
            if deleted and not self.valid_cluster(cl) and (is_dir or size):
                continue
            if not deleted and is_dir and not self.valid_cluster(cl):
                continue
            if not is_dir and size and not self.valid_cluster(cl):
                continue
            res.append(Entry(name, is_dir, 0 if is_dir else size, cl, mtime, deleted))
        return res

    @staticmethod
    def _long_name(parts, n83: bytes, deleted: bool) -> str | None:
        if not parts:
            return None
        chks = {p[1] for p in parts}
        if len(chks) != 1:
            return None
        if not deleted:
            if parts[0][0] & 0x40 == 0 or chks.pop() != _lfn_checksum(n83):
                return None
        txt = "".join(p[2] for p in reversed(parts))
        txt = txt.split("\x00")[0].replace("￿", "")
        return txt or None

    @staticmethod
    def _short_name(n83: bytes, nt: int, deleted: bool) -> str:
        b = bytearray(n83)
        if b[0] == 0x05:
            b[0] = 0xE5
        base = b[:8].decode("cp437", "replace").rstrip()
        ext = b[8:].decode("cp437", "replace").rstrip()
        if nt & 0x08:
            base = base.lower()
        if nt & 0x10:
            ext = ext.lower()
        if deleted:
            base = "_" + base[1:]
        return f"{base}.{ext}" if ext else base


# ================================================================== exFAT
def _exfat_time(ts: int) -> float | None:
    return dos_datetime(ts >> 16, ts & 0xFFFF)


class ExFatVolume(VolumeBase):
    fstype = "exFAT"

    def __init__(self, reader: BlockReader, start: int, bi: BootInfo):
        super().__init__(reader)
        f = bi.f
        bps = bi.bps
        self.bps = bps
        self.cluster_size = bps * f["spc"]
        self.data_offset = start + f["heap_offset"] * bps
        max_clusters = max(0, (reader.size - self.data_offset) // self.cluster_size)
        self.cluster_count = min(f["cluster_count"], max_clusters + 1)
        self.root_cluster = f["root_cluster"]
        self.fat_offsets = [start + (f["fat_offset"] + i * f["fat_len"]) * bps for i in range(f["nfats"])]
        n = min(f["fat_len"] * bps, (self.cluster_count + 2) * 4 + 512)
        raw = _merge_fat_copies([self.r.read(o, n) for o in self.fat_offsets])
        a = array("I")
        a.frombytes(raw[: len(raw) // 4 * 4])
        import sys
        if sys.byteorder != "little":
            a.byteswap()
        self.fat = a
        self.label = ""

    def eoc(self, v: int) -> bool:
        return v >= 0xFFFFFFF8

    def root(self) -> Entry:
        return Entry("", True, 0, self.root_cluster)

    def _dir_bytes(self, d: Entry) -> bytes:
        if d.contiguous or d.deleted:
            ln = d.size or self.cluster_size
            return self.r.read(self.cluster_offset(d.first_cluster), min(ln, MAX_DIR_BYTES))
        if d.size:
            cl, _ = self.chain(d.first_cluster, max(1, -(-min(d.size, MAX_DIR_BYTES) // self.cluster_size)))
        else:
            # root: follow FAT strictly, no contiguous guessing
            cl = []
            seen = set()
            c = d.first_cluster
            while self.valid_cluster(c) and c not in seen and len(cl) * self.cluster_size < MAX_DIR_BYTES:
                cl.append(c)
                seen.add(c)
                c = self.fat[c] if c < len(self.fat) else 0
        return b"".join(self.r.read(o, l) for o, l in self.runs(cl))

    def read_dir(self, d: Entry, include_deleted: bool) -> list[Entry]:
        data = self._dir_bytes(d)
        res: list[Entry] = []
        i = 0
        n = len(data)
        while i + 32 <= n:
            t = data[i]
            if t == 0x00:
                break
            if t == 0x83 and d.first_cluster == self.root_cluster:
                cnt = data[i + 1]
                self.label = data[i + 2:i + 2 + cnt * 2].decode("utf-16-le", "replace")
            if t in (0x85, 0x05):
                deleted = t == 0x05
                sec = data[i + 1]
                if deleted and not include_deleted:
                    i += 32
                    continue
                if not 2 <= sec <= 18 or i + 32 * (sec + 1) > n:
                    i += 32
                    continue
                attrs = int.from_bytes(data[i + 4:i + 6], "little")
                mtime = _exfat_time(int.from_bytes(data[i + 12:i + 16], "little"))
                s = data[i + 32:i + 64]
                exp = 0x40 if deleted else 0xC0
                if s[0] != exp:
                    i += 32
                    continue
                flags = s[1]
                nlen = s[3]
                first = int.from_bytes(s[20:24], "little")
                size = int.from_bytes(s[24:32], "little")
                name_parts = []
                namet = 0x41 if deleted else 0xC1
                for k in range(2, sec + 1):
                    ne = data[i + 32 * k: i + 32 * (k + 1)]
                    if ne[0] == namet:
                        name_parts.append(ne[2:32])
                name = b"".join(name_parts).decode("utf-16-le", "replace")[:nlen]
                is_dir = bool(attrs & 0x10)
                ok = name and (size == 0 or self.valid_cluster(first))
                if ok:
                    res.append(Entry(name, is_dir, size, first, mtime, deleted,
                                     contiguous=bool(flags & 0x02)))
                i += 32 * (sec + 1)
                continue
            i += 32
        return res

    def file_clusters(self, e: Entry):
        return super().file_clusters(e)

    def tree(self, include_deleted: bool = False) -> Entry:
        root = super().tree(include_deleted)
        # directory "size" for exFAT is its allocation, files keep real size
        return root
