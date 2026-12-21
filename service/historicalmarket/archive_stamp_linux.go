package historicalmarket

import (
	"os"
	"syscall"
)

func archiveChangeTime(info os.FileInfo) int64 {
	if s, ok := info.Sys().(*syscall.Stat_t); ok && s.Ctim.Nsec != 0 {
		return s.Ctim.Nano()
	}
	return 0
}
