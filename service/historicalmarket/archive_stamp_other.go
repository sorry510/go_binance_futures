//go:build !linux && !darwin

package historicalmarket

import "os"

func archiveChangeTime(os.FileInfo) int64 { return 0 }
