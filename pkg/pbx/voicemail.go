package pbx

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/media"
	"github.com/devopshaven/gobelisk/pkg/speech"
	"github.com/devopshaven/gobelisk/pkg/voicemail"
)

func (s *Server) voicemailConfig() config.VoicemailConfig {
	if cfg := s.config(); cfg != nil {
		return cfg.Voicemail
	}
	return config.VoicemailConfig{}
}

func (s *Server) voicemailStore() *voicemail.Store {
	vmCfg := s.voicemailConfig()
	dir := strings.TrimSpace(vmCfg.Dir)
	if dir == "" {
		dir = "voicemail"
	}
	s.vmMu.Lock()
	defer s.vmMu.Unlock()
	if s.vmStore == nil || s.vmStore.Dir != dir {
		s.vmStore = voicemail.NewStore(dir)
		if vmCfg.RetentionDays > 0 {
			maxAge := time.Duration(vmCfg.RetentionDays) * 24 * time.Hour
			go func(st *voicemail.Store, age time.Duration) {
				if n, err := st.Prune(age); err == nil && n > 0 {
					s.log.Info().Int("deleted", n).Msg("pruned expired voicemails")
				}
			}(s.vmStore, maxAge)
		}
	}
	return s.vmStore
}

func (s *Server) hasVoicemailBox(ext string) bool {
	vmCfg := s.voicemailConfig()
	if !vmCfg.Enabled || ext == "" {
		return false
	}
	if vmCfg.MailboxEmails[ext] != "" || vmCfg.MailboxPINs[ext] != "" || vmCfg.Greetings[ext] != "" {
		return true
	}
	if cfg := s.config(); cfg != nil && cfg.Auth.Users[ext] != "" {
		return true
	}
	return false
}

// handleVoicemailDeposit answers a call to a mailbox, plays its personal or
// default greeting + beep, records caller RTP audio until '#' / hangup / max
// duration, optionally transcribes via SpeechEngine, notifies MWI, and sends
// email with WAV attachment if configured (GOBELISK-31 .. GOBELISK-36).
func (s *Server) handleVoicemailDeposit(m sipMsg, mailbox string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")
	mailbox = strings.TrimSpace(mailbox)
	if mailbox == "" {
		mailbox = userFromURI(req.Target)
	}
	if mailbox == "" {
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	call, um, err := s.startUASCall(m, "vm:"+mailbox, false)
	if err != nil {
		s.log.Warn().Err(err).Str("mailbox", mailbox).Msg("cannot start voicemail UAS")
		m.respond(buildResponse(req, 500, "Internal Server Error", nil, ""))
		return
	}
	s.uasWG.Add(1)
	defer s.uasWG.Done()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-call.cancelCh:
			cancel()
		case <-s.doneCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	vmCfg := s.voicemailConfig()
	store := s.voicemailStore()

	// Play configured greeting, recorded mailbox greeting, or TTS/tone fallback.
	if um.sess != nil {
		greetingFile := vmCfg.Greetings[mailbox]
		if greetingFile == "" {
			greetingFile = store.GreetingPath(mailbox)
		}
		greetingPCM := s.loadPromptPCM(greetingFile, "Please leave a message after the tone.", "")
		_ = um.sess.PlayPCM(ctx, greetingPCM, false)
		if ctx.Err() == nil {
			_ = um.sess.PlayPCM(ctx, media.BeepPCM(), false)
		}
	}

	var pcm []int16
	if um.sess != nil && ctx.Err() == nil {
		maxDur := time.Duration(vmCfg.MaxSeconds) * time.Second
		if maxDur <= 0 {
			maxDur = 120 * time.Second
		}
		pcm = um.sess.Record(ctx, maxDur, stopOnPound(ctx, call.dtmfCh))
	}

	if len(pcm) > 0 {
		msgID := fmt.Sprintf("vm-%d", time.Now().UnixNano())
		audioPath, err := store.SaveAudio(mailbox, msgID, pcm)
		if err != nil {
			s.log.Warn().Err(err).Str("mailbox", mailbox).Msg("failed to save voicemail WAV")
		} else {
			transcript := ""
			if s.speech != nil && (vmCfg.TranscribeText == nil || *vmCfg.TranscribeText) {
				if txt, err := s.speech.Transcribe(audioPath); err == nil {
					transcript = txt
				} else if err != speech.ErrUnavailable {
					s.log.Debug().Err(err).Str("mailbox", mailbox).Msg("voicemail transcription skipped")
				}
			}
			msg := &voicemail.Message{
				ID:              msgID,
				From:            userFromURI(getHeader(req, "From")),
				To:              mailbox,
				AudioPath:       audioPath,
				Transcript:      transcript,
				CreatedAt:       time.Now().UTC(),
				DurationSeconds: len(pcm) / media.SampleRate,
				Read:            false,
			}
			if err := store.Save(msg); err != nil {
				s.log.Warn().Err(err).Str("mailbox", mailbox).Msg("failed to save voicemail metadata")
			} else {
				s.log.Info().Str("mailbox", mailbox).Str("from", msg.From).Str("id", msg.ID).Msg("voicemail deposited")
				go s.notifyMWI(mailbox)
				go s.sendVoicemailEmail(mailbox, msg)
			}
		}
	}

	um.closeAll()
	if !call.canceled() {
		s.hangupUAS(req, call)
	}
	s.removeCall(callID)
}

// handleVoicemailCheck lets an authenticated extension listen to, repeat,
// delete, skip messages (keys 1..4) or record a personal greeting (key 5)
// over SIP/RTP DTMF (GOBELISK-32, GOBELISK-34).
func (s *Server) handleVoicemailCheck(m sipMsg, mailbox string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")
	mailbox = strings.TrimSpace(mailbox)
	if mailbox == "" {
		mailbox = userFromURI(getHeader(req, "From"))
	}
	if mailbox == "" {
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	call, um, err := s.startUASCall(m, "vmcheck:"+mailbox, false)
	if err != nil {
		s.log.Warn().Err(err).Str("mailbox", mailbox).Msg("cannot start voicemail check UAS")
		m.respond(buildResponse(req, 500, "Internal Server Error", nil, ""))
		return
	}
	s.uasWG.Add(1)
	defer s.uasWG.Done()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-call.cancelCh:
			cancel()
		case <-s.doneCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	vmCfg := s.voicemailConfig()
	store := s.voicemailStore()

	// Optional mailbox PIN challenge.
	if pin := vmCfg.MailboxPINs[mailbox]; pin != "" {
		authed := false
		for attempt := 0; attempt < 3 && !call.canceled(); attempt++ {
			if um.sess != nil {
				_ = um.sess.PlayPCM(ctx, s.loadPromptPCM("", "Please enter your voicemail PIN followed by pound.", ""), false)
			}
			digits, ok := s.readDigits(call, 16, 10*time.Second)
			if !ok {
				break
			}
			if digits == pin {
				authed = true
				break
			}
		}
		if !authed {
			um.closeAll()
			if !call.canceled() {
				s.hangupUAS(req, call)
			}
			s.removeCall(callID)
			return
		}
	}

	msgs, _ := store.List(mailbox)
	idx := 0
	for !call.canceled() {
		select {
		case <-s.doneCh:
			um.closeAll()
			s.removeCall(callID)
			return
		default:
		}

		if um.sess != nil {
			summary := fmt.Sprintf("You have %d messages. Press 1 to listen, 3 to delete, 5 to record greeting.", len(msgs))
			_ = um.sess.PlayPCM(ctx, s.loadPromptPCM("", summary, ""), false)
		}

		digit, ok := s.readDigits(call, 1, 15*time.Second)
		if !ok || digit == "" || digit == "*" {
			break
		}

		switch digit {
		case "1", "2":
			if len(msgs) == 0 {
				continue
			}
			if idx >= len(msgs) {
				idx = 0
			}
			cur := msgs[idx]
			if um.sess != nil && cur.AudioPath != "" {
				if pcm, err := media.LoadWAV8kPCM(cur.AudioPath); err == nil && len(pcm) > 0 {
					_ = um.sess.PlayPCM(ctx, pcm, false)
				}
			}
			if !cur.Read {
				if err := store.MarkRead(mailbox, cur.ID); err == nil {
					cur.Read = true
					go s.notifyMWI(mailbox)
				}
			}
		case "3":
			if len(msgs) > 0 && idx < len(msgs) {
				_ = store.Delete(mailbox, msgs[idx].ID)
				msgs, _ = store.List(mailbox)
				if idx >= len(msgs) && len(msgs) > 0 {
					idx = 0
				}
				go s.notifyMWI(mailbox)
			}
		case "4":
			if len(msgs) > 0 {
				idx = (idx + 1) % len(msgs)
			}
		case "5":
			if um.sess != nil {
				_ = um.sess.PlayPCM(ctx, media.BeepPCM(), false)
				gpcm := um.sess.Record(ctx, 15*time.Second, stopOnPound(ctx, call.dtmfCh))
				if len(gpcm) > 0 {
					if _, err := store.SaveGreeting(mailbox, gpcm); err != nil {
						s.log.Warn().Err(err).Str("mailbox", mailbox).Msg("failed to save voicemail greeting")
					}
				}
			}
		}
	}

	um.closeAll()
	if !call.canceled() {
		s.hangupUAS(req, call)
	}
	s.removeCall(callID)
}

// notifyMWI sends an RFC 3842 NOTIFY (Event: message-summary) to a registered
// mailbox owner reporting unread/read voicemail counts (GOBELISK-33).
func (s *Server) notifyMWI(ext string) {
	vmCfg := s.voicemailConfig()
	if !vmCfg.MWI() {
		return
	}
	reg := s.getReg(ext)
	if reg == nil || reg.Addr == nil {
		return
	}
	unread, read, err := s.voicemailStore().Counts(ext)
	if err != nil {
		return
	}
	waiting := "no"
	if unread > 0 {
		waiting = "yes"
	}
	body := fmt.Sprintf("Messages-Waiting: %s\r\nMessage-Account: sip:%s@%s\r\nVoice-Message: %d/%d (0/0)\r\n",
		waiting, ext, s.host, unread, read)

	target := fmt.Sprintf("sip:%s@%s", ext, reg.Addr.String())
	if reg.ContactURI != "" {
		c := strings.Trim(reg.ContactURI, "<>")
		if strings.HasPrefix(strings.ToLower(c), "sip:") {
			target = c
		}
	}
	branch := fmt.Sprintf("z9hG4bKmwi%d", time.Now().UnixNano())
	callID := fmt.Sprintf("mwi-%s-%d@%s", ext, time.Now().UnixNano(), s.host)
	tag := fmt.Sprintf("mwi%x", time.Now().UnixNano())
	msg := fmt.Sprintf("NOTIFY %s SIP/2.0\r\n"+
		"Via: SIP/2.0/UDP %s:%d;branch=%s\r\n"+
		"From: <sip:%s@%s:%d>;tag=%s\r\n"+
		"To: <sip:%s@%s>\r\n"+
		"Call-ID: %s\r\n"+
		"CSeq: 1 NOTIFY\r\n"+
		"Contact: <sip:%s:%d>\r\n"+
		"Event: message-summary\r\n"+
		"Subscription-State: active\r\n"+
		"Max-Forwards: 70\r\n"+
		"Content-Type: application/simple-message-summary\r\n"+
		"Content-Length: %d\r\n\r\n%s",
		target, s.host, s.port, branch, ext, s.host, s.port, tag,
		ext, s.host, callID, s.host, s.port, len(body), body)
	s.sendRaw(reg.Addr, msg)
}

func (s *Server) sendVoicemailEmail(mailbox string, msg *voicemail.Message) {
	vmCfg := s.voicemailConfig()
	if vmCfg.SMTPHost == "" || msg == nil {
		return
	}
	to := vmCfg.MailboxEmails[mailbox]
	if to == "" {
		return
	}
	from := vmCfg.FromEmail
	if from == "" {
		from = "gobelisk@" + s.host
	}
	attach := ""
	if vmCfg.AttachAudio == nil || *vmCfg.AttachAudio {
		if _, err := os.Stat(msg.AudioPath); err == nil {
			attach = msg.AudioPath
		}
	}
	subject := fmt.Sprintf("New voicemail from %s for %s", msg.From, mailbox)
	body := fmt.Sprintf("Mailbox: %s\nFrom: %s\nDuration: %ds\n", mailbox, msg.From, msg.DurationSeconds)
	if msg.Transcript != "" {
		body += "\nTranscript:\n" + msg.Transcript + "\n"
	}
	if err := voicemail.SendEmailWithAttachment(vmCfg.SMTPHost, vmCfg.SMTPPort, from, to, subject, body, attach); err != nil {
		s.log.Warn().Err(err).Str("mailbox", mailbox).Str("to", to).Msg("failed to send voicemail email")
	}
}

func stopOnPound(ctx context.Context, dtmfCh <-chan string) <-chan struct{} {
	stopCh := make(chan struct{})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case d, ok := <-dtmfCh:
				if !ok || strings.Contains(d, "#") {
					close(stopCh)
					return
				}
			}
		}
	}()
	return stopCh
}
