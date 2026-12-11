// SDNator — rescue data from RAW / broken SD cards and make them readable again.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

var version = "dev"

var interrupted atomic.Bool

// graceful > 0 while a long job that can stop cleanly (imaging, carving, writing
// the repair) is running. Outside such a job Ctrl+C quits at once.
var graceful atomic.Int32

func stopRequested() bool { return interrupted.Load() }

func gracefully(f func()) {
	graceful.Add(1)
	defer graceful.Add(-1)
	f()
}

func usage() {
	fmt.Println(`Usage:
  sdnator                          guided mode (recommended)
  sdnator list [--all]             list removable cards (--all: every disk)
  sdnator analyze <card|image>     diagnose why the card is RAW (read-only)
  sdnator image <card> <file.img>  rescue image, resumable  [--retries N] [--fast]
  sdnator recover <card|image>     extract files             [-o DIR] [--deleted] [--carve] [--no-fs] [--types jpg,Videos]
  sdnator repair <card>            fix boot sector / partition table  [--yes] [--backup-dir DIR]
  sdnator version

Cards:  Windows \\.\PhysicalDrive2 · macOS /dev/rdisk4 · Linux /dev/sdb, /dev/mmcblk0`)
}

func fail(err error) {
	fmt.Println(red("✖ ") + err.Error())
	if errors.Is(err, os.ErrPermission) {
		fmt.Println(yellow("  Raw disk access needs administrator rights. ") + elevationHint())
	}
	os.Exit(1)
}

func main() {
	initUI()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		for range sig {
			if interrupted.Load() || graceful.Load() == 0 {
				fmt.Println(yellow("\n✖ Cancelled."))
				os.Exit(130)
			}
			interrupted.Store(true)
			fmt.Println(yellow("\n⏸  Stopping safely… (press Ctrl+C again to quit at once)"))
		}
	}()

	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if cmd == "version" || cmd == "--version" || cmd == "-v" {
		fmt.Println(version)
		return
	}
	printBanner()
	var err error
	switch cmd {
	case "":
		err = wizard()
	case "list":
		err = cmdList(args)
	case "analyze":
		err = cmdAnalyze(args)
	case "image":
		err = cmdImage(args)
	case "recover":
		err = cmdRecover(args)
	case "repair":
		err = cmdRepair(args)
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fail(err)
	}
}

// parse lets flags appear before or after positional arguments.
func parse(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for len(args) > 0 {
		fs.Parse(args)
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	return pos
}

func adminNote() {
	if !isAdmin() {
		fmt.Println(yellow("⚠ Reading a card directly usually needs administrator rights. ") + dim(elevationHint()))
	}
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	all := fs.Bool("all", false, "show every disk")
	parse(fs, args)
	devs, err := ListDevices(*all)
	if err != nil {
		return err
	}
	var rows [][]string
	for _, d := range devs {
		rows = append(rows, []string{d.Path, human(d.Size), d.Model, d.Bus, strings.Join(d.Mountpoints, ", ")})
	}
	if len(rows) == 0 {
		fmt.Println(yellow("No removable cards found.") + " Insert the card, or try " + bold("sdnator list --all"))
		return nil
	}
	table("Removable devices", []string{"Device", "Size", "Model", "Bus", "Mounted"}, rows)
	return nil
}

func cmdAnalyze(args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ExitOnError)
	pos := parse(fs, args)
	if len(pos) != 1 {
		usage()
		os.Exit(2)
	}
	r, err := OpenReader(pos[0])
	if err != nil {
		return err
	}
	defer r.Close()
	printFindings(Analyze(r, 256<<20))
	return nil
}

func runImage(src, out string, retries int, fast bool) (*ImageState, error) {
	r, err := OpenReader(src)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	p := NewProgress("Imaging", r.Size)
	im := NewImager(r, out, retries, func(s ImgProgress) {
		p.SetLabel(s.Phase)
		p.total = max(s.Total, 1)
		extra := ""
		if s.Bad > 0 {
			extra = red("bad: " + human(s.Bad))
		}
		p.Update(s.Done, extra)
	})
	if im.Load() {
		fmt.Println(cyan("↻ Resuming the earlier imaging run."))
	}
	var runErr error
	gracefully(func() { runErr = im.Run(fast, stopRequested) })
	if err := runErr; err != nil {
		return nil, err
	}
	p.Done()
	if im.St.Phase != 3 {
		fmt.Println(yellow("Imaging paused.") + " Run the same command again to continue.")
	} else {
		fmt.Printf("%s %s · unreadable: %s\n", green("✔ Image written:"), out, human(sumRanges(im.St.Bad)))
	}
	return &im.St, nil
}

func cmdImage(args []string) error {
	fs := flag.NewFlagSet("image", flag.ExitOnError)
	retries := fs.Int("retries", 2, "retries per bad sector")
	fast := fs.Bool("fast", false, "skip pass 2 (scraping bad areas)")
	pos := parse(fs, args)
	if len(pos) != 2 {
		usage()
		os.Exit(2)
	}
	adminNote()
	_, err := runImage(pos[0], pos[1], *retries, *fast)
	return err
}

func defaultOut() string {
	return filepath.Join(".", time.Now().Format("SDNator_Rescue_2006-01-02_1504"))
}

func recoverVolumes(r *Reader, a *Analysis, out string, deleted bool) int {
	total := 0
	var vols []*Volume
	for _, v := range a.Volumes {
		if v.Recoverable() {
			vols = append(vols, v)
		}
	}
	for i, v := range vols {
		fs := OpenVolume(r, v)
		if fs == nil {
			continue
		}
		root := fs.Tree(deleted)
		files, size, ndel := Count(root)
		note := ""
		if ndel > 0 {
			note = fmt.Sprintf(" (%d deleted)", ndel)
		}
		fmt.Printf("  %s: %d files, %s%s\n", bold(v.FsType), files, human(size), note)
		if files == 0 {
			continue
		}
		base := filepath.Join(out, "Files")
		if len(vols) > 1 {
			base = filepath.Join(out, fmt.Sprintf("Files_%d_%s", i+1, v.FsType))
		}
		del := ""
		if deleted {
			del = filepath.Join(out, "Deleted")
		}
		p := NewProgress("Copying", size)
		st := fs.Extract(root, base, del, func(n int, b int64, name string) { p.Update(b, "") })
		p.Done()
		msg := green(fmt.Sprintf("  ✔ %d files (%s)", st.Files, human(st.Bytes)))
		if st.Partial > 0 {
			msg += yellow(fmt.Sprintf(", %d partial", st.Partial))
		}
		fmt.Println(msg)
		for _, pr := range st.Problems[:min(5, len(st.Problems))] {
			fmt.Println(dim("    · " + pr))
		}
		total += st.Files
		writeReport(out, fmt.Sprintf("volume_%d", i+1), st)
	}
	return total
}

func runCarve(r *Reader, out string, types map[string]bool) *CarveStats {
	p := NewProgress("Deep scan", r.Size)
	var st *CarveStats
	gracefully(func() {
		st = Carve(r, filepath.Join(out, "Carved"), types, func(d, t int64, s *CarveStats) {
			p.Update(d, cyan(fmt.Sprintf("%d found", s.Found)))
		}, stopRequested)
	})
	p.Done()
	fmt.Printf("%s  %s\n", green(fmt.Sprintf("  ✔ %d files (%s)", st.Found, human(st.Bytes))), dim(st.Summary()))
	writeReport(out, "deep_scan", st)
	return st
}

func cmdRecover(args []string) error {
	fs := flag.NewFlagSet("recover", flag.ExitOnError)
	out := fs.String("o", "", "output folder")
	deleted := fs.Bool("deleted", false, "also recover deleted files")
	carve := fs.Bool("carve", false, "run the deep scan (file carving)")
	noFS := fs.Bool("no-fs", false, "skip filesystem recovery")
	typesF := fs.String("types", "", "carving filter, e.g. jpg,mp4,Videos")
	pos := parse(fs, args)
	if len(pos) != 1 {
		usage()
		os.Exit(2)
	}
	if *out == "" {
		*out = defaultOut()
	}
	r, err := OpenReader(pos[0])
	if err != nil {
		return err
	}
	defer r.Close()
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	a := Analyze(r, 256<<20)
	if !*noFS {
		recoverVolumes(r, a, *out, *deleted)
	}
	if *carve {
		types := map[string]bool{}
		for _, t := range strings.Split(*typesF, ",") {
			if t = strings.TrimSpace(t); t != "" {
				types[t] = true
				types[strings.ToLower(t)] = true
			}
		}
		runCarve(r, *out, types)
	}
	giveBackOwnership(*out)
	fmt.Println(bold("Output: ") + *out)
	return nil
}

func showFixes(fixes []Fix) {
	for _, f := range fixes {
		fmt.Printf("  %s %s — %s\n", yellow("•"), bold(f.Title), f.Detail)
	}
}

func reportRepair(res RepairResult) {
	switch {
	case res.Err != nil:
		fmt.Println(red("✖ Write failed: ") + res.Err.Error())
	case res.Verified:
		fmt.Println(green("✔ Card repaired.") + " Eject and re-insert it. Old sectors backed up to " + res.Backup)
	default:
		fmt.Println(red("✖ The card did not keep the changes.") + " Its controller has most likely locked it read-only — copy your data off and replace the card.")
	}
}

func cmdRepair(args []string) error {
	fs := flag.NewFlagSet("repair", flag.ExitOnError)
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	bdir := fs.String("backup-dir", ".", "where to save the backup of overwritten sectors")
	pos := parse(fs, args)
	if len(pos) != 1 {
		usage()
		os.Exit(2)
	}
	adminNote()
	r, err := OpenReader(pos[0])
	if err != nil {
		return err
	}
	a := Analyze(r, 256<<20)
	fixes := PlanRepair(r, a)
	if len(fixes) == 0 {
		r.Close()
		fmt.Println("Nothing to repair automatically. " + dim("(Run `sdnator analyze` for details.)"))
		return nil
	}
	showFixes(fixes)
	if !*yes && ask("Type "+red("REPAIR")+" to write these changes", "") != "REPAIR" {
		r.Close()
		fmt.Println("Aborted, nothing written.")
		return nil
	}
	var res RepairResult
	gracefully(func() { res = ApplyRepair(pos[0], r, fixes, *bdir) })
	reportRepair(res)
	return nil
}
