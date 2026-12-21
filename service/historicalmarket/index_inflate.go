//go:build !darwin || !cgo

package historicalmarket

import "io"

func newIndexInflater(src io.Reader) io.ReadCloser { return defaultInflater(src) }
