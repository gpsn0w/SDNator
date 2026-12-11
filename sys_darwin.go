package main

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	dkiocGetBlockSize  = 0x40046418
	dkiocGetBlockCount = 0x40086419
)

func deviceSize(f *os.File) (int64, error) {
	var bs uint32
	var bc uint64
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), dkiocGetBlockSize, uintptr(unsafe.Pointer(&bs))); e != 0 {
		return 0, e
	}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), dkiocGetBlockCount, uintptr(unsafe.Pointer(&bc))); e != 0 {
		return 0, e
	}
	return int64(bs) * int64(bc), nil
}
