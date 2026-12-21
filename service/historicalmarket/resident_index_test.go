package historicalmarket

import (
	"hash/maphash"
	"os"
	"path/filepath"
	"testing"
)

func TestResidentDirectoryChangeAndTruncation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "index")
	data := make([]byte, minuteHeader)
	copy(data, frameMagic)
	data[len(frameMagic)] = 1
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	read := func(want byte, ok bool) {
		t.Helper()
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var dst [minuteSlot]byte
		if readIndexSlots(f, frameMagic, int64(len(frameMagic)), dst[:]) != ok || dst[0] != want {
			t.Fatalf("slot %d want %d", dst[0], want)
		}
		if readIndexSlots(f, minuteMagic, int64(len(frameMagic)), dst[:]) {
			t.Fatal("foreign index accepted")
		}
	}
	read(1, true)
	read(1, true)
	info, _ := os.Stat(p)
	if archiveChangeTime(info) != 0 {
		d := directories[maphash.String(directorySeed, p)%uint64(len(directories))].Load()
		if d == nil || len(d.header) != minuteHeader {
			t.Fatal("directory was not retained")
		}
	}
	data[len(frameMagic)] = 9
	if err := os.WriteFile(p+".new", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p+".new", p); err != nil {
		t.Fatal(err)
	}
	read(9, true)
	if err := os.Truncate(p, 10); err != nil {
		t.Fatal(err)
	}
	read(0, false)
}
