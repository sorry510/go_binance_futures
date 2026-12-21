//go:build !darwin && !linux

package historicalmarket

import "os"

func mapFrameFile(*os.File, int) ([]byte, error) { return nil, os.ErrInvalid }
func unmapFrameFile([]byte)                      {}
