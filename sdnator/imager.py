"""Rescue imaging (ddrescue-style).

Pass 1 copies the card in large chunks and *skips* anything that errors, jumping
further ahead after consecutive failures so a dying card spends as little time
as possible in its bad zone. Pass 2 comes back for the skipped regions and reads
them sector by sector with retries. Unreadable sectors stay zero in the image and
are listed in a JSON map file, which also makes the job resumable.
"""
from __future__ import annotations

import json
import os
import time
from typing import Callable

from .blockio import SECTOR, BlockReader

CHUNK = 1 << 20          # 1 MiB
MAX_SKIP = 64 << 20      # max jump after repeated errors


def _merge(ranges: list[list[int]]) -> list[list[int]]:
    out: list[list[int]] = []
    for o, l in sorted(ranges):
        if out and out[-1][0] + out[-1][1] >= o:
            out[-1][1] = max(out[-1][0] + out[-1][1], o + l) - out[-1][0]
        else:
            out.append([o, l])
    return out


class Imager:
    def __init__(self, reader: BlockReader, image_path: str, retries: int = 2,
                 progress: Callable[[dict], None] | None = None):
        self.r = reader
        self.image_path = image_path
        self.map_path = image_path + ".map.json"
        self.retries = retries
        self.progress = progress or (lambda s: None)
        self.state = {"version": 1, "source": reader.path, "size": reader.size,
                      "phase": 1, "pos": 0, "pending": [], "bad": []}
        self._last_save = 0.0

    # -- persistence -----------------------------------------------------
    def load(self) -> bool:
        if not (os.path.exists(self.map_path) and os.path.exists(self.image_path)):
            return False
        with open(self.map_path) as f:
            st = json.load(f)
        if st.get("size") != self.r.size:
            return False
        self.state = st
        return True

    def save(self, force: bool = False) -> None:
        now = time.monotonic()
        if not force and now - self._last_save < 3:
            return
        self._last_save = now
        tmp = self.map_path + ".tmp"
        with open(tmp, "w") as f:
            json.dump(self.state, f)
        os.replace(tmp, self.map_path)

    @property
    def done(self) -> bool:
        return self.state["phase"] == "done"

    def _report(self, phase_done: int, phase_total: int, label: str) -> None:
        bad = sum(l for _, l in self.state["bad"])
        pend = sum(l for _, l in self.state["pending"])
        self.progress({"done": phase_done, "total": phase_total, "phase": label,
                       "bad": bad, "pending": pend})

    # -- main ------------------------------------------------------------
    def run(self, fast: bool = False) -> dict:
        st = self.state
        size = self.r.size
        mode = "r+b" if os.path.exists(self.image_path) else "w+b"
        with open(self.image_path, mode) as img:
            img.truncate(size)
            try:
                if st["phase"] == 1:
                    self._pass1(img, size)
                    st["phase"] = 2
                    st["pending"] = _merge(st["pending"])
                    self.save(True)
                if st["phase"] == 2:
                    if not fast:
                        self._pass2(img)
                    else:
                        st["bad"] = _merge(st["bad"] + st["pending"])
                        st["pending"] = []
                    st["phase"] = "done"
            finally:
                img.flush()
                self.save(True)
        return st

    def _pass1(self, img, size: int) -> None:
        st = self.state
        pos = st["pos"]
        skip = CHUNK
        while pos < size:
            n = min(CHUNK, size - pos)
            try:
                data = self.r.read_raw(pos, n)
                if len(data) != n:
                    raise OSError("short read")
                img.seek(pos)
                img.write(data)
                pos += n
                skip = CHUNK
            except OSError:
                # Bad zone: leave a hole, come back in pass 2, jump further each time.
                jump = min(skip, size - pos)
                st["pending"].append([pos, jump])
                pos += jump
                skip = min(skip * 2, MAX_SKIP)
            st["pos"] = pos
            self._report(pos, size, "Pass 1/2 · fast copy")
            self.save()

    def _pass2(self, img) -> None:
        st = self.state
        total = sum(l for _, l in st["pending"]) or 1
        done = 0
        while st["pending"]:
            o, l = st["pending"][0]
            # Try 64 KiB blocks first, falling back to single sectors on error.
            blk = 64 * 1024
            pos, end = o, o + l
            while pos < end:
                n = min(blk, end - pos)
                data = None
                for _ in range(1 + self.retries):
                    try:
                        d = self.r.read_raw(pos, n)
                        if len(d) == n:
                            data = d
                            break
                    except OSError:
                        pass
                    if n > SECTOR:
                        break  # don't hammer a big block, split it instead
                if data is not None:
                    img.seek(pos)
                    img.write(data)
                    pos += n
                    done += n
                    blk = 64 * 1024
                elif n > SECTOR:
                    blk = SECTOR
                    continue
                else:
                    st["bad"].append([pos, n])
                    pos += n
                    done += n
                st["pending"][0] = [pos, end - pos]
                self._report(done, total, "Pass 2/2 · scraping bad areas")
                self.save()
            st["pending"].pop(0)
            st["bad"] = _merge(st["bad"])
