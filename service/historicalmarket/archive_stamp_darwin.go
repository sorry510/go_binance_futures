package historicalmarket

import (
	"os"
	"syscall"
)

func archiveChangeTime(info os.FileInfo) int64 {
	if s, ok := info.Sys().(*syscall.Stat_t); ok && s.Ctimespec.Nsec != 0 {
		return s.Ctimespec.Nano()
	}
	return 0
}
