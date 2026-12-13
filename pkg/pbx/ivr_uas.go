package pbx

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/ivr"
	"github.com/devopshaven/gobelisk/pkg/media"
	"github.com/devopshaven/gobelisk/pkg/recording"
)

// handleIVRInvite terminates an INVITE directly inside Gobelisk's IVR engine
// when the menu is not mapped to an external extension (GOBELISK-28,
// GOBELISK-30, GOBELISK-55). Supports nested menu transitions, RTP RFC 2833
// and SIP INFO DTMF collection, PIN resolution against Pir2, recording, and
// B2BUA bridging to the chosen destination.
func (s *Server) handleIVRInvite(m sipMsg, menuName string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")

	menu, ok := s.ivr.Get(menuName)
	if !ok || menu == nil {
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	call, um, err := s.startUASCall(m, "menu:"+menuName, true)
	if err != nil {
		s.log.Warn().Err(err).Str("menu", menuName).Msg("cannot start IVR UAS")
		m.respond(buildResponse(req, 500, "Internal Server Error", nil, ""))
		return
	}

	s.uasWG.Add(1)
	defer s.uasWG.Done()

	defer s.ivr.EndSession(callID)

	const maxMenuHops = 10
	current := menu
	for hop := 0; hop < maxMenuHops; hop++ {
		if call.canceled() {
			um.closeAll()
			s.removeCall(callID)
			return
		}

		// Play menu prompt audio (if configured) concurrently with digit input.
		playCtx, playCancel := context.WithCancel(context.Background())
		samples := s.loadPromptPCM(current.AudioFile, current.Prompt, "")
		playPromptAsync(playCtx, um, samples, false)

		// Collect digits: if menu has PIN options or maxDigits > 1, collect a
		// multi-digit string ending with '#'; otherwise single digit.
		hasPIN := hasMenuPIN(current)
		maxDigits := current.MaxDigits
		if maxDigits == 0 {
			if hasPIN {
				maxDigits = 16
			} else {
				maxDigits = 1
			}
		}
		timeout := time.Duration(current.TimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = 10 * time.Second
		}

		digits, gotInput := s.readDigits(call, maxDigits, timeout)
		playCancel()

		if call.canceled() {
			um.closeAll()
			s.removeCall(callID)
			return
		}

		action := ""
		if !gotInput || digits == "" {
			action = current.TimeoutAction
		} else if hasPIN {
			if opt, ok := current.Options["pin:"+digits]; ok {
				action = opt
			} else if opt, ok := current.Options[digits]; ok {
				action = opt
			} else if s.meetingClient != nil {
				// Dynamic Pir2 meeting PIN resolution (GOBELISK-55).
				if resolved, err := s.meetingClient.ResolveCallableMeeting(digits); err == nil && resolved != nil {
					call.MeetingID = resolved.MeetingID
					call.SessionID = resolved.MeetingSessionID
					if resolved.MeetingID != "" {
						action = "meeting " + resolved.MeetingID
					}
				}
			}
			if action == "" {
				action = current.InvalidAction
			}
		} else {
			if opt, ok := current.Options[digits]; ok {
				action = opt
			} else {
				action = current.InvalidAction
			}
		}

		if action == "" {
			continue
		}

		fields := strings.Fields(action)
		switch fields[0] {
		case "repeat":
			continue
		case "hangup":
			um.closeAll()
			s.hangupUAS(req, call)
			s.removeCall(callID)
			return
		case "menu":
			if len(fields) > 1 {
				if nextMenu, ok := s.ivr.Get(fields[1]); ok && nextMenu != nil {
					current = nextMenu
					continue
				}
			}
			um.closeAll()
			s.hangupUAS(req, call)
			s.removeCall(callID)
			return
		case "record":
			dir := current.RecordDir
			if rest := strings.TrimSpace(strings.TrimPrefix(action, "record")); rest != "" {
				dir = strings.Trim(rest, "\"'")
			}
			if dir == "" {
				dir = "recordings/ivr"
			}
			s.recordIVRAudio(call, um, dir)
			um.closeAll()
			s.hangupUAS(req, call)
			s.removeCall(callID)
			return
		default:
			// Target such as "ext 100", "100", "meeting room1", "ringgroup sales",
			// "queue support": resolve via dialplan target syntax and bridge!
			dest := action
			if fields[0] == "ext" && len(fields) > 1 {
				dest = fields[1]
			} else if fields[0] == "meeting" && len(fields) > 1 {
				dest = "meeting:" + fields[1]
			}
			if s.bridgeUASCall(m, call, um, dest) {
				return
			}
			um.closeAll()
			s.hangupUAS(req, call)
			s.removeCall(callID)
			return
		}
	}

	um.closeAll()
	s.hangupUAS(req, call)
	s.removeCall(callID)
}

func hasMenuPIN(m *ivr.Menu) bool {
	for k := range m.Options {
		if strings.HasPrefix(k, "pin:") {
			return true
		}
	}
	return false
}

// recordIVRAudio captures caller audio after a beep and writes a WAV file
// (GOBELISK-30).
func (s *Server) recordIVRAudio(call *Call, um *uasMedia, dir string) string {
	if um == nil || um.sess == nil {
		return ""
	}
	recCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-call.cancelCh:
			cancel()
		case <-s.doneCh:
			cancel()
		case <-recCtx.Done():
		}
	}()

	_ = um.sess.PlayPCM(recCtx, media.BeepPCM(), false)
	pcm := um.sess.Record(recCtx, 30*time.Second, stopOnPound(recCtx, call.dtmfCh))
	if len(pcm) == 0 {
		return ""
	}
	path := filepath.Join(dir, fmt.Sprintf("ivr-%s-%d.wav", sanitizeFilename(call.CallID), time.Now().UnixNano()))
	w, err := recording.Create(path)
	if err != nil {
		s.log.Warn().Err(err).Str("path", path).Msg("cannot create IVR recording")
		return ""
	}
	_ = w.Write(pcm)
	_ = w.Close()
	s.log.Info().Str("callID", call.CallID).Str("path", path).Int("samples", len(pcm)).Msg("IVR recording saved")
	return path
}

func sanitizeFilename(s string) string {
	repl := strings.NewReplacer("/", "_", "\\", "_", "..", "_", ":", "_")
	return repl.Replace(s)
}
