package historicalmarket

import (
	"hash/maphash"
	"os"
	"sync/atomic"
)

// Retain only fixed-size directories, not open files or payloads. Each
// requested payload still needs its checksum bound to the source ZIP.
// Admit a directory after two reads of an unchanged file to avoid copying
// the entire table on every append during a prebuild.
type residentDirectory struct {
	stamp  os.FileInfo
	change int64
	header []byte
}

var directorySeed = maphash.MakeSeed()
var directories [32]atomic.Pointer[residentDirectory]

func (d *residentDirectory) matches(info os.FileInfo, change int64) bool {
	return d != nil && d.change == change && d.stamp.Size() == info.Size() && d.stamp.ModTime().Equal(info.ModTime()) && os.SameFile(d.stamp, info)
}

func readIndexSlots(file *os.File, magic string, at int64, dst []byte) bool {
	if at < int64(len(magic)) || at > int64(minuteHeader-len(dst)) {
		return false
	}
	info, err := file.Stat()
	if err != nil || info.Size() < int64(minuteHeader) {
		return false
	}
	if change := archiveChangeTime(info); change != 0 {
		slot := &directories[maphash.String(directorySeed, file.Name())%uint64(len(directories))]
		prev := slot.Load()
		if prev.matches(info, change) {
			if prev.header != nil {
				if string(prev.header[:len(magic)]) != magic {
					return false
				}
				copy(dst, prev.header[at:])
				return true
			}
			header := make([]byte, minuteHeader)
			if _, err := file.ReadAt(header, 0); err != nil || string(header[:len(magic)]) != magic {
				return false
			}
			if after, err := file.Stat(); err == nil && prev.matches(after, archiveChangeTime(after)) {
				slot.CompareAndSwap(prev, &residentDirectory{info, change, header})
			}
			copy(dst, header[at:])
			return true
		}
		slot.Store(&residentDirectory{stamp: info, change: change})
	}
	var tag [len(minuteMagic)]byte
	if _, err := file.ReadAt(tag[:], 0); err != nil || string(tag[:]) != magic {
		return false
	}
	_, err = file.ReadAt(dst, at)
	return err == nil
}
