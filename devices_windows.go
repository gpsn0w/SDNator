package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// MSFT_Disk.BusType (Get-Disk returns numbers through ConvertTo-Json)
var winBus = map[int]string{0: "Unknown", 1: "SCSI", 2: "ATAPI", 3: "ATA", 4: "1394", 5: "SSA",
	6: "Fibre", 7: "USB", 8: "RAID", 9: "iSCSI", 10: "SAS", 11: "SATA", 12: "SD", 13: "MMC",
	14: "Virtual", 15: "FileBackedVirtual", 16: "Spaces", 17: "NVMe", 18: "SCM", 19: "UFS"}

func ps(cmd string) ([]byte, error) {
	return exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", cmd).Output()
}

// jsonList accepts both a single object and an array from ConvertTo-Json.
func jsonList(b []byte) []map[string]any {
	b = []byte(strings.TrimSpace(string(b)))
	if len(b) == 0 {
		return nil
	}
	var arr []map[string]any
	if b[0] == '[' {
		json.Unmarshal(b, &arr)
		return arr
	}
	var one map[string]any
	if json.Unmarshal(b, &one) == nil {
		arr = append(arr, one)
	}
	return arr
}

func diskLetters(num int) []string {
	out, _ := ps(fmt.Sprintf("(Get-Partition -DiskNumber %d | Where-Object DriveLetter).DriveLetter", num))
	var ls []string
	for _, l := range strings.Fields(string(out)) {
		ls = append(ls, l+":")
	}
	return ls
}

func listDevices() ([]Device, error) {
	out, err := ps("Get-Disk | Select-Object Number,FriendlyName,Size,BusType,IsBoot,IsSystem | ConvertTo-Json -Compress")
	if err != nil {
		return nil, fmt.Errorf("Get-Disk failed: %w", err)
	}
	letters := map[int][]string{}
	if o2, err := ps("Get-Partition | Where-Object DriveLetter | Select-Object DiskNumber,DriveLetter | ConvertTo-Json -Compress"); err == nil {
		for _, p := range jsonList(o2) {
			n := int(p["DiskNumber"].(float64))
			dl := fmt.Sprint(p["DriveLetter"])
			if f, ok := p["DriveLetter"].(float64); ok {
				dl = string(rune(int(f)))
			}
			letters[n] = append(letters[n], dl+":")
		}
	}
	var devs []Device
	for _, d := range jsonList(out) {
		num := int(d["Number"].(float64))
		bus := fmt.Sprint(d["BusType"])
		if f, ok := d["BusType"].(float64); ok {
			bus = winBus[int(f)]
		}
		system := d["IsBoot"] == true || d["IsSystem"] == true
		size, _ := d["Size"].(float64)
		model, _ := d["FriendlyName"].(string)
		devs = append(devs, Device{Path: fmt.Sprintf(`\\.\PhysicalDrive%d`, num),
			Name: fmt.Sprintf("PhysicalDrive%d", num), Size: int64(size), Model: strings.TrimSpace(model),
			Bus: bus, Removable: removableBuses[lower(bus)] && !system, System: system,
			Mountpoints: letters[num]})
	}
	return devs, nil
}

func diskNumber(path string) int {
	var n int
	fmt.Sscanf(strings.ToLower(path[strings.LastIndex(strings.ToLower(path), "drive")+5:]), "%d", &n)
	return n
}

func prepareWrite(path string) func() {
	num := diskNumber(path)
	hs := lockVolumes(diskLetters(num))
	return func() {
		unlockVolumes(hs)
		ps(fmt.Sprintf("Update-Disk -Number %d", num))
	}
}

func elevationHint() string {
	return T("Right-click Terminal / PowerShell → 'Run as administrator', then run sdnator again.")
}
