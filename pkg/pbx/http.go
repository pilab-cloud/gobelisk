package pbx

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) recordingDir() string {
	if cfg := s.config(); cfg != nil && cfg.Recording.Dir != "" {
		return cfg.Recording.Dir
	}
	return "recordings"
}

// handleRecording lists or serves a recording. Path traversal is refused.
func (s *Server) handleRecording(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/recordings/")
	if name == "" {
		s.listRecordings(w)
		return
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || !strings.HasSuffix(name, ".wav") {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.recordingDir(), name)
	if _, err := os.Stat(path); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	http.ServeFile(w, r, path)
}

func (s *Server) listRecordings(w http.ResponseWriter) {
	entries, err := os.ReadDir(s.recordingDir())
	if err != nil {
		if os.IsNotExist(err) {
			// No recordings yet: an empty list, not an error.
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".wav") {
			names = append(names, e.Name())
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, n := range names {
		fmt.Fprintln(w, n)
	}
}
