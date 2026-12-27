package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

type lsblkDev struct {
	Name       string     `json:"name"`
	Size       any        `json:"size"`
	Model      *string    `json:"model"`
	Vendor     *string    `json:"vendor"`
	Tran       *string    `json:"tran"`
	Rm         any        `json:"rm"`
	Hotplug    any        `json:"hotplug"`
	Type       string     `json:"type"`
	Mountpoint *string    `json:"mountpoint"`
	Children   []lsblkDev `json:"children"`
}

func truthy(v any) bool {
	s := strings.ToLower(fmt.Sprint(v))
	return s == "1" || s == "true"
}

func sp(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

func listDevices() ([]Device, error) {
	out, err := exec.Command("lsblk", "-J", "-b", "-o",
		"NAME,SIZE,MODEL,VENDOR,TRAN,RM,HOTPLUG,TYPE,MOUNTPOINT").Output()
	if err != nil {
		return nil, err
	}
	var res struct {
		Blockdevices []lsblkDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	var devs []Device
	for _, d := range res.Blockdevices {
		if d.Type != "disk" {
			continue
		}
		var mps []string
		var walk func(n lsblkDev)
		walk = func(n lsblkDev) {
			if m := sp(n.Mountpoint); m != "" {
				mps = append(mps, m)
			}
			for _, c := range n.Children {
				walk(c)
			}
		}
		walk(d)
		tran := lower(sp(d.Tran))
		removable := truthy(d.Rm) || truthy(d.Hotplug) || removableBuses[tran] || strings.HasPrefix(d.Name, "mmcblk")
		system := false
		for _, m := range mps {
			switch m {
			case "/", "/boot", "/boot/efi", "/home", "/usr", "[SWAP]":
				system = true
			}
		}
		var size int64
		fmt.Sscan(fmt.Sprint(d.Size), &size)
		if tran == "" && strings.HasPrefix(d.Name, "mmcblk") {
			tran = "mmc"
		}
		devs = append(devs, Device{Path: "/dev/" + d.Name, Name: d.Name, Size: size,
			Model: strings.TrimSpace(sp(d.Vendor) + " " + sp(d.Model)), Bus: tran,
			Removable: removable, System: system, Mountpoints: mps})
	}
	return devs, nil
}

func prepareWrite(path string) func() {
	out, _ := exec.Command("lsblk", "-ln", "-o", "MOUNTPOINT", path).Output()
	for _, mp := range strings.Split(string(out), "\n") {
		if mp = strings.TrimSpace(mp); mp != "" {
			exec.Command("umount", mp).Run()
		}
	}
	return func() {
		exec.Command("blockdev", "--rereadpt", path).Run()
		exec.Command("partprobe", path).Run()
	}
}

func elevationHint() string { return T("Run it again with sudo:  sudo sdnator") }
