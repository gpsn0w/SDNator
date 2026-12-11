package main

import (
	"os"
	"os/exec"
	"strings"
)

type Device struct {
	Path        string // what we open for raw access
	Name        string // disk4 / sdb / PhysicalDrive2
	Size        int64
	Model       string
	Bus         string
	Removable   bool
	System      bool
	Mountpoints []string
}

var removableBuses = map[string]bool{"usb": true, "sd": true, "mmc": true,
	"secure digital": true, "sdio": true, "card reader": true}

func ListDevices(all bool) ([]Device, error) {
	devs, err := listDevices()
	if err != nil || all {
		return devs, err
	}
	var out []Device
	for _, d := range devs {
		if d.Removable && !d.System {
			out = append(out, d)
		}
	}
	return out, nil
}

func run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	return string(out), err
}

// WriteSession prepares a device for raw writes (unmount / lock volumes).
type WriteSession struct {
	f       *os.File
	cleanup func()
}

func OpenForWrite(path string) (*WriteSession, error) {
	ws := &WriteSession{cleanup: func() {}}
	if isDevicePath(path) {
		ws.cleanup = prepareWrite(path)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		ws.cleanup()
		return nil, err
	}
	ws.f = f
	return ws, nil
}

func (w *WriteSession) Write(off int64, data []byte) error {
	if _, err := w.f.WriteAt(data, off); err != nil {
		return err
	}
	w.f.Sync()
	return nil
}

func (w *WriteSession) Close() {
	w.f.Close()
	w.cleanup()
}

func lower(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
