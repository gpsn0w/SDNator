"""SDNator command-line interface (minimal first version)."""
from __future__ import annotations

import argparse
import os
import sys
import time

from rich.console import Console
from rich.progress import BarColumn, Progress, TextColumn, TimeRemainingColumn, TransferSpeedColumn
from rich.table import Table

from . import __version__
from .analyze import analyze, open_volume
from .blockio import BlockReader, human
from .carver import carve
from .devices import elevation_hint, give_back_ownership, is_admin, list_devices

con = Console()
BANNER = r"""[bold cyan]
 ____  ____  _   _       _
/ ___||  _ \| \ | | __ _| |_ ___  _ __
\___ \| | | |  \| |/ _` | __/ _ \| '__|
 ___) | |_| | |\  | (_| | || (_) | |
|____/|____/|_| \_|\__,_|\__\___/|_|[/]
   [dim]RAW SD card rescue · v{v} · Made by gpsn0w & Claude[/]
"""


def _bar() -> Progress:
    return Progress(TextColumn("{task.description}"), BarColumn(), TextColumn("{task.percentage:>5.1f}%"),
                    TransferSpeedColumn(), TimeRemainingColumn(), console=con)


def cmd_list(a) -> None:
    t = Table(title="Removable devices" if not a.all else "All devices")
    for c in ("Device", "Size", "Model", "Bus", "Mounted"):
        t.add_column(c)
    for d in list_devices(a.all):
        t.add_row(d.path, human(d.size), d.model, d.bus, ", ".join(d.mountpoints))
    con.print(t)


def cmd_analyze(a) -> None:
    with BlockReader(a.source) as r:
        res = analyze(r)
    con.print(f"[bold]{a.source}[/] · {human(res.size)} · layout: {res.layout} · sector 0: {res.sector0}")
    color = {"ok": "green", "warn": "yellow", "bad": "red", "info": "cyan"}
    for lvl, msg in res.findings:
        con.print(f"  [{color[lvl]}]●[/] {msg}")
    for v in res.volumes:
        con.print(f"  → {v.fstype} at sector {v.start // 512}, {human(v.size)} ({v.source})")


def cmd_image(a) -> None:
    from .imager import Imager
    with BlockReader(a.source) as r, _bar() as p:
        task = p.add_task("Imaging", total=r.size)
        im = Imager(r, a.output, retries=a.retries,
                    progress=lambda s: p.update(task, completed=s["done"], total=s["total"],
                                                description=s["phase"]))
        im.load()
        st = im.run(fast=a.fast)
    bad = sum(l for _, l in st["bad"])
    con.print(f"[green]Image written:[/] {a.output} · unreadable: {human(bad)}")


def cmd_recover(a) -> None:
    out = a.output or os.path.join(os.getcwd(), time.strftime("SDNator_Rescue_%Y-%m-%d_%H%M"))
    os.makedirs(out, exist_ok=True)
    with BlockReader(a.source) as r:
        res = analyze(r)
        if not a.no_fs:
            for i, v in enumerate(res.volumes, 1):
                vol = open_volume(r, v)
                if not vol:
                    continue
                root = vol.tree(include_deleted=a.deleted)
                files, size, _ = vol.count(root)
                base = os.path.join(out, "Files" if len(res.volumes) == 1 else f"Files_{i}_{v.fstype}")
                with _bar() as p:
                    task = p.add_task(f"{v.fstype} files", total=size or 1)
                    st = vol.extract(root, base, os.path.join(out, "Deleted") if a.deleted else None,
                                     progress=lambda n, b, name: p.update(task, completed=b))
                con.print(f"[green]{st.files} files[/] ({human(st.bytes)}), {st.partial} partial, "
                          f"{st.deleted} deleted recovered")
        if a.carve:
            with _bar() as p:
                task = p.add_task("Deep scan", total=r.size)
                cs = carve(r, os.path.join(out, "Carved"), set(a.types.split(",")) if a.types else None,
                           progress=lambda d, t, s: p.update(task, completed=d))
            con.print(f"[green]Carved {cs.found} files[/] ({human(cs.bytes)}): {cs.by_ext}")
    give_back_ownership(out)
    con.print(f"[bold]Output:[/] {out}")


def cmd_repair(a) -> None:
    from .repair import apply, plan
    r = BlockReader(a.device)
    res = analyze(r)
    fixes = plan(r, res)
    if not fixes:
        con.print("Nothing to repair automatically.")
        return
    for f in fixes:
        con.print(f"[yellow]•[/] [bold]{f.title}[/]: {f.detail}")
    if not a.yes and con.input("Type [bold red]REPAIR[/] to write these changes: ").strip() != "REPAIR":
        con.print("Aborted.")
        return
    out = apply(a.device, r, fixes, a.backup_dir)
    if out["verified"]:
        con.print(f"[green]Repaired.[/] Backup of old sectors: {out['backup']}")
    else:
        con.print(f"[red]Write did not stick ({out['error'] or 'read-back mismatch'}).[/] "
                  "The card is probably locked read-only — recover the data and replace it.")


def main(argv=None) -> None:
    ap = argparse.ArgumentParser(prog="sdnator", description="Rescue data from RAW / broken SD cards.")
    ap.add_argument("--version", action="version", version=__version__)
    sub = ap.add_subparsers(dest="cmd")
    s = sub.add_parser("list"); s.add_argument("--all", action="store_true"); s.set_defaults(fn=cmd_list)
    s = sub.add_parser("analyze"); s.add_argument("source"); s.set_defaults(fn=cmd_analyze)
    s = sub.add_parser("image"); s.add_argument("source"); s.add_argument("output")
    s.add_argument("--retries", type=int, default=2); s.add_argument("--fast", action="store_true")
    s.set_defaults(fn=cmd_image)
    s = sub.add_parser("recover"); s.add_argument("source"); s.add_argument("-o", "--output")
    s.add_argument("--deleted", action="store_true"); s.add_argument("--carve", action="store_true")
    s.add_argument("--no-fs", action="store_true"); s.add_argument("--types")
    s.set_defaults(fn=cmd_recover)
    s = sub.add_parser("repair"); s.add_argument("device"); s.add_argument("--yes", action="store_true")
    s.add_argument("--backup-dir", default=".")
    s.set_defaults(fn=cmd_repair)
    a = ap.parse_args(argv)
    con.print(BANNER.format(v=__version__))
    if not a.cmd:
        from .wizard import run
        try:
            run(con)
        except KeyboardInterrupt:
            con.print("\n[yellow]Stopped.[/]")
        return
    if a.cmd in ("list", "image", "repair") and not is_admin():
        con.print(f"[yellow]Raw disk access usually needs admin rights.[/] {elevation_hint()}")
    try:
        a.fn(a)
    except PermissionError:
        con.print(f"[red]Permission denied.[/] {elevation_hint()}")
        sys.exit(1)
    except KeyboardInterrupt:
        con.print("\n[yellow]Interrupted.[/] Imaging can be resumed by running the same command again.")
        sys.exit(130)
