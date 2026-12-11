# SDNator — RAW SD Card Rescue

[![Tests](https://github.com/gpsn0w/SDNator/actions/workflows/tests.yml/badge.svg)](https://github.com/gpsn0w/SDNator/actions/workflows/tests.yml)
![Platforms](https://img.shields.io/badge/Windows%20%7C%20macOS%20%7C%20Linux-terminal-4ade80?style=flat-square)
[![License](https://img.shields.io/badge/License-MIT-blue?style=flat-square)](LICENSE)

```
 ____  ____  _   _       _
/ ___||  _ \| \ | | __ _| |_ ___  _ __
\___ \| | | |  \| |/ _` | __/ _ \| '__|
 ___) | |_| | |\  | (_| | || (_) | |
|____/|____/|_| \_|\__,_|\__\___/|_|
   RAW SD card rescue · Made by gpsn0w & Claude
```

**Your SD card suddenly says "RAW", "You need to format the disk", or won't mount at all?
Don't format it.** SDNator gets your photos, videos and documents back, and in most cases makes
the card readable again.

🇧🇬 [Прочети на български](README.bg.md)

## What it does

| Step | What happens |
|---|---|
| 🛟 **Safety image** | Copies the whole card into an image file first, ddrescue-style: fast pass that skips bad zones, then a careful pass that scrapes them sector by sector. Resumable. |
| 🩺 **Diagnosis** | Finds out *why* the card is RAW: wiped/corrupt partition table, damaged boot sector, lost partition, dead sectors. |
| 📂 **File recovery** | Reads FAT12 / FAT16 / FAT32 / exFAT even when the boot sector is gone, using the backup boot sector, a deep scan for lost volumes, or by **rebuilding FAT32 geometry from the FAT tables alone**. Keeps names, folders and dates. Can bring back deleted files too. |
| 🔍 **Deep scan (carving)** | When no filesystem is left, files are found by their content: JPEG, PNG, GIF, BMP, HEIC/AVIF, camera RAW (CR2, CR3, NEF, ARW, DNG, ORF, PEF, RAF), MP4, MOV, 3GP, AVI, MKV/WebM, MP3, WAV, M4A, PDF, DOCX/XLSX/PPTX, ODT, EPUB, ZIP, 7z… Each file's real length is worked out from its own structure, and photos are named after their EXIF date. |
| 🔧 **Repair** | Restores the boot sector from its backup, rebuilds the partition table, or writes a fresh FAT32 boot sector from the reconstructed geometry. The sectors it overwrites are backed up first, and every write is read back. If the card ignores writes, SDNator tells you the controller has locked it read-only. |

Everything goes into one folder, e.g. `~/Desktop/SDNator_Rescue_2026-12-11_1530/`:

```
SDNator_Rescue_2026-12-11_1530/
├── card.img            full copy of the card (+ card.img.map.json)
├── Files/              recovered files with original names and folders
├── Deleted/            deleted files that could be brought back
├── Carved/             deep-scan finds: Photos/ RAW/ Videos/ Audio/ Documents/ Archives/
└── report.json
```

## Install

One line. No Python, no dependencies: a single small program.

**macOS / Linux**

```bash
curl -fsSL https://raw.githubusercontent.com/gpsn0w/SDNator/main/install.sh | sh
```

**Windows** (PowerShell)

```powershell
irm https://raw.githubusercontent.com/gpsn0w/SDNator/main/install.ps1 | iex
```

On Windows the installer offers to start SDNator as administrator right away.
You can also download the program yourself from [Releases](https://github.com/gpsn0w/SDNator/releases)
(Windows / macOS / Linux, Intel and ARM).

## Use

Reading a card directly needs admin rights.

| OS | Run |
|---|---|
| Windows | Open **Terminal / PowerShell as Administrator** → `sdnator` |
| macOS | `sudo sdnator` |
| Linux | `sudo sdnator` |

Running `sdnator` with no arguments starts the **guided mode**, which walks you through every step.

Commands for power users:

```text
sdnator list                       # removable cards (--all for every disk)
sdnator image /dev/rdisk4 card.img # rescue image, resumable, --fast skips pass 2
sdnator analyze card.img           # diagnosis only, read-only
sdnator recover card.img -o out --deleted --carve
sdnator recover card.img --no-fs --carve --types jpg,Videos
sdnator repair /dev/rdisk4         # asks you to type REPAIR before writing
```

Device names: Windows `\\.\PhysicalDrive2`, macOS `/dev/rdisk4`, Linux `/dev/sdb` or `/dev/mmcblk0`.

## Good to know

- **Image first.** A dying card can fail for good while it's being read. One full read into an image, then working on the copy, is the safest approach. Guided mode offers this automatically.
- **Recovery never writes to the card.** Only `repair` writes, it changes only the damaged metadata, and it asks you to type `REPAIR` first.
- **Read-only cards.** Worn-out cards often lock themselves read-only. Your data can still be read, but no software can make the card writable again. Copy your files off and replace it.
- **macOS:** if access is denied even with sudo, give your terminal *Full Disk Access* in System Settings → Privacy & Security.
- **NTFS** volumes are detected and their boot sector can be restored. Files from NTFS are pulled out with the deep scan.
- **Physical damage** (a cracked card, a card that isn't detected at all) needs a lab, not software.

## Development

Written in Go with no external dependencies.

```bash
go test ./...
go build -o sdnator .
```

The tests build FAT32 card images and damage them in several ways (lost MBR, destroyed boot sector, every boot sector gone). They then check that recovery is byte-exact and that repair makes the image readable again.

## License

MIT — Made by gpsn0w & Claude.
