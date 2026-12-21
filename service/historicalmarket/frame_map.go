package historicalmarket

import (
	"os"
	"runtime/debug"
)

// One read-only daily index per reader. Never expose mapped storage to
// snapshots: S2 owns its output and the directory slots are copied.
type frameMapping struct {
	stamp  os.FileInfo
	change int64
	data   []byte
}

func (m *frameMapping) release() {
	if m.data != nil {
		unmapFrameFile(m.data)
	}
	*m = frameMapping{}
}

// A growing index uses ReadAt until two extents see the same generation.
func (m *frameMapping) prepare(file *os.File) bool {
	info, err := file.Stat()
	if err != nil || info.Size() < int64(minuteHeader) || info.Size() > 512<<20 {
		m.release()
		return false
	}
	change := archiveChangeTime(info)
	if change == 0 {
		return false
	}
	if m.stamp == nil || m.change != change || m.stamp.Size() != info.Size() || !os.SameFile(m.stamp, info) || !m.stamp.ModTime().Equal(info.ModTime()) {
		m.release()
		m.stamp, m.change = info, change
		return false
	}
	if m.data == nil {
		data, err := mapFrameFile(file, int(info.Size()))
		if err != nil {
			return false
		}
		m.data = data
	}
	return true
}

// A concurrent external truncation can invalidate mapped pages even after
// Stat. Treat address faults as cache misses, preserving ordinary panics.
func recoverFrameFault() {
	if x := recover(); x != nil {
		if _, ok := x.(interface{ Addr() uintptr }); !ok {
			panic(x)
		}
	}
}

func (m *frameMapping) slots(file *os.File, at int64, dst []byte) bool {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer recoverFrameFault()
	if at < int64(len(frameMagic)) || at > int64(minuteHeader-len(dst)) || string(m.data[:len(frameMagic)]) != frameMagic {
		return false
	}
	copy(dst, m.data[at:])
	after, err := file.Stat()
	return err == nil && after.Size() == m.stamp.Size() && os.SameFile(after, m.stamp) && archiveChangeTime(after) == m.change && after.ModTime().Equal(m.stamp.ModTime())
}
