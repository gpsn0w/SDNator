package main

// Put back the sectors a repair has overwritten, from its backup file.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"
)

type backupRegion struct {
	Offset, Length, BackupPos int64
	Fix                       string
}

type backupMeta struct {
	Created string         `json:"created"`
	Device  string         `json:"device"`
	Size    int64          `json:"size,omitempty"`
	Regions []backupRegion `json:"regions"`
}

func loadBackup(path string) ([]Write, *backupMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	mb, err := os.ReadFile(path + ".json")
	if err != nil {
		return nil, nil, err
	}
	var m backupMeta
	if err := json.Unmarshal(mb, &m); err != nil {
		return nil, nil, err
	}
	var ws []Write
	for _, g := range m.Regions {
		if g.Offset < 0 || g.Offset%Sector != 0 || g.Length <= 0 || g.BackupPos < 0 || g.BackupPos+g.Length > int64(len(data)) {
			return nil, nil, errors.New(T("this is not a valid repair backup"))
		}
		ws = append(ws, Write{g.Offset, data[g.BackupPos : g.BackupPos+g.Length]})
	}
	if len(ws) == 0 {
		return nil, nil, errors.New(T("this is not a valid repair backup"))
	}
	return ws, &m, nil
}

func sameOnMedia(r *Reader, ws []Write) bool {
	for _, w := range ws {
		if b, err := r.ReadRaw(w.Off, len(w.Data)); err != nil || !bytes.Equal(b, w.Data) {
			return false
		}
	}
	return true
}

func cmdUndo(args []string) error {
	fs := flag.NewFlagSet("undo", flag.ExitOnError)
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	pos := parse(fs, args)
	if len(pos) != 2 {
		usage()
		os.Exit(2)
	}
	ws, meta, err := loadBackup(pos[1])
	if err != nil {
		return err
	}
	r, err := OpenReader(pos[0])
	if err != nil {
		return err
	}
	same := sameOnMedia(r, ws)
	size := r.Size
	r.Close()
	for _, w := range ws {
		if w.Off+int64(len(w.Data)) > size {
			return errors.New(T("the backup is from a bigger card"))
		}
	}
	if meta.Size != 0 && meta.Size != size {
		return errors.New(T("the backup is from a card of a different size"))
	}
	if same {
		fmt.Println(green("✔ ") + T("The card already holds the original data. Nothing to undo."))
		return nil
	}
	fmt.Printf(T("Puts %d saved pieces back on %s (backup from %s).")+"\n", len(ws), bold(pos[0]), meta.Created)
	if !*yes && !askWord(T("to write them back")) {
		fmt.Println(T("Aborted, nothing written."))
		return nil
	}
	var werr error
	gracefully(func() {
		s, err := OpenForWrite(pos[0])
		if err != nil {
			werr = err
			return
		}
		defer s.Close()
		for _, w := range ws {
			if werr = s.Write(w.Off, w.Data); werr != nil {
				return
			}
		}
	})
	if werr != nil {
		return werr
	}
	time.Sleep(time.Second)
	if r, err = OpenReader(pos[0]); err != nil {
		return err
	}
	defer r.Close()
	if !sameOnMedia(r, ws) {
		return errors.New(T("The card did not keep the changes."))
	}
	fmt.Println(green("✔ ") + T("The card is back to how it was before the repair."))
	return nil
}
