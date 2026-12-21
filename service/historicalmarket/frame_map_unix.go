//go:build darwin || linux

package historicalmarket

import (
	"os"
	"syscall"
)

func mapFrameFile(file *os.File, size int) ([]byte, error) {
	return syscall.Mmap(int(file.Fd()), 0, size, syscall.PROT_READ, syscall.MAP_PRIVATE)
}
func unmapFrameFile(data []byte) { _ = syscall.Munmap(data) }
