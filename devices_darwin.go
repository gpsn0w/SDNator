package main

import (
	"encoding/xml"
	"os/exec"
	"strings"
)

// plist decodes an XML property list into Go values (map/slice/string/int64/bool).
func plist(data []byte) any {
	d := xml.NewDecoder(strings.NewReader(string(data)))
	var parse func(start xml.StartElement) any
	text := func() string {
		var sb strings.Builder
		for {
			t, err := d.Token()
			if err != nil {
				return sb.String()
			}
			switch v := t.(type) {
			case xml.CharData:
				sb.Write(v)
			case xml.EndElement:
				return sb.String()
			}
		}
	}
	parse = func(se xml.StartElement) any {
		switch se.Name.Local {
		case "dict":
			m := map[string]any{}
			key := ""
			for {
				t, err := d.Token()
				if err != nil {
					return m
				}
				switch v := t.(type) {
				case xml.StartElement:
					if v.Name.Local == "key" {
						key = text()
					} else {
						m[key] = parse(v)
					}
				case xml.EndElement:
					return m
				}
			}
		case "array":
			var a []any
			for {
				t, err := d.Token()
				if err != nil {
					return a
				}
				switch v := t.(type) {
				case xml.StartElement:
					a = append(a, parse(v))
				case xml.EndElement:
					return a
				}
			}
		case "true", "false":
			d.Skip()
			return se.Name.Local == "true"
		case "integer":
			var n int64
			for _, c := range strings.TrimSpace(text()) {
				if c >= '0' && c <= '9' {
					n = n*10 + int64(c-'0')
				}
			}
			return n
		default:
			return text()
		}
	}
	for {
		t, err := d.Token()
		if err != nil {
			return nil
		}
		if se, ok := t.(xml.StartElement); ok && se.Name.Local != "plist" {
			return parse(se)
		}
	}
}

func pstr(m map[string]any, k string) string { s, _ := m[k].(string); return s }
func pbool(m map[string]any, k string) bool  { b, _ := m[k].(bool); return b }
func pint(m map[string]any, k string) int64  { n, _ := m[k].(int64); return n }

func listDevices() ([]Device, error) {
	out, err := exec.Command("diskutil", "list", "-plist", "physical").Output()
	if err != nil {
		return nil, err
	}
	top, _ := plist(out).(map[string]any)
	mounts := map[string][]string{}
	if all, ok := top["AllDisksAndPartitions"].([]any); ok {
		for _, x := range all {
			d, _ := x.(map[string]any)
			var mps []string
			if mp := pstr(d, "MountPoint"); mp != "" {
				mps = append(mps, mp)
			}
			if ps, ok := d["Partitions"].([]any); ok {
				for _, p := range ps {
					if mp := pstr(p.(map[string]any), "MountPoint"); mp != "" {
						mps = append(mps, mp)
					}
				}
			}
			mounts[pstr(d, "DeviceIdentifier")] = mps
		}
	}
	var devs []Device
	whole, _ := top["WholeDisks"].([]any)
	for _, w := range whole {
		disk, _ := w.(string)
		io, err := exec.Command("diskutil", "info", "-plist", disk).Output()
		if err != nil {
			continue
		}
		info, _ := plist(io).(map[string]any)
		bus := pstr(info, "BusProtocol")
		_, hasInternal := info["Internal"]
		removable := pbool(info, "RemovableMedia") || pbool(info, "Removable") || pbool(info, "Ejectable") ||
			(hasInternal && !pbool(info, "Internal")) || removableBuses[lower(bus)]
		size := pint(info, "TotalSize")
		if size == 0 {
			size = pint(info, "Size")
		}
		model := pstr(info, "MediaName")
		if model == "" {
			model = pstr(info, "IORegistryEntryName")
		}
		devs = append(devs, Device{Path: "/dev/r" + disk, Name: disk, Size: size,
			Model: strings.TrimSpace(model), Bus: bus, Removable: removable,
			System: pbool(info, "Internal") && !removable, Mountpoints: mounts[disk]})
	}
	return devs, nil
}

func prepareWrite(path string) func() {
	exec.Command("diskutil", "unmountDisk", "force", strings.Replace(path, "/dev/r", "/dev/", 1)).Run()
	return func() {}
}

func elevationHint() string { return T("Run it again with sudo:  sudo sdnator") }
