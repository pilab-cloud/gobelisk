package recording

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func readWAV(t *testing.T, path string) ([]byte, [2]uint32) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(data) < wavHeaderSize {
		t.Fatalf("%s is shorter than a WAV header", path)
	}
	return data, [2]uint32{
		binary.LittleEndian.Uint32(data[4:]),  // RIFF size
		binary.LittleEndian.Uint32(data[40:]), // data size
	}
}

func TestWriterProducesReadableWAV(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "call.wav")

	w, err := Create(path)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	samples := []int16{0, 1000, -1000, 32767, -32768}
	if err := w.Write(samples); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, sizes := readWAV(t, path)
	if dataLen := len(data) - wavHeaderSize; int(sizes[1]) != dataLen {
		t.Errorf("data size field = %d, want %d", sizes[1], dataLen)
	}
	if want := uint32(36 + len(data) - wavHeaderSize); sizes[0] != want {
		t.Errorf("riff size = %d, want %d", sizes[0], want)
	}
	if string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		t.Errorf("bad WAV magic: %q", data[0:12])
	}
	for i, want := range samples {
		got := int16(binary.LittleEndian.Uint16(data[wavHeaderSize+2*i:]))
		if got != want {
			t.Errorf("sample %d = %d, want %d", i, got, want)
		}
	}

	// Writing after Close is an error, not a panic.
	if err := w.Write(samples); err == nil {
		t.Error("Write after Close = nil error")
	}
}

func TestRecorderWritesBothLegs(t *testing.T) {
	dir := t.TempDir()
	rec, err := New(dir, "call-1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec.Write("a", []int16{1, 2})
	rec.Write("b", []int16{3, 4})
	rec.Write("", []int16{5}) // unknown leg records nothing
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	aPath, bPath := rec.Paths()
	if filepath.Base(aPath) != "call-1-a.wav" || filepath.Base(bPath) != "call-1-b.wav" {
		t.Errorf("paths = %q, %q", aPath, bPath)
	}
	a, asz := readWAV(t, aPath)
	if got := int(asz[1]) / 2; got != 2 {
		t.Errorf("leg a samples = %d, want 2", got)
	}
	if int16(binary.LittleEndian.Uint16(a[wavHeaderSize:])) != 1 {
		t.Errorf("leg a first sample wrong")
	}
	_, bsz := readWAV(t, bPath)
	if got := int(bsz[1]) / 2; got != 2 {
		t.Errorf("leg b samples = %d, want 2", got)
	}
}

func TestNewRejectsEmptyCallID(t *testing.T) {
	if _, err := New(t.TempDir(), ""); err == nil {
		t.Error("New with empty call id = nil error")
	}
}
