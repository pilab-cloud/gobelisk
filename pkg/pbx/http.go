package pbx

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// StartHTTP serves the JSON-RPC management endpoint and recording downloads.
// It complements gRPC with a surface a browser or script can use directly:
//
//	POST /rpc                     JSON-RPC (status, config.get, queues.stats, ...)
//	GET  /recordings/             list recorded files
//	GET  /recordings/<name>.wav   download one recording
func (s *Server) StartHTTP() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", s.handleRPC)
	mux.HandleFunc("/recordings/", s.handleRecording)
	s.log.Info().Msgf("management http server listening on :%d", s.httpPort)
	return http.ListenAndServe(fmt.Sprintf(":%d", s.httpPort), mux)
}

func (s *Server) recordingDir() string {
	if s.cfg != nil && s.cfg.Recording.Dir != "" {
		return s.cfg.Recording.Dir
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
