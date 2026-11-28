// Package recording writes call audio to disk. The relay hands it decoded
// 16-bit PCM per leg, so a call produces one mono WAV file per direction;
// files can be mixed later without losing either party when both talk.
package recording

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// SampleRate is the rate of G.711 audio the relay decodes.
const SampleRate = 8000

// wavHeaderSize is the fixed 16-bit mono PCM header.
const wavHeaderSize = 44

// Writer streams mono 16-bit PCM into a WAV file. The header sizes are patched
// on Close, so a crash leaves a file whose data is still readable up to the
// last flushed block.
type Writer struct {
	mu      sync.Mutex
	f       *os.File
	dataLen uint32
	closed  bool
}

// Create opens path for writing and emits the WAV header.
func Create(path string) (*Writer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(header(0)); err != nil {
		f.Close()
		return nil, err
	}
	return &Writer{f: f}, nil
}

// Write appends PCM samples.
func (w *Writer) Write(samples []int16) error {
	if len(samples) == 0 {
		return nil
	}
	buf := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(buf[2*i:], uint16(s))
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return fmt.Errorf("recording writer is closed")
	}
	if _, err := w.f.Write(buf); err != nil {
		return err
	}
	w.dataLen += uint32(len(buf))
	return nil
}

// Close patches the RIFF and data sizes and closes the file.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true

	if _, err := w.f.Seek(4, 0); err != nil {
		w.f.Close()
		return err
	}
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], 36+w.dataLen)
	if _, err := w.f.Write(size[:]); err != nil {
		w.f.Close()
		return err
	}
	if _, err := w.f.Seek(40, 0); err != nil {
		w.f.Close()
		return err
	}
	binary.LittleEndian.PutUint32(size[:], w.dataLen)
	if _, err := w.f.Write(size[:]); err != nil {
		w.f.Close()
		return err
	}
	return w.f.Close()
}

func header(dataLen uint32) []byte {
	b := make([]byte, wavHeaderSize)
	copy(b[0:], "RIFF")
	binary.LittleEndian.PutUint32(b[4:], 36+dataLen)
	copy(b[8:], "WAVE")
	copy(b[12:], "fmt ")
	binary.LittleEndian.PutUint32(b[16:], 16) // PCM chunk size
	binary.LittleEndian.PutUint16(b[20:], 1)  // format: PCM
	binary.LittleEndian.PutUint16(b[22:], 1)  // channels
	binary.LittleEndian.PutUint32(b[24:], SampleRate)
	binary.LittleEndian.PutUint32(b[28:], SampleRate*2) // byte rate
	binary.LittleEndian.PutUint16(b[32:], 2)            // block align
	binary.LittleEndian.PutUint16(b[34:], 16)           // bits per sample
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], dataLen)
	return b
}

// Recorder is a media.MediaTap that writes one WAV file per leg.
type Recorder struct {
	CallID string
	a, b   *Writer
}

// New starts recording a call into dir: <callID>-a.wav and <callID>-b.wav.
func New(dir, callID string) (*Recorder, error) {
	if callID == "" {
		return nil, fmt.Errorf("recording needs a call id")
	}
	if dir == "" {
		dir = "recordings"
	}
	aPath := filepath.Join(dir, callID+"-a.wav")
	bPath := filepath.Join(dir, callID+"-b.wav")

	a, err := Create(aPath)
	if err != nil {
		return nil, err
	}
	b, err := Create(bPath)
	if err != nil {
		a.Close()
		os.Remove(aPath)
		return nil, err
	}
	return &Recorder{CallID: callID, a: a, b: b}, nil
}

// Write satisfies media.MediaTap.
func (r *Recorder) Write(leg string, samples []int16) {
	if r == nil {
		return
	}
	var w *Writer
	switch leg {
	case "a":
		w = r.a
	case "b":
		w = r.b
	default:
		return
	}
	if w != nil {
		_ = w.Write(samples)
	}
}

// Close finalises both files.
func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	errA := r.a.Close()
	errB := r.b.Close()
	if errA != nil {
		return errA
	}
	return errB
}

// Paths returns the two files written for the call.
func (r *Recorder) Paths() (a, b string) {
	if r == nil {
		return "", ""
	}
	return r.a.f.Name(), r.b.f.Name()
}
