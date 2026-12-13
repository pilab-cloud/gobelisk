package pbx

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/cdr"
	"github.com/devopshaven/gobelisk/pkg/config"
)

func (s *Server) recordingDir() string {
	if cfg := s.config(); cfg != nil && cfg.Recording.Dir != "" {
		return cfg.Recording.Dir
	}
	return "recordings"
}

func (s *Server) registerHTTPRoutes(mux *http.ServeMux) {
	mux.Handle("/recordings/", http.HandlerFunc(s.handleRecording))
	mux.HandleFunc("/provision/", s.handleProvision)

	mux.HandleFunc("/api/v1/status", s.withAPIAuth(s.handleAPIStatus))
	mux.HandleFunc("/api/v1/calls", s.withAPIAuth(s.handleAPICalls))
	mux.HandleFunc("/api/v1/extensions", s.withAPIAuth(s.handleAPIExtensions))
	mux.HandleFunc("/api/v1/extensions/", s.withAPIAuth(s.handleAPIExtensionByID))
	mux.HandleFunc("/api/v1/queues", s.withAPIAuth(s.handleAPIQueues))
	mux.HandleFunc("/api/v1/rooms", s.withAPIAuth(s.handleAPIRooms))
	mux.HandleFunc("/api/v1/rooms/", s.withAPIAuth(s.handleAPIRoomAction))
	mux.HandleFunc("/api/v1/voicemail/", s.withAPIAuth(s.handleAPIVoicemail))
	mux.HandleFunc("/api/v1/cdr", s.withAPIAuth(s.handleAPICDR))
	mux.HandleFunc("/api/v1/reload", s.withAPIAuth(s.handleAPIReload))
}

func (s *Server) withAPIAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token := s.bearerToken(); token != "" {
			if r.Header.Get("Authorization") != "Bearer "+token {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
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

type provisionAccountXML struct {
	Extension       string `xml:"extension"`
	DisplayName     string `xml:"display_name"`
	SIPServer       string `xml:"sip_server"`
	SIPPort         int    `xml:"sip_port"`
	AuthUser        string `xml:"auth_user"`
	AuthPassword    string `xml:"auth_password"`
	Transport       string `xml:"transport"`
	VoicemailNumber string `xml:"voicemail_number,omitempty"`
}

type provisionDocXML struct {
	XMLName xml.Name            `xml:"provision"`
	Account provisionAccountXML `xml:"account"`
}

// handleProvision serves XML SIP device provisioning profiles at
// /provision/{ext}.xml when provisioning.enabled is true (GOBELISK-27).
func (s *Server) handleProvision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.config()
	if cfg == nil || !cfg.Provisioning.Enabled {
		http.NotFound(w, r)
		return
	}
	if tok := cfg.Provisioning.AuthToken; tok != "" {
		gotBearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		gotQuery := r.URL.Query().Get("token")
		if gotBearer != tok && gotQuery != tok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	ext := strings.TrimPrefix(r.URL.Path, "/provision/")
	ext = strings.TrimSuffix(ext, ".xml")
	ext = strings.Trim(ext, "/")
	if ext == "" || strings.ContainsAny(ext, `/\`) {
		http.NotFound(w, r)
		return
	}

	s.cfgMu.Lock()
	pw, ok := cfg.Auth.Users[ext]
	s.cfgMu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}

	host := cfg.Provisioning.ServerHost
	if host == "" {
		host = s.host
	}
	port := cfg.Provisioning.SIPPort
	if port <= 0 {
		port = s.port
	}
	vmCode := cfg.Features.FeatureCodes.VoicemailCheck
	if vmCode == "" {
		vmCode = "*97"
	}

	doc := provisionDocXML{
		Account: provisionAccountXML{
			Extension:       ext,
			DisplayName:     "Ext " + ext,
			SIPServer:       host,
			SIPPort:         port,
			AuthUser:        ext,
			AuthPassword:    pw,
			Transport:       "UDP",
			VoicemailNumber: vmCode,
		},
	}
	out, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(out)
}

func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.callMu.Lock()
	activeCalls := len(s.calls)
	s.callMu.Unlock()
	s.regMu.Lock()
	regCount := len(s.regs)
	s.regMu.Unlock()
	uptime := int64(0)
	if !s.startTime.IsZero() {
		uptime = int64(time.Since(s.startTime).Seconds())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"host":                  s.host,
		"port":                  s.port,
		"rpc_port":              s.rpcPort,
		"active_calls":          activeCalls,
		"registered_extensions": regCount,
		"uptime_seconds":        uptime,
	})
}

func (s *Server) handleAPICalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	type callView struct {
		CallID    string    `json:"call_id"`
		From      string    `json:"from"`
		To        string    `json:"to"`
		CallerExt string    `json:"caller_ext"`
		CalleeExt string    `json:"callee_ext"`
		Answered  bool      `json:"answered"`
		Virtual   bool      `json:"virtual"`
		StartTime time.Time `json:"start_time"`
	}
	s.callMu.Lock()
	out := make([]callView, 0, len(s.calls))
	for _, c := range s.calls {
		out = append(out, callView{
			CallID:    c.CallID,
			From:      c.From,
			To:        c.To,
			CallerExt: c.CallerExt,
			CalleeExt: c.CalleeExt,
			Answered:  c.Answered,
			Virtual:   c.Virtual,
			StartTime: c.StartTime,
		})
	}
	s.callMu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAPIExtensions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.config()
		s.regMu.Lock()
		regs := make(map[string]Registration, len(s.regs))
		for k, v := range s.regs {
			if v != nil {
				regs[k] = *v
			}
		}
		s.regMu.Unlock()

		seen := make(map[string]bool)
		type extView struct {
			Extension   string     `json:"extension"`
			Registered  bool       `json:"registered"`
			Contact     string     `json:"contact,omitempty"`
			Expires     *time.Time `json:"expires,omitempty"`
			DND         bool       `json:"dnd"`
			CallWaiting bool       `json:"call_waiting"`
		}
		var out []extView
		if cfg != nil {
			for ext := range cfg.Auth.Users {
				seen[ext] = true
				reg, ok := regs[ext]
				ev := extView{
					Extension:   ext,
					Registered:  ok,
					DND:         s.dndEnabled(ext),
					CallWaiting: s.callWaitingEnabled(ext),
				}
				if ok {
					ev.Contact = reg.ContactURI
					exp := reg.Expires
					ev.Expires = &exp
				}
				out = append(out, ev)
			}
		}
		for ext, reg := range regs {
			if seen[ext] {
				continue
			}
			exp := reg.Expires
			out = append(out, extView{
				Extension:   ext,
				Registered:  true,
				Contact:     reg.ContactURI,
				Expires:     &exp,
				DND:         s.dndEnabled(ext),
				CallWaiting: s.callWaitingEnabled(ext),
			})
		}
		writeJSON(w, http.StatusOK, out)

	case http.MethodPost:
		var body struct {
			Extension string `json:"extension"`
			Password  string `json:"password"`
			Contact   string `json:"contact"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Extension == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "extension is required"})
			return
		}
		if body.Password != "" {
			s.cfgMu.Lock()
			cfg := s.config()
			if cfg.Auth.Users == nil {
				cfg.Auth.Users = make(map[string]string)
			}
			cfg.Auth.Users[body.Extension] = body.Password
			s.cfgMu.Unlock()
		}
		if body.Contact != "" {
			s.regMu.Lock()
			s.regs[body.Extension] = &Registration{
				Ext:        body.Extension,
				ContactURI: body.Contact,
				Expires:    time.Now().Add(365 * 24 * time.Hour),
			}
			s.regMu.Unlock()
		}
		writeJSON(w, http.StatusCreated, map[string]string{"status": "ok", "extension": body.Extension})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (s *Server) handleAPIExtensionByID(w http.ResponseWriter, r *http.Request) {
	ext := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/extensions/"), "/")
	if ext == "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		reg := s.getReg(ext)
		cfg := s.config()
		_, hasUser := cfg.Auth.Users[ext]
		if reg == nil && !hasUser {
			http.NotFound(w, r)
			return
		}
		res := map[string]any{
			"extension":    ext,
			"registered":   reg != nil,
			"dnd":          s.dndEnabled(ext),
			"call_waiting": s.callWaitingEnabled(ext),
		}
		if reg != nil {
			res["contact"] = reg.ContactURI
			res["expires"] = reg.Expires
		}
		writeJSON(w, http.StatusOK, res)
	case http.MethodDelete:
		s.regMu.Lock()
		delete(s.regs, ext)
		s.regMu.Unlock()
		s.cfgMu.Lock()
		if cfg := s.config(); cfg != nil {
			delete(cfg.Auth.Users, ext)
		}
		s.cfgMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (s *Server) handleAPIQueues(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := s.config()
	type qView struct {
		Name       string   `json:"name"`
		Strategy   string   `json:"strategy"`
		Members    []string `json:"members"`
		Offered    uint64   `json:"offered"`
		Answered   uint64   `json:"answered"`
		Overflowed uint64   `json:"overflowed"`
		Abandoned  uint64   `json:"abandoned"`
		MaxWaitMS  uint64   `json:"max_wait_ms"`
	}
	snaps := s.queueStats.snapshot()
	var out []qView
	if cfg != nil {
		for _, q := range cfg.Queues {
			st := snaps[q.Name]
			out = append(out, qView{
				Name:       q.Name,
				Strategy:   q.Strategy,
				Members:    q.Members,
				Offered:    st.Offered,
				Answered:   st.Answered,
				Overflowed: st.Overflowed,
				Abandoned:  st.Abandoned,
				MaxWaitMS:  st.MaxWaitMS,
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAPIRooms(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	type roomView struct {
		Name    string `json:"name"`
		Locked  bool   `json:"locked"`
		Members any    `json:"members"`
	}
	names := s.rooms.List()
	out := make([]roomView, 0, len(names))
	for _, n := range names {
		out = append(out, roomView{
			Name:    n,
			Locked:  s.rooms.IsLocked(n),
			Members: s.rooms.MemberStates(n),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAPIRoomAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/rooms/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) < 2 || r.Method != http.MethodPost {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected POST /api/v1/rooms/{name}/{mute|unmute|kick|lock|unlock}"})
		return
	}
	room, action := parts[0], parts[1]
	var body struct {
		Participant string `json:"participant"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	switch action {
	case "mute", "unmute":
		if body.Participant == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "participant is required"})
			return
		}
		if !s.ConferenceMute(room, body.Participant, action == "mute") {
			http.NotFound(w, r)
			return
		}
	case "kick":
		if body.Participant == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "participant is required"})
			return
		}
		if !s.ConferenceKick(room, body.Participant) {
			http.NotFound(w, r)
			return
		}
	case "lock", "unlock":
		s.ConferenceLock(room, action == "lock")
	default:
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "room": room, "action": action})
}

func (s *Server) handleAPIVoicemail(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/voicemail/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	ext := parts[0]
	st := s.voicemailStore()
	if len(parts) == 1 && r.Method == http.MethodGet {
		msgs, err := st.List(ext)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, msgs)
		return
	}
	if len(parts) == 2 && r.Method == http.MethodDelete {
		if err := st.Delete(ext, parts[1]); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		go s.notifyMWI(ext)
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
}

func (s *Server) handleAPICDR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := s.config()
	if cfg == nil || !strings.EqualFold(cfg.CDR.Exporter, "csv") || cfg.CDR.Path == "" {
		writeJSON(w, http.StatusOK, []cdr.Record{})
		return
	}
	f, err := os.Open(cfg.CDR.Path)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, []cdr.Record{})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer f.Close()
	recs, err := cdr.ReadCSV(f)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	fromFilter := r.URL.Query().Get("from")
	toFilter := r.URL.Query().Get("to")
	statusFilter := r.URL.Query().Get("status")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	var out []cdr.Record
	for _, rec := range recs {
		if fromFilter != "" && rec.From != fromFilter {
			continue
		}
		if toFilter != "" && rec.To != toFilter {
			continue
		}
		if statusFilter != "" && !strings.EqualFold(string(rec.Status), statusFilter) {
			continue
		}
		out = append(out, rec)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	if out == nil {
		out = []cdr.Record{}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAPIReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if s.configPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no config file configured"})
		return
	}
	c, err := config.Load(s.configPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := s.applyConfig(c); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.auditEvent("config_reloaded", "api", r.RemoteAddr, s.configPath)
	writeJSON(w, http.StatusOK, map[string]string{"status": "reloaded"})
}
