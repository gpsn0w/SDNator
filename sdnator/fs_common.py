"""Shared helpers for filesystem extractors."""
from __future__ import annotations

import os
import re
from dataclasses import dataclass, field
from datetime import datetime

_BAD = re.compile(r'[<>:"/\\|?*\x00-\x1f]')
_RESERVED = {"CON", "PRN", "AUX", "NUL", *(f"COM{i}" for i in range(1, 10)),
             *(f"LPT{i}" for i in range(1, 10))}


def safe_name(name: str) -> str:
    """A filename that is valid on Windows, macOS and Linux."""
    name = _BAD.sub("_", name).strip().rstrip(". ")
    if not name or name in (".", ".."):
        name = "_"
    if name.split(".")[0].upper() in _RESERVED:
        name = "_" + name
    return name[:240]


def unique_path(path: str) -> str:
    if not os.path.exists(path):
        return path
    base, ext = os.path.splitext(path)
    i = 1
    while os.path.exists(f"{base} ({i}){ext}"):
        i += 1
    return f"{base} ({i}){ext}"


def dos_datetime(date: int, time: int) -> float | None:
    try:
        y = 1980 + (date >> 9)
        mo = (date >> 5) & 0xF
        d = date & 0x1F
        h = time >> 11
        mi = (time >> 5) & 0x3F
        s = (time & 0x1F) * 2
        return datetime(y, mo, d, h, mi, min(s, 59)).timestamp()
    except (ValueError, OverflowError, OSError):
        return None


@dataclass
class Entry:
    name: str
    is_dir: bool
    size: int
    first_cluster: int
    mtime: float | None = None
    deleted: bool = False
    contiguous: bool = False          # exFAT NoFatChain
    children: list["Entry"] = field(default_factory=list)


@dataclass
class ExtractStats:
    files: int = 0
    dirs: int = 0
    bytes: int = 0
    deleted: int = 0
    partial: int = 0
    failed: int = 0
    problems: list[str] = field(default_factory=list)

    def note(self, msg: str) -> None:
        if len(self.problems) < 500:
            self.problems.append(msg)
