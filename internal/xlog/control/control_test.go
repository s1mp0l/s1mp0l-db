package control

import (
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

func sample() *Data {
	return &Data{
		SystemID:       0x1234_5678_9abc_def0,
		State:          StateInProduction,
		CheckpointLSN:  123456,
		RedoLSN:        120000,
		NextXID:        1 << 40,
		NextOID:        16390,
		Time:           time.Unix(1700000000, 123456789),
		WALSegmentSize: 16 << 20,
	}
}

func TestRoundTrip(t *testing.T) {
	d := sample()
	b := d.Marshal()
	if len(b) != Size {
		t.Fatalf("size %d", len(b))
	}
	got, err := Unmarshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Time.Equal(d.Time) {
		t.Fatalf("time %v != %v", got.Time, d.Time)
	}
	got.Time = d.Time
	if *got != *d {
		t.Fatalf("got %+v want %+v", got, d)
	}
}

func TestEveryCorruptionDetected(t *testing.T) {
	b := sample().Marshal()
	for i := range b {
		for _, mask := range []byte{0x01, 0x80, 0xff} {
			c := append([]byte(nil), b...)
			c[i] ^= mask
			if _, err := Unmarshal(c); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("byte %d ^ %#x: err %v", i, mask, err)
			}
		}
	}
	// Torn: any sector-sized prefix of a different image.
	other := sample()
	other.CheckpointLSN += 1000
	ob := other.Marshal()
	for cut := 1; cut < Size; cut++ {
		c := append(append([]byte(nil), ob[:cut]...), b[cut:]...)
		if _, err := Unmarshal(c); !errors.Is(err, ErrCorrupt) && string(c) != string(b) && string(c) != string(ob) {
			t.Fatalf("torn at %d not detected: %v", cut, err)
		}
	}
	for _, n := range []int{0, 1, Size - 1, Size + 1} {
		if _, err := Unmarshal(make([]byte, n)); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("len %d: %v", n, err)
		}
	}
}

func TestInvalidFields(t *testing.T) {
	for name, mod := range map[string]func(*Data){
		"state":   func(d *Data) { d.State = 9 },
		"redo":    func(d *Data) { d.RedoLSN = d.CheckpointLSN + 1 },
		"segsize": func(d *Data) { d.WALSegmentSize = 0 },
	} {
		d := sample()
		mod(d)
		if _, err := Unmarshal(d.Marshal()); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestReadWrite(t *testing.T) {
	m := vfs.NewMem()
	if err := m.MkdirAll("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	m.SyncDir("/")
	if _, err := Read(m, "/d"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	d := sample()
	if err := Write(m, "/d", d); err != nil {
		t.Fatal(err)
	}
	got, err := Read(m, "/d")
	if err != nil || got.CheckpointLSN != d.CheckpointLSN {
		t.Fatalf("%+v %v", got, err)
	}
	// Durable after Write returns.
	got, err = Read(m.Crash(vfs.CrashOptions{TornWrites: true}), "/d")
	if err != nil || got.CheckpointLSN != d.CheckpointLSN {
		t.Fatalf("after crash: %+v %v", got, err)
	}

	// Corrupt the file in place.
	f, err := m.OpenFile(Path("/d"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteAt([]byte{0xAA}, 30)
	f.Close()
	if _, err := Read(m, "/d"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt: %v", err)
	}
	// Truncated file.
	f, _ = m.OpenFile(Path("/d"), os.O_RDWR, 0)
	f.Truncate(100)
	f.Close()
	if _, err := Read(m, "/d"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("truncated: %v", err)
	}
}

// TestCrashDuringWrite crashes at every file system operation of Write
// (with torn writes) and checks the file is always the old or the new one.
func TestCrashDuringWrite(t *testing.T) {
	oldD, newD := sample(), sample()
	newD.CheckpointLSN, newD.RedoLSN = 999999, 999000
	for k := 1; ; k++ {
		m := vfs.NewMem()
		m.MkdirAll("/d", 0o755)
		m.SyncDir("/")
		if err := Write(m, "/d", oldD); err != nil {
			t.Fatal(err)
		}
		n := 0
		var snaps []*vfs.MemFS
		m.SetFaultHook(func(op vfs.Op, name string) error {
			n++
			if n == k {
				for s := int64(0); s < 4; s++ {
					snaps = append(snaps, m.Crash(vfs.CrashOptions{Seed: s, TornWrites: true}))
				}
			}
			return nil
		})
		if err := Write(m, "/d", newD); err != nil {
			t.Fatal(err)
		}
		m.SetFaultHook(nil)
		if snaps == nil {
			if k < 3 {
				t.Fatalf("only %d ops", n)
			}
			return
		}
		for _, s := range snaps {
			got, err := Read(s, "/d")
			if err != nil {
				t.Fatalf("crash at op %d: %v", k, err)
			}
			if got.CheckpointLSN != oldD.CheckpointLSN && got.CheckpointLSN != newD.CheckpointLSN {
				t.Fatalf("crash at op %d: unexpected %+v", k, got)
			}
		}
	}
}
