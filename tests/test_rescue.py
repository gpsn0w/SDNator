"""End-to-end tests on synthetic, deliberately damaged card images."""
import hashlib
import os
import struct
import zlib

import pytest

from sdnator.analyze import analyze, open_volume
from sdnator.blockio import BlockReader
from sdnator.bootsect import build_fat32_boot, build_fsinfo, build_mbr
from sdnator.carver import carve
from sdnator.imager import Imager
from sdnator.repair import apply, plan

START = 2048          # partition start (sectors)
RES, SPC, CLUSTERS = 32, 1, 70000
FATSZ = -(-((CLUSTERS + 2) * 4) // 512)
CONTENT = os.urandom(1000)
SUB = os.urandom(5000)


def _dirent(name83: bytes, attr: int, cl: int, size: int) -> bytes:
    e = bytearray(32)
    e[:11] = name83
    e[11] = attr
    struct.pack_into("<H", e, 20, cl >> 16)
    struct.pack_into("<H", e, 26, cl & 0xFFFF)
    struct.pack_into("<I", e, 28, size)
    struct.pack_into("<HH", e, 22, 0x6000, 0x5A21)
    return bytes(e)


def make_card(path: str) -> None:
    total = RES + 2 * FATSZ + CLUSTERS * SPC
    size = (START + total) * 512
    data_lba = START + RES + 2 * FATSZ
    off = lambda c: (data_lba + (c - 2) * SPC) * 512
    fat = [0x0FFFFFF8, 0x0FFFFFFF, 0x0FFFFFFF,       # 0,1, root(2)
           4, 0x0FFFFFFF,                              # hello.txt 3-4
           0x0FFFFFFF,                                 # DCIM dir 5
           7, 8, 9, 10, 11, 12, 13, 14, 15, 0x0FFFFFFF]  # sub file 6..15
    fatb = struct.pack(f"<{len(fat)}I", *fat)
    with open(path, "wb") as f:
        f.truncate(size)
        f.seek(0)
        f.write(build_mbr(b"", [(0x0C, START, total)]))
        boot = build_fat32_boot(total, START, RES, FATSZ, SPC, 2, 2, "TESTCARD")
        for at in (0, 6):
            f.seek((START + at) * 512)
            f.write(boot + build_fsinfo())
        for i in range(2):
            f.seek((START + RES + i * FATSZ) * 512)
            f.write(fatb)
        f.seek(off(2))
        f.write(_dirent(b"HELLO   TXT", 0x20, 3, len(CONTENT)) + _dirent(b"DCIM       ", 0x10, 5, 0)
                + _dirent(b"\xe5ONE    BIN", 0x20, 20, 600))
        f.seek(off(3))
        f.write(CONTENT)
        f.seek(off(5))
        f.write(_dirent(b".          ", 0x10, 5, 0) + _dirent(b"..         ", 0x10, 0, 0)
                + _dirent(b"IMG_0001JPG", 0x20, 6, len(SUB)))
        f.seek(off(6))
        f.write(SUB)
        f.seek(off(20))
        f.write(b"D" * 600)


def damage(path: str, start_sector: int, count: int) -> None:
    with open(path, "r+b") as f:
        f.seek(start_sector * 512)
        f.write(b"\xab" * 512 * count)


def recover(path: str, out: str, deleted=False):
    with BlockReader(path) as r:
        a = analyze(r)
        assert a.volumes, a.findings
        vol = open_volume(r, a.volumes[0])
        root = vol.tree(include_deleted=deleted)
        st = vol.extract(root, os.path.join(out, "Files"), os.path.join(out, "Deleted") if deleted else None)
    return a, st


def check_files(out: str) -> None:
    assert open(os.path.join(out, "Files", "HELLO.TXT"), "rb").read() == CONTENT
    assert open(os.path.join(out, "Files", "DCIM", "IMG_0001.JPG"), "rb").read() == SUB


@pytest.fixture
def card(tmp_path):
    p = str(tmp_path / "card.img")
    make_card(p)
    return p


def test_intact(card, tmp_path):
    a, st = recover(card, str(tmp_path / "o"), deleted=True)
    assert a.layout == "MBR"
    check_files(str(tmp_path / "o"))
    assert os.path.exists(tmp_path / "o" / "Deleted" / "_ONE.BIN")


@pytest.mark.parametrize("sectors,source", [
    ((0, 1), "deep scan (boot sector)"),                  # partition table destroyed
    ((0, 1), None),
    ((START, 1), "partition 1"),                          # primary boot sector destroyed
])
def test_damaged(card, tmp_path, sectors, source):
    damage(card, *sectors)
    a, st = recover(card, str(tmp_path / "o"))
    if source:
        assert a.volumes[0].source == source
    check_files(str(tmp_path / "o"))


def test_mbr_and_both_boot_sectors_gone(card, tmp_path):
    damage(card, 0, 1)
    damage(card, START, 12)
    a, _ = recover(card, str(tmp_path / "o"))
    assert a.volumes[0].geometry is not None
    check_files(str(tmp_path / "o"))


def test_repair_makes_card_readable(card, tmp_path):
    damage(card, 0, 1)
    damage(card, START, 1)
    r = BlockReader(card)
    fixes = plan(r, analyze(r))
    assert fixes
    res = apply(card, r, fixes, str(tmp_path / "bk"))
    assert res["verified"]
    with BlockReader(card) as r2:
        a = analyze(r2)
    assert a.layout == "MBR" and a.volumes[0].primary_ok


def _png() -> bytes:
    ch = lambda t, d: struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d))
    raw = b"".join(b"\0" + os.urandom(30) for _ in range(10))
    return (b"\x89PNG\r\n\x1a\n" + ch(b"IHDR", struct.pack(">IIBBBBB", 10, 10, 8, 2, 0, 0, 0))
            + ch(b"IDAT", zlib.compress(raw)) + ch(b"IEND", b""))


def test_carving(tmp_path):
    png = _png()
    jpg = b"\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00" \
          b"\xff\xda\x00\x08\x01\x01\x00\x00?\x00" + b"\x12\x34" * 3000 + b"\xff\xd9"
    img = os.urandom(512 * 7) + png + bytes(-len(png) % 512) + os.urandom(512 * 3) + jpg
    img += bytes(-len(img) % 512) + os.urandom(2048)
    p = tmp_path / "raw.img"
    p.write_bytes(img)
    with BlockReader(str(p)) as r:
        st = carve(r, str(tmp_path / "c"))
    found = {}
    for root, _, files in os.walk(tmp_path / "c"):
        for n in files:
            found[n.split(".")[-1]] = open(os.path.join(root, n), "rb").read()
    assert found["png"] == png and found["jpg"] == jpg and st.found == 2


def test_imager(card, tmp_path):
    out = str(tmp_path / "copy.img")
    with BlockReader(card) as r:
        st = Imager(r, out).run()
    assert st["phase"] == "done" and not st["bad"]
    h = lambda p: hashlib.sha256(open(p, "rb").read()).hexdigest()
    assert h(card) == h(out)
