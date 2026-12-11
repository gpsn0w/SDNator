package main

import (
	"os"
	"syscall"
	"unsafe"
)

const ioctlDiskGetLengthInfo = 0x7405C

func deviceSize(f *os.File) (int64, error) {
	var length int64
	var ret uint32
	err := syscall.DeviceIoControl(syscall.Handle(f.Fd()), ioctlDiskGetLengthInfo, nil, 0,
		(*byte)(unsafe.Pointer(&length)), 8, &ret, nil)
	return length, err
}

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleMode = kernel32.NewProc("SetConsoleMode")
	shell32            = syscall.NewLazyDLL("shell32.dll")
	procIsUserAnAdmin  = shell32.NewProc("IsUserAnAdmin")
)

// enableVT turns on ANSI colour handling in the Windows console.
func enableVT() {
	for _, h := range []syscall.Handle{syscall.Stdout, syscall.Stderr} {
		var mode uint32
		if syscall.GetConsoleMode(h, &mode) == nil {
			procSetConsoleMode.Call(uintptr(h), uintptr(mode|0x0004))
		}
	}
}

func isAdmin() bool {
	r, _, _ := procIsUserAnAdmin.Call()
	return r != 0
}

func giveBackOwnership(string) {}

// lockVolumes locks and dismounts every volume of a disk so Windows lets us
// write to sectors that belong to it (even a RAW volume).
func lockVolumes(letters []string) []syscall.Handle {
	var hs []syscall.Handle
	const fsctlLock, fsctlDismount = 0x90018, 0x90020
	for _, l := range letters {
		p, _ := syscall.UTF16PtrFromString(`\\.\` + l)
		h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
			syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
		if err != nil {
			continue
		}
		var ret uint32
		syscall.DeviceIoControl(h, fsctlLock, nil, 0, nil, 0, &ret, nil)
		syscall.DeviceIoControl(h, fsctlDismount, nil, 0, nil, 0, &ret, nil)
		hs = append(hs, h)
	}
	return hs
}

func unlockVolumes(hs []syscall.Handle) {
	for _, h := range hs {
		syscall.CloseHandle(h)
	}
}

func freeSpace(path string) int64 {
	p, _ := syscall.UTF16PtrFromString(path)
	var free uint64
	proc := kernel32.NewProc("GetDiskFreeSpaceExW")
	proc.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), 0, 0)
	return int64(free)
}
