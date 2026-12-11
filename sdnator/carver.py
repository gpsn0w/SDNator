"""Signature-based file carving ("deep scan").

Works without any filesystem: every sector start is checked for a known file
header, then the file's real length is worked out by parsing its own structure
(JPEG markers, PNG chunks, MP4 boxes, TIFF/RAW IFDs, ZIP central directory …),
so files come out whole instead of as fixed-size blobs.
"""
from __future__ import annotations

import os
import re
import struct
from dataclasses import dataclass, field
from datetime import datetime
from typing import Callable

from .blockio import SECTOR, BlockReader


class Buf:
    """Windowed random-access over the reader for structure parsing."""

    def __init__(self, r: BlockReader, base: int, window: int = 1 << 20):
        self.r, self.base, self.window = r, base, window
        self.ws, self.wd = -1, b""

    def get(self, off: int, n: int) -> bytes:
        """``n`` bytes at relative ``off`` (shorter at end of media)."""
        if self.ws <= off and off + n <= self.ws + len(self.wd):
            return self.wd[off - self.ws: off - self.ws + n]
        if n > self.window:
            return self.r.read(self.base + off, n)
        start = off - off % SECTOR
        self.ws = start
        self.wd = self.r.read(self.base + start, self.window)
        return self.wd[off - start: off - start + n]

    @property
    def avail(self) -> int:
        return self.r.size - self.base


MB = 1 << 20
_JPEG_MARK = re.compile(rb"\xff[^\x00\xd0-\xd7\xff]")


# ---------------------------------------------------------------- JPEG
def _exif_date(tiff: bytes) -> str | None:
    try:
        bo = "<" if tiff[:2] == b"II" else ">"
        ifd = struct.unpack_from(bo + "I", tiff, 4)[0]

        def tags(o):
            n = struct.unpack_from(bo + "H", tiff, o)[0]
            for i in range(min(n, 300)):
                yield struct.unpack_from(bo + "HHII", tiff, o + 2 + 12 * i)

        best = None
        exif_ifd = None
        for t, typ, cnt, val in tags(ifd):
            if t == 0x8769:
                exif_ifd = val
            elif t == 0x0132 and cnt >= 19:
                best = tiff[val:val + 19]
        if exif_ifd:
            for t, typ, cnt, val in tags(exif_ifd):
                if t == 0x9003 and cnt >= 19:
                    best = tiff[val:val + 19]
        if best:
            d = datetime.strptime(best.decode("ascii"), "%Y:%m:%d %H:%M:%S")
            return d.strftime("%Y%m%d_%H%M%S")
    except Exception:
        return None
    return None


def carve_jpeg(b: Buf) -> tuple[int, str, str | None] | None:
    head = b.get(0, 4)
    if head[3] not in (0xE0, 0xE1, 0xE2, 0xE8, 0xED, 0xEE, 0xDB, 0xFE, 0xC0, 0xC4):
        return None
    pos = 2
    date = None
    limit = min(b.avail, 80 * MB)
    seen_sos = False
    while pos < limit:
        m = b.get(pos, 4)
        if len(m) < 2 or m[0] != 0xFF:
            return None
        mk = m[1]
        if mk == 0xD9:
            return (pos + 2, "jpg", date) if seen_sos else None
        if mk == 0xFF:
            pos += 1
            continue
        if 0xD0 <= mk <= 0xD7 or mk == 0x01:
            pos += 2
            continue
        if mk == 0xD8 or len(m) < 4:
            return None
        ln = (m[2] << 8) | m[3]
        if ln < 2:
            return None
        if mk == 0xE1 and date is None:
            seg = b.get(pos + 4, min(ln - 2, 65536))
            if seg[:6] == b"Exif\0\0":
                date = _exif_date(seg[6:])
        pos += 2 + ln
        if mk == 0xDA:
            seen_sos = True
            # entropy-coded data: find next real marker
            while pos < limit:
                chunk = b.get(pos, 256 * 1024)
                if len(chunk) < 2:
                    return None
                mm = _JPEG_MARK.search(chunk)
                if mm:
                    pos += mm.start()
                    break
                pos += len(chunk) - 1
    return None


# ---------------------------------------------------------------- PNG / GIF / BMP
def carve_png(b: Buf):
    pos = 8
    first = True
    while pos < min(b.avail, 512 * MB):
        h = b.get(pos, 8)
        if len(h) < 8:
            return None
        ln = struct.unpack(">I", h[:4])[0]
        typ = h[4:8]
        if not typ.isalpha() or ln > 256 * MB or (first and typ != b"IHDR"):
            return None
        first = False
        pos += 12 + ln
        if typ == b"IEND":
            return pos, "png", None
    return None


def carve_gif(b: Buf):
    h = b.get(0, 13)
    flags = h[10]
    pos = 13 + ((3 << ((flags & 7) + 1)) if flags & 0x80 else 0)
    limit = min(b.avail, 64 * MB)

    def skip_blocks(p):
        while p < limit:
            n = b.get(p, 1)
            if not n:
                return None
            if n[0] == 0:
                return p + 1
            p += 1 + n[0]
        return None

    frames = 0
    while pos < limit:
        t = b.get(pos, 1)
        if not t:
            return None
        if t[0] == 0x3B:
            return (pos + 1, "gif", None) if frames else None
        if t[0] == 0x21:
            pos = skip_blocks(pos + 2)
        elif t[0] == 0x2C:
            d = b.get(pos, 10)
            lf = d[9]
            pos += 10 + ((3 << ((lf & 7) + 1)) if lf & 0x80 else 0) + 1
            pos = skip_blocks(pos)
            frames += 1
        else:
            return None
        if pos is None:
            return None
    return None


def carve_bmp(b: Buf):
    h = b.get(0, 30)
    size, res, dataoff, dib = struct.unpack_from("<IIII", h, 2)
    if res != 0 or not 26 <= dataoff <= 2048 or dib not in (12, 40, 52, 56, 108, 124):
        return None
    if not 64 <= size <= 512 * MB or size > b.avail:
        return None
    w, hgt = struct.unpack_from("<ii", h, 18) if dib != 12 else (1, 1)
    if not (0 < w < 65536 and 0 < abs(hgt) < 65536):
        return None
    return size, "bmp", None


# ---------------------------------------------------------------- PDF / ZIP / 7z
def carve_pdf(b: Buf):
    pos = 0
    last = None
    limit = min(b.avail, 1024 * MB)
    while pos < limit:
        chunk = b.get(pos, MB + 8)
        if not chunk:
            break
        i = chunk.rfind(b"%%EOF", 0, MB + 5)
        if i >= 0:
            last = pos + i + 5
        elif last is not None and pos - last > 2 * MB:
            break
        if pos and chunk[:5] == b"%PDF-":
            break
        pos += MB
    if last is None:
        return None
    tail = b.get(last, 2)
    if tail[:2] == b"\r\n":
        last += 2
    elif tail[:1] in (b"\n", b"\r"):
        last += 1
    return last, "pdf", None


def carve_zip(b: Buf):
    pos = 0
    limit = min(b.avail, 4096 * MB)
    while pos < limit:
        chunk = b.get(pos, MB + 22)
        if len(chunk) < 22:
            return None
        i = chunk.find(b"PK\x05\x06")
        while i != -1 and i < MB:
            e = chunk[i:i + 22]
            if len(e) < 22:
                e = b.get(pos + i, 22)
            cd_size, cd_off, clen = struct.unpack_from("<IIH", e, 12)
            here = pos + i
            if (cd_off + cd_size == here) or (cd_off == 0xFFFFFFFF):
                end = here + 22 + clen
                return end, _zip_ext(b, cd_off, cd_size, end), None
            i = chunk.find(b"PK\x05\x06", i + 1)
        pos += MB
    return None


def _zip_ext(b: Buf, cd_off: int, cd_size: int, end: int) -> str:
    first = b.get(30, 64)
    if first.startswith(b"mimetype"):
        mt = b.get(38, 80)
        if b"opendocument.text" in mt:
            return "odt"
        if b"opendocument.spreadsheet" in mt:
            return "ods"
        if b"opendocument.presentation" in mt:
            return "odp"
        if b"epub" in mt:
            return "epub"
    if cd_off != 0xFFFFFFFF and cd_size < 16 * MB:
        cd = b.get(cd_off, cd_size)
        if b"word/" in cd:
            return "docx"
        if b"xl/" in cd:
            return "xlsx"
        if b"ppt/" in cd:
            return "pptx"
        if b"AndroidManifest.xml" in cd:
            return "apk"
        if b"META-INF/MANIFEST.MF" in cd:
            return "jar"
    return "zip"


def carve_7z(b: Buf):
    h = b.get(0, 32)
    off, size = struct.unpack_from("<QQ", h, 12)
    total = 32 + off + size
    if size == 0 or size > 64 * MB or total > b.avail:
        return None
    return total, "7z", None


# ---------------------------------------------------------------- ISO-BMFF (mp4/mov/heic)
_BOX_OK = re.compile(rb"^[A-Za-z0-9 \xa9_\-]{4}$")
_BRANDS = {b"qt  ": "mov", b"heic": "heic", b"heix": "heic", b"hevc": "heic", b"heim": "heic",
           b"heis": "heic", b"mif1": "heic", b"msf1": "heic", b"avif": "avif", b"M4A ": "m4a",
           b"M4B ": "m4b", b"M4V ": "m4v", b"3gp4": "3gp", b"3gp5": "3gp", b"3gp6": "3gp",
           b"3g2a": "3g2", b"crx ": "cr3"}


def carve_isobmff(b: Buf):
    h = b.get(0, 16)
    fsz = struct.unpack(">I", h[:4])[0]
    if not 8 <= fsz <= 512:
        return None
    brand = h[8:12]
    ext = _BRANDS.get(brand, "mp4")
    pos = 0
    payload = False
    while pos < b.avail:
        bh = b.get(pos, 16)
        if len(bh) < 8:
            break
        sz = struct.unpack(">I", bh[:4])[0]
        typ = bh[4:8]
        if not _BOX_OK.match(typ):
            break
        if sz == 1:
            if len(bh) < 16:
                break
            sz = struct.unpack(">Q", bh[8:16])[0]
        elif sz == 0:
            break
        if sz < 8 or pos + sz > b.avail:
            break
        if typ in (b"moov", b"mdat", b"meta", b"moof"):
            payload = True
        pos += sz
    if not payload or pos <= fsz:
        return None
    return pos, ext, None


# ---------------------------------------------------------------- RIFF (avi/wav/webp)
def carve_riff(b: Buf):
    h = b.get(0, 12)
    form = h[8:12]
    ext = {b"AVI ": "avi", b"WAVE": "wav", b"WEBP": "webp", b"RMID": "mid"}.get(form)
    if not ext:
        return None
    size = struct.unpack_from("<I", h, 4)[0] + 8
    if size < 44 or size > b.avail:
        return None
    total = size + (size & 1)
    while ext == "avi":  # OpenDML: further RIFF AVIX chunks follow
        nh = b.get(total, 12)
        if len(nh) == 12 and nh[:4] == b"RIFF" and nh[8:12] == b"AVIX":
            total += struct.unpack_from("<I", nh, 4)[0] + 8
        else:
            break
    return total, ext, None


# ---------------------------------------------------------------- TIFF & camera RAW
_TSIZE = {1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 1, 7: 1, 8: 2, 9: 4, 10: 8, 11: 4, 12: 8, 13: 4}


def carve_tiff(b: Buf):
    h = b.get(0, 16)
    bo = "<" if h[:2] == b"II" else ">"
    first = struct.unpack_from(bo + "I", h, 4)[0]
    if not 8 <= first < 64 * MB:
        return None
    end = 8
    make = b""
    dng = False
    date = None
    todo = [first]
    seen = set()
    ifds = 0

    def arr(typ, cnt, val, raw):
        sz = _TSIZE.get(typ, 1) * cnt
        fmt = {3: "H", 4: "I", 13: "I"}.get(typ)
        if not fmt:
            return []
        data = raw if sz <= 4 else b.get(val, sz)
        if len(data) < sz:
            return []
        return list(struct.unpack_from(bo + fmt * cnt, data))

    while todo and ifds < 64:
        o = todo.pop(0)
        if o in seen or o <= 0 or o >= b.avail:
            continue
        seen.add(o)
        ifds += 1
        nb = b.get(o, 2)
        if len(nb) < 2:
            continue
        n = struct.unpack(bo + "H", nb)[0]
        if n == 0 or n > 1000:
            if ifds == 1:
                return None
            continue
        blk = b.get(o + 2, 12 * n + 4)
        end = max(end, o + 2 + 12 * n + 4)
        offs = {}
        for i in range(n):
            tag, typ, cnt = struct.unpack_from(bo + "HHI", blk, 12 * i)
            raw = blk[12 * i + 8: 12 * i + 12]
            val = struct.unpack(bo + "I", raw)[0]
            sz = _TSIZE.get(typ, 0) * cnt
            if typ not in _TSIZE:
                if ifds == 1:
                    return None
                continue
            if sz > 4:
                if val + sz <= b.avail:
                    end = max(end, val + sz)
            if tag == 0x010F:
                make = (b.get(val, min(cnt, 32)) if sz > 4 else raw[:cnt]).upper()
            elif tag == 0xC612:
                dng = True
            elif tag in (0x0111, 0x0117, 0x0144, 0x0145, 0x0201, 0x0202):
                offs[tag] = arr(typ, min(cnt, 100000), val, raw)
            elif tag in (0x014A, 0x8769):
                todo.extend(arr(typ if typ in (4, 13) else 4, min(cnt, 32), val, raw))
            elif tag == 0x0132 and date is None and cnt >= 19:
                try:
                    d = datetime.strptime(b.get(val, 19).decode("ascii"), "%Y:%m:%d %H:%M:%S")
                    date = d.strftime("%Y%m%d_%H%M%S")
                except Exception:
                    pass
        for a, c in ((0x0111, 0x0117), (0x0144, 0x0145), (0x0201, 0x0202)):
            for so, sc in zip(offs.get(a, []), offs.get(c, [])):
                if so + sc <= b.avail:
                    end = max(end, so + sc)
        nxt = struct.unpack_from(bo + "I", blk, 12 * n)[0] if len(blk) >= 12 * n + 4 else 0
        if nxt:
            todo.append(nxt)
    if end < 1024:
        return None
    if h[:4] == b"IIRO" or h[:4] == b"IIRS" or b"OLYMPUS" in make:
        ext = "orf"
    elif h[8:10] == b"CR":
        ext = "cr2"
    elif dng:
        ext = "dng"
    elif b"NIKON" in make:
        ext = "nef"
    elif b"SONY" in make:
        ext = "arw"
    elif b"PENTAX" in make or b"RICOH" in make:
        ext = "pef"
    else:
        ext = "tif"
    return end, ext, date


def carve_raf(b: Buf):
    h = b.get(0, 108)
    if h[:16] != b"FUJIFILMCCD-RAW ":
        return None
    jo, jl, ho, hl, co, cl = struct.unpack_from(">IIIIII", h, 84)
    end = max(jo + jl, ho + hl, co + cl)
    if end > b.avail or end < 1024:
        return None
    return end, "raf", None


# ---------------------------------------------------------------- MP3
_BR1 = [0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320]
_BR2 = [0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160]
_SR = {3: [44100, 48000, 32000], 2: [22050, 24000, 16000], 0: [11025, 12000, 8000]}


def carve_mp3(b: Buf):
    h = b.get(0, 10)
    if h[3] > 4 or any(x & 0x80 for x in h[6:10]):
        return None
    size = (h[6] << 21) | (h[7] << 14) | (h[8] << 7) | h[9]
    pos = 10 + size + (10 if h[5] & 0x10 else 0)
    frames = 0
    limit = min(b.avail, 256 * MB)
    while pos < limit:
        f = b.get(pos, 4)
        if len(f) < 4:
            break
        if f[:3] == b"TAG":
            pos += 128
            break
        if f[0] != 0xFF or (f[1] & 0xE0) != 0xE0:
            break
        ver = (f[1] >> 3) & 3
        layer = (f[1] >> 1) & 3
        bri = f[2] >> 4
        sri = (f[2] >> 2) & 3
        pad = (f[2] >> 1) & 1
        if ver == 1 or layer != 1 or bri in (0, 15) or sri == 3:
            break
        br = (_BR1 if ver == 3 else _BR2)[bri] * 1000
        sr = _SR[ver][sri]
        ln = (144 if ver == 3 else 72) * br // sr + pad
        if ln < 24:
            break
        pos += ln
        frames += 1
    if frames < 10:
        return None
    return pos, "mp3", None


# ---------------------------------------------------------------- Matroska / WebM
def _vint(b: bytes, o: int, keep_marker: bool = False):
    if o >= len(b) or b[o] == 0:
        return None, 0
    first = b[o]
    ln = 1
    mask = 0x80
    while not first & mask:
        mask >>= 1
        ln += 1
    if o + ln > len(b):
        return None, 0
    v = first if keep_marker else first & (mask - 1)
    for i in range(1, ln):
        v = (v << 8) | b[o + i]
    return v, ln


def carve_ebml(b: Buf):
    h = b.get(0, 64)
    _, idl = _vint(h, 0, True)
    hsz, sl = _vint(h, idl)
    if hsz is None or hsz > 256:
        return None
    hdr = b.get(0, idl + sl + hsz)
    ext = "webm" if b"webm" in hdr else "mkv" if b"matroska" in hdr else None
    if not ext:
        return None
    pos = idl + sl + hsz
    s = b.get(pos, 16)
    sid, l1 = _vint(s, 0, True)
    if sid != 0x18538067:
        return None
    ssz, l2 = _vint(s, l1)
    if ssz is None or ssz == (1 << (7 * l2)) - 1:
        return None
    total = pos + l1 + l2 + ssz
    if total > b.avail:
        return None
    return total, ext, None


# ---------------------------------------------------------------- registry
@dataclass
class Sig:
    magic: bytes
    at: int
    fn: Callable
    kind: str


SIGS = [
    Sig(b"\xff\xd8\xff", 0, carve_jpeg, "jpg"),
    Sig(b"\x89PNG\r\n\x1a\n", 0, carve_png, "png"),
    Sig(b"GIF87a", 0, carve_gif, "gif"),
    Sig(b"GIF89a", 0, carve_gif, "gif"),
    Sig(b"BM", 0, carve_bmp, "bmp"),
    Sig(b"%PDF-", 0, carve_pdf, "pdf"),
    Sig(b"PK\x03\x04", 0, carve_zip, "zip"),
    Sig(b"7z\xbc\xaf\x27\x1c", 0, carve_7z, "7z"),
    Sig(b"ftyp", 4, carve_isobmff, "mp4"),
    Sig(b"RIFF", 0, carve_riff, "riff"),
    Sig(b"II*\x00", 0, carve_tiff, "raw"),
    Sig(b"MM\x00*", 0, carve_tiff, "raw"),
    Sig(b"IIRO", 0, carve_tiff, "raw"),
    Sig(b"IIRS", 0, carve_tiff, "raw"),
    Sig(b"FUJIFILMCCD-RAW ", 0, carve_raf, "raw"),
    Sig(b"ID3", 0, carve_mp3, "mp3"),
    Sig(b"\x1a\x45\xdf\xa3", 0, carve_ebml, "mkv"),
]

CATEGORY = {
    "jpg": "Photos", "png": "Photos", "gif": "Photos", "bmp": "Photos", "heic": "Photos",
    "avif": "Photos", "webp": "Photos", "tif": "Photos",
    "cr2": "RAW", "cr3": "RAW", "nef": "RAW", "arw": "RAW", "dng": "RAW", "orf": "RAW",
    "pef": "RAW", "raf": "RAW",
    "mp4": "Videos", "mov": "Videos", "avi": "Videos", "3gp": "Videos", "3g2": "Videos",
    "m4v": "Videos", "mkv": "Videos", "webm": "Videos",
    "mp3": "Audio", "wav": "Audio", "m4a": "Audio", "m4b": "Audio", "mid": "Audio",
    "pdf": "Documents", "docx": "Documents", "xlsx": "Documents", "pptx": "Documents",
    "odt": "Documents", "ods": "Documents", "odp": "Documents", "epub": "Documents",
    "zip": "Archives", "7z": "Archives", "apk": "Archives", "jar": "Archives",
}

ALL_TYPES = sorted(set(CATEGORY))


@dataclass
class CarveStats:
    found: int = 0
    bytes: int = 0
    by_ext: dict = field(default_factory=dict)


def carve(r: BlockReader, out_dir: str, types: set[str] | None = None,
          start: int = 0, end: int | None = None,
          progress: Callable[[int, int, CarveStats], None] | None = None,
          should_stop: Callable[[], bool] = lambda: False) -> CarveStats:
    st = CarveStats()
    end = min(end or r.size, r.size)
    by2: dict[bytes, list[Sig]] = {}
    for s in SIGS:
        if s.at == 0:
            by2.setdefault(s.magic[:2], []).append(s)
    ftyp = [s for s in SIGS if s.at == 4]
    chunk = 8 * MB
    pos = start - start % SECTOR
    skip_until = 0
    while pos < end:
        if should_stop():
            break
        data = r.read(pos, min(chunk, end - pos))
        if not data:
            break
        for off in range(0, len(data), SECTOR):
            abs_off = pos + off
            if abs_off < skip_until:
                continue
            cands = by2.get(data[off:off + 2])
            if data[off + 4:off + 8] == b"ftyp":
                cands = (cands or []) + ftyp
            if not cands:
                continue
            for s in cands:
                if s.at == 0 and data[off:off + len(s.magic)] != s.magic:
                    if len(data) - off >= len(s.magic):
                        continue
                    if r.read(abs_off, len(s.magic)) != s.magic:
                        continue
                try:
                    res = s.fn(Buf(r, abs_off))
                except (struct.error, IndexError, ValueError, OverflowError):
                    res = None
                if not res:
                    continue
                size, ext, date = res
                if types and ext not in types and CATEGORY.get(ext, "") not in types:
                    break
                _save(r, out_dir, abs_off, size, ext, date, st)
                skip_until = abs_off + size
                break
        pos += len(data)
        if progress:
            progress(min(pos, end) - start, end - start, st)
    return st


def _save(r: BlockReader, out_dir: str, off: int, size: int, ext: str, date: str | None,
          st: CarveStats) -> None:
    cat = CATEGORY.get(ext, "Other")
    d = os.path.join(out_dir, cat, ext.upper())
    os.makedirs(d, exist_ok=True)
    stem = f"{date}_{off // SECTOR:09d}" if date else f"f{off // SECTOR:09d}"
    path = os.path.join(d, f"{stem}.{ext}")
    with open(path, "wb") as f:
        p, left = off, size
        while left > 0:
            n = min(left, 8 * MB)
            f.write(r.read(p, n))
            p += n
            left -= n
    if date:
        try:
            ts = datetime.strptime(date, "%Y%m%d_%H%M%S").timestamp()
            os.utime(path, (ts, ts))
        except (ValueError, OSError, OverflowError):
            pass
    st.found += 1
    st.bytes += size
    st.by_ext[ext] = st.by_ext.get(ext, 0) + 1
