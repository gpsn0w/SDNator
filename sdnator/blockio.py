"""Low-level, sector-aligned, read-only access to raw devices and image files.

Raw devices on Windows (\\\\.\\PhysicalDriveN) and macOS (/dev/rdiskN) only accept
reads that start on a sector boundary and whose length is a whole number of
sectors. Everything in SDNator goes through :class:`BlockReader`, which hides that
and also survives unreadable sectors (they come back as zeros and are recorded).
"""
from __future__ import annotations

import os
import struct
import sys

SECTOR = 512
IS_WIN = sys.platform.startswith("win")
IS_MAC = sys.platform == "darwin"


def is_device_path(path: str) -> bool:
    p = path.replace("/", "\\") if IS_WIN else path
    if IS_WIN:
        return p.lower().startswith("\\\\.\\")
    return path.startswith("/dev/")


def _win_disk_length(fobj) -> int:
    import ctypes
    import msvcrt
    from ctypes import wintypes

    IOCTL_DISK_GET_LENGTH_INFO = 0x7405C
    handle = msvcrt.get_osfhandle(fobj.fileno())
    length = ctypes.c_longlong(0)
    returned = wintypes.DWORD(0)
    k32 = ctypes.WinDLL("kernel32", use_last_error=True)
    k32.DeviceIoControl.argtypes = [
        wintypes.HANDLE, wintypes.DWORD, wintypes.LPVOID, wintypes.DWORD,
        wintypes.LPVOID, wintypes.DWORD, ctypes.POINTER(wintypes.DWORD), wintypes.LPVOID,
    ]
    ok = k32.DeviceIoControl(handle, IOCTL_DISK_GET_LENGTH_INFO, None, 0,
                             ctypes.byref(length), ctypes.sizeof(length),
                             ctypes.byref(returned), None)
    if not ok:
        raise OSError(ctypes.get_last_error(), "IOCTL_DISK_GET_LENGTH_INFO failed")
    return length.value


def _posix_device_size(fd: int) -> int:
    import fcntl

    if IS_MAC:
        DKIOCGETBLOCKSIZE = 0x40046418
        DKIOCGETBLOCKCOUNT = 0x40086419
        bs = struct.unpack("I", fcntl.ioctl(fd, DKIOCGETBLOCKSIZE, b"\0" * 4))[0]
        bc = struct.unpack("Q", fcntl.ioctl(fd, DKIOCGETBLOCKCOUNT, b"\0" * 8))[0]
        return bs * bc
    try:
        BLKGETSIZE64 = 0x80081272
        return struct.unpack("Q", fcntl.ioctl(fd, BLKGETSIZE64, b"\0" * 8))[0]
    except OSError:
        return os.lseek(fd, 0, os.SEEK_END)


def media_size(fobj, path: str) -> int:
    if not is_device_path(path):
        return os.path.getsize(path)
    if IS_WIN:
        return _win_disk_length(fobj)
    return _posix_device_size(fobj.fileno())


class BlockReader:
    """Read-only access to a device or image that never raises on bad sectors.

    ``read()`` zero-fills sectors that cannot be read and remembers them in
    ``bad_ranges``; ``read_raw()`` raises ``OSError`` instead (used by the imager).
    """

    def __init__(self, path: str, size: int | None = None):
        self.path = path
        self.is_device = is_device_path(path)
        self._f = open(path, "rb", buffering=0)
        self.size = size if size else media_size(self._f, path)
        self.bad_ranges: list[tuple[int, int]] = []
        self.bad_bytes = 0

    # -- context manager -------------------------------------------------
    def close(self) -> None:
        try:
            self._f.close()
        except OSError:
            pass

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()

    # -- reading ---------------------------------------------------------
    def read_raw(self, offset: int, length: int) -> bytes:
        """Aligned read; raises OSError on I/O errors. Short at end of media."""
        if length <= 0 or offset >= self.size:
            return b""
        length = min(length, self.size - offset)
        start = offset - (offset % SECTOR)
        end = offset + length
        end_al = min(-(-end // SECTOR) * SECTOR, -(-self.size // SECTOR) * SECTOR)
        self._f.seek(start)
        want = end_al - start
        chunks = []
        got = 0
        while got < want:
            b = self._f.read(want - got)
            if not b:
                break
            chunks.append(b)
            got += len(b)
        data = b"".join(chunks)
        return data[offset - start: offset - start + length]

    def _mark_bad(self, off: int, ln: int) -> None:
        self.bad_bytes += ln
        if self.bad_ranges and self.bad_ranges[-1][0] + self.bad_ranges[-1][1] == off:
            o, l = self.bad_ranges[-1]
            self.bad_ranges[-1] = (o, l + ln)
        elif len(self.bad_ranges) < 100000:
            self.bad_ranges.append((off, ln))

    def read(self, offset: int, length: int) -> bytes:
        """Safe read: unreadable sectors are returned as zeros."""
        if length <= 0 or offset >= self.size:
            return b""
        length = min(length, self.size - offset)
        try:
            data = self.read_raw(offset, length)
            if len(data) == length:
                return data
        except OSError:
            pass
        # Slow path: sector by sector.
        out = bytearray()
        start = offset - (offset % SECTOR)
        pos = start
        end = offset + length
        while pos < end:
            n = min(SECTOR, self.size - pos)
            try:
                b = self.read_raw(pos, n)
                if len(b) < n:
                    raise OSError("short read")
            except OSError:
                b = b"\0" * n
                self._mark_bad(pos, n)
            out += b
            pos += n
        return bytes(out[offset - start: offset - start + length])

    def sector(self, lba: int, count: int = 1) -> bytes:
        return self.read(lba * SECTOR, count * SECTOR)


def human(n: float) -> str:
    for unit in ("B", "KB", "MB", "GB", "TB"):
        if abs(n) < 1024 or unit == "TB":
            return f"{n:.0f} {unit}" if unit == "B" else f"{n:.1f} {unit}"
        n /= 1024
    return f"{n:.1f} TB"
