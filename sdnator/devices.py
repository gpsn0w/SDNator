"""Cross-platform discovery of physical disks / card readers, plus privilege,
unmount and volume-lock helpers needed for raw access."""
from __future__ import annotations

import json
import os
import plistlib
import subprocess
import sys
from dataclasses import dataclass, field

from .blockio import IS_MAC, IS_WIN, human

REMOVABLE_BUSES = {"usb", "sd", "mmc", "secure digital", "sdio", "card reader"}

# MSFT_Disk.BusType enumeration (Get-Disk returns numbers through ConvertTo-Json)
WIN_BUS = {0: "Unknown", 1: "SCSI", 2: "ATAPI", 3: "ATA", 4: "1394", 5: "SSA", 6: "Fibre",
           7: "USB", 8: "RAID", 9: "iSCSI", 10: "SAS", 11: "SATA", 12: "SD", 13: "MMC",
           14: "Virtual", 15: "FileBackedVirtual", 16: "Spaces", 17: "NVMe", 18: "SCM",
           19: "UFS"}


@dataclass
class Device:
    path: str            # what we open for raw access
    name: str            # short id: disk4 / sdb / PhysicalDrive2
    size: int
    model: str = ""
    bus: str = ""
    removable: bool = False
    system: bool = False
    mountpoints: list[str] = field(default_factory=list)

    @property
    def label(self) -> str:
        return f"{self.name}  {human(self.size)}  {self.model}".strip()


def _run(cmd: list[str], timeout: int = 30) -> str:
    return subprocess.run(cmd, capture_output=True, text=True, timeout=timeout,
                          check=True).stdout


# ---------------------------------------------------------------- listing
def _list_linux() -> list[Device]:
    out = _run(["lsblk", "-J", "-b", "-o",
                "NAME,SIZE,MODEL,VENDOR,TRAN,RM,HOTPLUG,TYPE,MOUNTPOINT"])
    devs = []
    for d in json.loads(out).get("blockdevices", []):
        if d.get("type") != "disk":
            continue
        mps: list[str] = []

        def walk(node):
            if node.get("mountpoint"):
                mps.append(node["mountpoint"])
            for c in node.get("children", []) or []:
                walk(c)

        walk(d)
        name = d["name"]
        tran = (d.get("tran") or "").lower()
        rm = str(d.get("rm")).lower() in ("1", "true")
        hot = str(d.get("hotplug")).lower() in ("1", "true")
        removable = rm or hot or tran in REMOVABLE_BUSES or name.startswith("mmcblk")
        system = any(m in ("/", "/boot", "/boot/efi", "/home", "/usr", "[SWAP]") for m in mps)
        model = " ".join(x.strip() for x in (d.get("vendor") or "", d.get("model") or "") if x).strip()
        devs.append(Device(path=f"/dev/{name}", name=name, size=int(d.get("size") or 0),
                           model=model, bus=tran or ("mmc" if name.startswith("mmcblk") else ""),
                           removable=removable, system=system, mountpoints=mps))
    return devs


def _list_mac() -> list[Device]:
    lst = plistlib.loads(subprocess.run(["diskutil", "list", "-plist", "physical"],
                                        capture_output=True, check=True).stdout)
    mounts: dict[str, list[str]] = {}
    for d in lst.get("AllDisksAndPartitions", []):
        mps = []
        if d.get("MountPoint"):
            mps.append(d["MountPoint"])
        for p in d.get("Partitions", []):
            if p.get("MountPoint"):
                mps.append(p["MountPoint"])
        mounts[d.get("DeviceIdentifier", "")] = mps
    devs = []
    for disk in lst.get("WholeDisks", []):
        try:
            info = plistlib.loads(subprocess.run(["diskutil", "info", "-plist", disk],
                                                 capture_output=True, check=True).stdout)
        except subprocess.CalledProcessError:
            continue
        bus = info.get("BusProtocol", "") or ""
        removable = bool(info.get("RemovableMedia") or info.get("Removable")
                         or info.get("Ejectable") or not info.get("Internal", True)
                         or bus.lower() in REMOVABLE_BUSES)
        system = bool(info.get("Internal")) and not removable
        devs.append(Device(path=f"/dev/r{disk}", name=disk,
                           size=int(info.get("TotalSize") or info.get("Size") or 0),
                           model=(info.get("MediaName") or info.get("IORegistryEntryName") or "").strip(),
                           bus=bus, removable=removable, system=system,
                           mountpoints=mounts.get(disk, [])))
    return devs


def _list_windows() -> list[Device]:
    ps = ("Get-Disk | Select-Object Number,FriendlyName,Size,BusType,IsBoot,IsSystem,"
          "OperationalStatus | ConvertTo-Json -Compress")
    out = _run(["powershell", "-NoProfile", "-NonInteractive", "-Command", ps], timeout=60)
    data = json.loads(out) if out.strip() else []
    if isinstance(data, dict):
        data = [data]
    letters: dict[int, list[str]] = {}
    try:
        lp = ("Get-Partition | Where-Object DriveLetter | Select-Object DiskNumber,DriveLetter"
              " | ConvertTo-Json -Compress")
        o2 = _run(["powershell", "-NoProfile", "-NonInteractive", "-Command", lp], timeout=60)
        parts = json.loads(o2) if o2.strip() else []
        if isinstance(parts, dict):
            parts = [parts]
        for p in parts:
            dl = p.get("DriveLetter")
            if isinstance(dl, int):
                dl = chr(dl)
            letters.setdefault(int(p["DiskNumber"]), []).append(f"{dl}:")
    except Exception:
        pass
    devs = []
    for d in data:
        num = int(d["Number"])
        bus = d.get("BusType")
        bus = WIN_BUS.get(bus, str(bus)) if isinstance(bus, int) else str(bus or "")
        removable = bus.lower() in REMOVABLE_BUSES
        system = bool(d.get("IsBoot") or d.get("IsSystem"))
        devs.append(Device(path=f"\\\\.\\PhysicalDrive{num}", name=f"PhysicalDrive{num}",
                           size=int(d.get("Size") or 0), model=(d.get("FriendlyName") or "").strip(),
                           bus=bus, removable=removable and not system, system=system,
                           mountpoints=letters.get(num, [])))
    return devs


def list_devices(show_all: bool = False) -> list[Device]:
    if IS_WIN:
        devs = _list_windows()
    elif IS_MAC:
        devs = _list_mac()
    else:
        devs = _list_linux()
    if not show_all:
        devs = [d for d in devs if d.removable and not d.system]
    return devs


def find_device(path: str) -> Device | None:
    norm = path.lower().replace("/dev/r", "/dev/")
    for d in list_devices(show_all=True):
        if d.path.lower().replace("/dev/r", "/dev/") == norm or d.name.lower() == norm:
            return d
    return None


# ---------------------------------------------------------------- privileges
def is_admin() -> bool:
    if IS_WIN:
        try:
            import ctypes
            return bool(ctypes.windll.shell32.IsUserAnAdmin())
        except Exception:
            return False
    return os.geteuid() == 0


def elevation_hint() -> str:
    if IS_WIN:
        return "Right-click your terminal → 'Run as administrator', then run sdnator again."
    return "Run it again with sudo:  sudo sdnator"


def give_back_ownership(path: str) -> None:
    """When run through sudo, hand recovered files back to the real user."""
    if IS_WIN:
        return
    uid, gid = os.environ.get("SUDO_UID"), os.environ.get("SUDO_GID")
    if not uid or os.geteuid() != 0:
        return
    uid, gid = int(uid), int(gid or uid)
    for root, dirs, files in os.walk(path):
        for n in dirs + files:
            try:
                os.lchown(os.path.join(root, n), uid, gid)
            except OSError:
                pass
    try:
        os.lchown(path, uid, gid)
    except OSError:
        pass


# ---------------------------------------------------------------- write access
class WriteSession:
    """Prepares a device for raw writes (unmount / lock volumes) and opens it."""

    def __init__(self, dev_path: str):
        self.dev_path = dev_path
        self._locks: list = []
        self.f = None

    def __enter__(self):
        from .blockio import is_device_path
        if not is_device_path(self.dev_path):
            self.f = open(self.dev_path, "r+b", buffering=0)
            return self
        if IS_WIN:
            self._win_lock_volumes()
        elif IS_MAC:
            disk = self.dev_path.replace("/dev/r", "/dev/")
            subprocess.run(["diskutil", "unmountDisk", "force", disk], capture_output=True)
        else:
            out = subprocess.run(["lsblk", "-ln", "-o", "MOUNTPOINT", self.dev_path],
                                 capture_output=True, text=True).stdout
            for mp in [m for m in out.splitlines() if m.strip()]:
                subprocess.run(["umount", mp], capture_output=True)
        self.f = open(self.dev_path, "r+b", buffering=0)
        return self

    def write(self, offset: int, data: bytes) -> None:
        assert offset % 512 == 0 and len(data) % 512 == 0
        self.f.seek(offset)
        self.f.write(data)
        try:
            os.fsync(self.f.fileno())
        except OSError:
            pass

    def __exit__(self, *exc):
        if self.f:
            self.f.close()
        from .blockio import is_device_path
        if not is_device_path(self.dev_path):
            return
        if IS_WIN:
            self._win_unlock()
            num = "".join(ch for ch in self.dev_path if ch.isdigit())
            subprocess.run(["powershell", "-NoProfile", "-Command",
                            f"Update-Disk -Number {num}"], capture_output=True)
        elif not IS_MAC:
            subprocess.run(["blockdev", "--rereadpt", self.dev_path], capture_output=True)
            subprocess.run(["partprobe", self.dev_path], capture_output=True)

    # Windows refuses writes into sectors owned by a mounted volume, even a RAW
    # one, until the volume is locked and dismounted.
    def _win_lock_volumes(self) -> None:
        import ctypes
        from ctypes import wintypes

        num = "".join(ch for ch in self.dev_path if ch.isdigit())
        try:
            out = _run(["powershell", "-NoProfile", "-Command",
                        f"(Get-Partition -DiskNumber {num} | Where-Object DriveLetter).DriveLetter"])
        except Exception:
            out = ""
        k32 = ctypes.WinDLL("kernel32", use_last_error=True)
        k32.CreateFileW.restype = wintypes.HANDLE
        k32.CreateFileW.argtypes = [wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD,
                                    wintypes.LPVOID, wintypes.DWORD, wintypes.DWORD,
                                    wintypes.HANDLE]
        k32.CloseHandle.argtypes = [wintypes.HANDLE]
        k32.DeviceIoControl.argtypes = [wintypes.HANDLE, wintypes.DWORD, wintypes.LPVOID,
                                        wintypes.DWORD, wintypes.LPVOID, wintypes.DWORD,
                                        ctypes.POINTER(wintypes.DWORD), wintypes.LPVOID]
        GENERIC_RW = 0x80000000 | 0x40000000
        SHARE_RW = 0x1 | 0x2
        OPEN_EXISTING = 3
        FSCTL_LOCK_VOLUME, FSCTL_DISMOUNT_VOLUME = 0x90018, 0x90020
        INVALID = wintypes.HANDLE(-1).value
        for letter in [l.strip() for l in out.splitlines() if l.strip()]:
            h = k32.CreateFileW(f"\\\\.\\{letter}:", GENERIC_RW, SHARE_RW, None,
                                OPEN_EXISTING, 0, None)
            if not h or h == INVALID:
                continue
            ret = wintypes.DWORD(0)
            k32.DeviceIoControl(h, FSCTL_LOCK_VOLUME, None, 0, None, 0, ctypes.byref(ret), None)
            k32.DeviceIoControl(h, FSCTL_DISMOUNT_VOLUME, None, 0, None, 0, ctypes.byref(ret), None)
            self._locks.append((k32, h))

    def _win_unlock(self) -> None:
        for k32, h in self._locks:
            k32.CloseHandle(h)
        self._locks.clear()
