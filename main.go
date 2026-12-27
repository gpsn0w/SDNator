// SDNator — rescue data from RAW / broken SD cards and make them readable again.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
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

func usage() { fmt.Println(T(usageEN)) }

func fail(err error) {
	fmt.Println(red("✖ ") + errText(err))
	if errors.Is(err, os.ErrPermission) {
		fmt.Println(yellow("  "+T("Raw disk access needs administrator rights. ")) + elevationHint())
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
				fmt.Println(yellow("\n✖ " + T("Cancelled.")))
				os.Exit(130)
			}
			interrupted.Store(true)
			fmt.Println(yellow("\n⏸  " + T("Stopping safely… (press Ctrl+C again to quit at once)")))
		}
	}()

	args := pickLang(os.Args[1:])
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
	case "undo":
		err = cmdUndo(args)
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
		fmt.Println(yellow("⚠ "+T("Reading a card directly usually needs administrator rights. ")) + dim(elevationHint()))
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
		fmt.Println(yellow(T("No removable cards found.")) + T(" Insert the card, or try ") + bold("sdnator list --all"))
		return nil
	}
	table(T("Removable devices"), []string{T("Device"), T("Size"), T("Model"), T("Bus"), T("Mounted")}, rows)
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
	a := Analyze(r, 256<<20)
	printFindings(a)
	if a.WFS != nil {
		showRecordings(a.WFS.Recordings(false))
	}
	return nil
}

func runImage(src, out string, retries int, fast bool) (*ImageState, error) {
	r, err := OpenReader(src)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	p := NewProgress(T("Imaging"), r.Size)
	im := NewImager(r, out, retries, func(s ImgProgress) {
		p.SetLabel(s.Phase)
		p.total = max(s.Total, 1)
		extra := ""
		if s.Bad > 0 {
			extra = red(T("bad: ") + human(s.Bad))
		}
		p.Update(s.Done, extra)
	})
	if im.Load() {
		fmt.Println(cyan("↻ " + T("Resuming the earlier imaging run.")))
	}
	var runErr error
	gracefully(func() { runErr = im.Run(fast, stopRequested) })
	if err := runErr; err != nil {
		return nil, err
	}
	p.Done()
	if im.St.Phase != 3 {
		fmt.Println(yellow(T("Imaging paused.")) + T(" Run the same command again to continue."))
	} else {
		fmt.Printf(T("%s %s · unreadable: %s")+"\n", green("✔ "+T("Image written:")), out, human(sumRanges(im.St.Bad)))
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
	if a.WFS != nil {
		return recoverWFS(a.WFS, out, deleted, 0)
	}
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
			note = fmt.Sprintf(T(" (%d deleted)"), ndel)
		}
		fmt.Printf("  "+T("%s: %d files, %s%s")+"\n", bold(v.FsType), files, human(size), note)
		if files == 0 {
			continue
		}
		base := filepath.Join(out, T("Files"))
		if len(vols) > 1 {
			base = filepath.Join(out, fmt.Sprintf(T("Files")+"_%d_%s", i+1, v.FsType))
		}
		del := ""
		if deleted {
			del = filepath.Join(out, T("Deleted"))
		}
		p := NewProgress(T("Copying"), size)
		st := fs.Extract(root, base, del, func(n int, b int64, name string) { p.Update(b, "") })
		p.Done()
		printStats(st)
		total += st.Files
		writeReport(out, fmt.Sprintf("volume_%d", i+1), st)
	}
	return total
}

func printStats(st *ExtractStats) {
	msg := green("  ✔ " + fmt.Sprintf(T("%d files (%s)"), st.Files, human(st.Bytes)))
	if st.Partial > 0 {
		msg += yellow(fmt.Sprintf(T(", %d partial"), st.Partial))
	}
	fmt.Println(msg)
	for _, pr := range st.Problems[:min(5, len(st.Problems))] {
		fmt.Println(dim("    · " + pr))
	}
	outputFailed(st.Err)
}

// outputFailed says why saving stopped before everything was copied.
func outputFailed(err error) {
	if isNoSpace(err) {
		fmt.Println(red("  ✖ ") + T("The disk is full, so not everything was saved. Free some space or choose a folder on another disk, and run it again."))
	} else if err != nil {
		fmt.Println(red("  ✖ "+T("Saving stopped: ")) + errText(err))
	}
}

func showRecordings(recs []*Recording) {
	type key struct {
		day string
		cam int
	}
	type sum struct {
		n        int
		size     int64
		from, to string
	}
	var keys []key
	m := map[key]*sum{}
	for _, r := range recs {
		if r.Deleted {
			continue
		}
		k := key{r.Start.Format("2006-01-02"), r.Camera}
		s := m[k]
		if s == nil {
			s = &sum{to: r.End.Format("15:04")}
			m[k] = s
			keys = append(keys, k)
		}
		s.n++
		s.size += r.Size
		s.from = r.Start.Format("15:04")
	}
	var rows [][]string
	for _, k := range keys[:min(20, len(keys))] {
		s := m[k]
		rows = append(rows, []string{k.day, strconv.Itoa(k.cam), strconv.Itoa(s.n), s.from + " – " + s.to, human(s.size)})
	}
	if len(rows) == 0 {
		fmt.Println(yellow("  " + T("The camera's index lists no recordings.")))
		return
	}
	table(T("Recordings on the card"), []string{T("Day"), T("Camera"), T("Videos"), T("Time"), T("Size")}, rows)
	if n := len(keys) - len(rows); n > 0 {
		fmt.Printf("  "+T("… and %d more rows with older recordings")+"\n", n)
	}
}

// recoverWFS saves camera recordings; days > 0 keeps only the newest days.
func recoverWFS(w *WFS, out string, deleted bool, days int) int {
	recs := w.Recordings(deleted)
	if days > 0 {
		seen := map[string]bool{}
		var keep []*Recording
		for _, r := range recs {
			d := r.Start.Format("2006-01-02")
			if !seen[d] && len(seen) == days {
				break
			}
			seen[d] = true
			keep = append(keep, r)
		}
		recs = keep
	}
	if len(recs) == 0 {
		return 0
	}
	var size int64
	for _, r := range recs {
		size += r.Size
	}
	base := filepath.Join(out, T("Videos"))
	if err := os.MkdirAll(base, 0o755); err != nil {
		outputFailed(err)
		return 0
	}
	if free := freeSpace(base); free < size {
		fmt.Println(yellow("  "+T("Not enough space for everything: ")) +
			fmt.Sprintf(T("%s needed, %s free. The newest recordings are saved first."), human(size), human(free)))
	}
	p := NewProgress(T("Copying"), size)
	var st *ExtractStats
	gracefully(func() {
		st = w.Extract(recs, base, func(n int, done int64) {
			p.Update(done, cyan(fmt.Sprintf(T("%d videos"), n)))
		}, stopRequested)
	})
	if st.Err == nil && !stopRequested() {
		p.Done()
	} else {
		fmt.Println()
	}
	printStats(st)
	writeReport(out, "camera", st)
	return st.Files
}

func runCarve(r *Reader, out string, types map[string]bool) *CarveStats {
	p := NewProgress(T("Deep scan"), r.Size)
	var st *CarveStats
	gracefully(func() {
		st = Carve(r, filepath.Join(out, T("Carved")), types, func(d, t int64, s *CarveStats) {
			p.Update(d, cyan(fmt.Sprintf(T("%d found"), s.Found)))
		}, stopRequested)
	})
	if st.Err == nil && !stopRequested() {
		p.Done()
	} else {
		fmt.Println()
	}
	fmt.Printf("%s  %s\n", green("  ✔ "+fmt.Sprintf(T("%d files (%s)"), st.Found, human(st.Bytes))), dim(st.Summary()))
	outputFailed(st.Err)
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
	printFindings(a)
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
	fmt.Println(bold(T("Output: ")) + *out)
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
		fmt.Println(red("✖ "+T("Write failed: ")) + errText(res.Err))
	case res.Verified:
		fmt.Println(green("✔ "+T("Card repaired.")) + T(" Eject and re-insert it. Old sectors backed up to ") + res.Backup)
	case res.Partial:
		fmt.Println(red("✖ "+T("The card kept only part of the changes.")) + T(" Put the old sectors back with:"))
		fmt.Printf("    sdnator undo %s \"%s\"\n", res.Device, res.Backup)
	default:
		fmt.Println(red("✖ "+T("The card did not keep the changes.")) + T(" It is exactly as it was before. The card or the reader is most likely locked read-only — copy your data off and replace the card."))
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
		printFindings(a)
		fmt.Println(T("Nothing to repair automatically."))
		return nil
	}
	showFixes(fixes)
	if !*yes && !askWord(T("to write these changes")) {
		r.Close()
		fmt.Println(T("Aborted, nothing written."))
		return nil
	}
	var res RepairResult
	gracefully(func() { res = ApplyRepair(pos[0], r, fixes, *bdir) })
	reportRepair(res)
	return nil
}
