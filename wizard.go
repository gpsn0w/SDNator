package main

// Guided, step-by-step rescue: `sdsaver` with no arguments.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func homeDir() string {
	if su := os.Getenv("SUDO_USER"); su != "" {
		if u, err := user.Lookup(su); err == nil {
			return u.HomeDir
		}
	}
	h, _ := os.UserHomeDir()
	return h
}

func wizardOut() string {
	base := homeDir()
	if d := filepath.Join(base, "Desktop"); dirExists(d) {
		base = d
	}
	return filepath.Join(base, time.Now().Format("SDSaver_Rescue_2006-01-02_1504"))
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func writeReport(out, key string, v any) {
	p := filepath.Join(out, "report.json")
	m := map[string]any{}
	if b, err := os.ReadFile(p); err == nil {
		json.Unmarshal(b, &m)
	}
	m[key] = v
	m["updated"] = time.Now().Format(time.RFC3339)
	b, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(p, b, 0o644)
}

func pickSource() (string, int64, error) {
	devs, err := ListDevices(false)
	if err != nil {
		fmt.Println(yellow(T("Could not list devices: ")) + errText(err))
	}
	rows := [][]string{}
	for i, d := range devs {
		m := d.Model
		if m == "" {
			m = "-"
		}
		rows = append(rows, []string{strconv.Itoa(i + 1), d.Path, human(d.Size), m, d.Bus})
	}
	rows = append(rows, []string{"0", T("an image file (.img / .dd / .bin)"), "", "", ""})
	fmt.Println()
	table(T("Step 1 · Choose the card"), []string{"#", T("Device"), T("Size"), T("Model"), T("Bus")}, rows)
	if len(devs) == 0 {
		fmt.Println(yellow(T("No removable cards found.")) + T(" Insert the card and restart, or pick an image file."))
	}
	def := "1"
	if len(devs) == 0 {
		def = "0"
	}
	for {
		n, err := strconv.Atoi(ask(T("Number"), def))
		if err != nil || n < 0 || n > len(devs) {
			continue
		}
		if n == 0 {
			p := strings.Trim(ask(T("Path to the image file"), ""), `"' `)
			if strings.HasPrefix(p, "~") {
				p = filepath.Join(homeDir(), p[1:])
			}
			return p, -1, nil
		}
		d := devs[n-1]
		return d.Path, d.Size, nil
	}
}

func wizard() error {
	if !isAdmin() {
		panel(T("Heads-up"), T("Reading a card directly needs administrator rights.")+"\n"+elevationHint(), "33")
	}
	src, size, err := pickSource()
	if err != nil {
		return err
	}
	isDev := size >= 0
	fmt.Println()
	out := ask(bold(T("Step 2 · Where should the rescued files go?")), wizardOut())
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	writeReport(out, "source", src)
	work := src

	if isDev {
		free := freeSpace(out)
		fmt.Printf("\n%s  "+T("card %s, free space %s")+"\n", bold(T("Step 3 · Safety copy")), human(size), human(free))
		if free > size+size/50 {
			fmt.Println(dim(T("A failing card can die completely while it is being read. Copying it once into an image\nfile and working on the copy is the safest way.")))
			if confirm(T("Make a full image of the card first?"), true) {
				img := filepath.Join(out, "card.img")
				st, err := runImage(src, img, 2, false)
				if err != nil {
					return err
				}
				if st.Phase != 3 {
					return nil
				}
				work = img
				writeReport(out, "image", img)
			}
		} else {
			fmt.Println(yellow(T("Not enough free space for a full image — working directly on the card (read-only).")))
		}
	}

	fmt.Println("\n" + bold(T("Step 4 · Diagnosis")))
	r, err := OpenReader(work)
	if err != nil {
		return err
	}
	fmt.Println(dim(T("Analysing the card…")))
	a := Analyze(r, 256<<20)
	printFindings(a)
	writeReport(out, "findings", a.Findings)

	recovered := 0
	hasFS := false
	for _, v := range a.Volumes {
		hasFS = hasFS || v.Recoverable()
	}
	if a.WFS != nil {
		fmt.Println("\n" + bold(T("Step 5 · Save the camera recordings")))
		showRecordings(a.WFS.Recordings(false))
		days, _ := strconv.Atoi(ask(T("How many of the latest days? (0 = all)"), "0"))
		deleted := confirm(T("Also bring back deleted recordings?"), false)
		recovered = recoverWFS(a.WFS, out, deleted, days)
	} else if hasFS {
		fmt.Println("\n" + bold(T("Step 5 · Recover files with their names and folders")))
		deleted := confirm(T("Also bring back deleted files?"), true)
		recovered = recoverVolumes(r, a, out, deleted)
	}

	if !stopRequested() {
		fmt.Println("\n" + bold(T("Step 6 · Deep scan")) + dim(T("  finds photos, videos and documents by their content, even with no\n  filesystem left (original names are not kept)")))
		if recovered == 0 {
			fmt.Println(yellow(T("Nothing has been saved so far, so this step is worth it.")))
		}
		if confirm(T("Run the deep scan?"), recovered == 0) {
			recovered += runCarve(r, out, nil).Found
		}
	}

	var fixes []Fix
	if isDev {
		fixes = PlanRepair(r, a)
	}
	r.Close()
	giveBackOwnership(out)
	fmt.Println()
	if recovered > 0 {
		panel(T("Done"), T("Your files are in:")+"\n"+out, "32")
	} else {
		panel(T("Nothing was recovered"), T("No files were saved. Do not format the card and do not write to it.")+"\n"+T("Run it again and choose the deep scan."), "33")
	}

	if len(fixes) > 0 && !stopRequested() {
		fmt.Println("\n" + bold(T("Step 7 · Make the card readable again")))
		showFixes(fixes)
		fmt.Println(dim(T("Only the damaged metadata is rewritten, and the old sectors are backed up first.")))
		if recovered == 0 {
			fmt.Println(red(T("None of your files are saved yet. Better skip this and rescue them first.")))
		}
		if askWord(T("to apply")) {
			rr, err := OpenReader(src)
			if err != nil {
				return err
			}
			var res RepairResult
			gracefully(func() { res = ApplyRepair(src, rr, fixes, out) })
			reportRepair(res)
			giveBackOwnership(out)
		}
	}
	return nil
}
