package main

import (
	"io"
	"os"
	"syscall"
	"unsafe"
)

const blkGetSize64 = 0x80081272

func deviceSize(f *os.File) (int64, error) {
	var n uint64
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), blkGetSize64, uintptr(unsafe.Pointer(&n))); e == 0 {
		return int64(n), nil
	}
	return f.Seek(0, io.SeekEnd)
}
