"""Guided, step-by-step rescue: `sdnator` with no arguments."""
from __future__ import annotations

import json
import os
import shutil
import time

from rich.panel import Panel
from rich.prompt import Confirm, IntPrompt, Prompt
from rich.table import Table

from .analyze import analyze, open_volume
from .blockio import BlockReader, human
from .carver import carve
from .devices import elevation_hint, give_back_ownership, is_admin, list_devices

COLOR = {"ok": "green", "warn": "yellow", "bad": "red", "info": "cyan"}


def _default_out() -> str:
    home = os.path.expanduser("~")
    if os.environ.get("SUDO_USER") and os.name != "nt":
        import pwd
        try:
            home = pwd.getpwnam(os.environ["SUDO_USER"]).pw_dir
        except KeyError:
            pass
    desk = os.path.join(home, "Desktop")
    base = desk if os.path.isdir(desk) else home
    return os.path.join(base, time.strftime("SDNator_Rescue_%Y-%m-%d_%H%M"))


def _pick_source(con) -> tuple[str, int | None]:
    devs = list_devices()
    t = Table(title="Step 1 · Choose the card", title_justify="left")
    for c in ("#", "Device", "Size", "Model", "Bus"):
        t.add_column(c)
    for i, d in enumerate(devs, 1):
        t.add_row(str(i), d.path, human(d.size), d.model or "-", d.bus or "-")
    t.add_row("0", "[dim]an image file (.img / .dd / .bin)[/]", "", "", "")
    con.print(t)
    if not devs:
        con.print("[yellow]No removable cards found.[/] Insert the card (or run `sdnator list --all`).")
    n = IntPrompt.ask("Number", choices=[str(i) for i in range(len(devs) + 1)],
                      default=1 if devs else 0)
    if n == 0:
        p = Prompt.ask("Path to image file").strip().strip('"').strip("'")
        return os.path.expanduser(p), None
    d = devs[n - 1]
    return d.path, d.size


def run(con) -> None:
    if not is_admin():
        con.print(Panel(f"Reading a card directly needs administrator rights.\n{elevation_hint()}",
                        title="Heads-up", border_style="yellow"))
    src, size = _pick_source(con)
    is_dev = size is not None
    out = Prompt.ask("Step 2 · Where should the rescued files go?", default=_default_out())
    os.makedirs(out, exist_ok=True)
    report: dict = {"source": src, "started": time.ctime(), "steps": []}
    work = src

    # ---- imaging
    if is_dev:
        free = shutil.disk_usage(out).free
        if free > size * 1.02:
            con.print(f"\n[bold]Step 3 · Safety copy[/]  Card {human(size)}, free space {human(free)}.")
            con.print("[dim]A failing card can die completely while being read. Copying it once into an "
                      "image file and working on the copy is the safest option.[/]")
            if Confirm.ask("Make a full image of the card first?", default=True):
                from .cli import cmd_image

                img = os.path.join(out, "card.img")
                cmd_image(type("A", (), {"source": src, "output": img, "retries": 2, "fast": False}))
                work = img
                report["steps"].append({"image": img})
        else:
            con.print(f"[yellow]Not enough space for a full image ({human(size)} needed); "
                      "working directly on the card, read-only.[/]")

    # ---- analysis
    con.print("\n[bold]Step 4 · Diagnosis[/]")
    with BlockReader(work) as r:
        with con.status("Analysing the card…"):
            a = analyze(r)
        con.print(f"Layout: [bold]{a.layout}[/] · sector 0: {a.sector0 or '-'}")
        for lvl, msg in a.findings:
            con.print(f"  [{COLOR[lvl]}]●[/] {msg}")
        report["findings"] = a.findings
        recovered_any = False

        # ---- filesystem recovery
        vols = [v for v in a.volumes if v.recoverable]
        if vols:
            con.print("\n[bold]Step 5 · Recover files with their names and folders[/]")
            deleted = Confirm.ask("Also bring back deleted files?", default=True)
            for i, v in enumerate(vols, 1):
                try:
                    vol = open_volume(r, v)
                    with con.status(f"Reading the {v.fstype} directory tree…"):
                        root = vol.tree(include_deleted=deleted)
                    files, total, ndel = vol.count(root)
                    con.print(f"  {v.fstype}: {files} files, {human(total)}"
                              + (f" ({ndel} deleted)" if ndel else ""))
                    if not files:
                        continue
                    from .cli import _bar

                    base = os.path.join(out, "Files" if len(vols) == 1 else f"Files_{i}_{v.fstype}")
                    with _bar() as p:
                        task = p.add_task("Copying", total=total or 1)
                        st = vol.extract(root, base, os.path.join(out, "Deleted") if deleted else None,
                                         progress=lambda n, b, name: p.update(task, completed=b))
                    recovered_any = recovered_any or st.files > 0
                    con.print(f"  [green]✔ {st.files} files ({human(st.bytes)})[/]"
                              + (f", [yellow]{st.partial} partial[/]" if st.partial else ""))
                    report["steps"].append({"volume": v.fstype, "files": st.files, "bytes": st.bytes,
                                            "partial": st.partial, "problems": st.problems})
                except Exception as e:  # keep going: carving may still work
                    con.print(f"  [red]Could not read this volume: {e}[/]")

        # ---- carving
        con.print("\n[bold]Step 6 · Deep scan[/] [dim](finds photos, videos, documents by content, "
                  "even with no filesystem; names are not preserved)[/]")
        if Confirm.ask("Run the deep scan?", default=not recovered_any):
            from .cli import _bar

            with _bar() as p:
                task = p.add_task("Deep scan", total=r.size)
                cs = carve(r, os.path.join(out, "Carved"),
                           progress=lambda d, t, s: p.update(task, completed=d,
                                                             description=f"Deep scan · {s.found} found"))
            con.print(f"  [green]✔ {cs.found} files ({human(cs.bytes)})[/]  {cs.by_ext}")
            report["steps"].append({"carved": cs.found, "bytes": cs.bytes, "types": cs.by_ext})

        # ---- repair
        if is_dev:
            from .repair import plan

            fixes = plan(r, a)
        else:
            fixes = []

    with open(os.path.join(out, "report.json"), "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2, ensure_ascii=False, default=str)
    give_back_ownership(out)
    con.print(Panel(f"Your files are in:\n[bold]{out}[/]", title="Done", border_style="green"))

    if fixes:
        con.print("\n[bold]Step 7 · Make the card readable again[/]")
        for fx in fixes:
            con.print(f"  [yellow]•[/] [bold]{fx.title}[/] — {fx.detail}")
        con.print("[dim]Only the damaged metadata is rewritten; the old sectors are backed up first.[/]")
        if Prompt.ask("Type REPAIR to apply, or press Enter to skip", default="") == "REPAIR":
            from .repair import apply

            r = BlockReader(src)
            res = apply(src, r, fixes, out)
            if res["verified"]:
                con.print("[green]✔ Card repaired.[/] Eject and re-insert it.")
            else:
                con.print("[red]The card did not accept the write.[/] Its controller has most likely "
                          "locked it read-only — your data is saved, replace the card.")
            give_back_ownership(out)
