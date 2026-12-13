// Package voicemail stores per-extension voicemail messages, custom greetings,
// MWI state counts, retention pruning, and MIME email notifications with optional
// WAV attachments (GOBELISK-31 .. GOBELISK-36).
package voicemail

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/smtp"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/devopshaven/gobelisk/pkg/recording"
)

// Message represents a stored voicemail message.
type Message struct {
	ID              string    `json:"id"`
	From            string    `json:"from"`
	To              string    `json:"to"`
	AudioPath       string    `json:"audio_path,omitempty"`
	Transcript      string    `json:"transcript,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	DurationSeconds int       `json:"duration_seconds,omitempty"`
	Read            bool      `json:"read"`
}

// Store persists voicemails and personal greetings on disk safely across
// concurrent SIP transactions.
type Store struct {
	mu  sync.RWMutex
	Dir string
}

// NewStore creates a voicemail store rooted at dir (default "voicemail").
func NewStore(dir string) *Store {
	if strings.TrimSpace(dir) == "" {
		dir = "voicemail"
	}
	_ = os.MkdirAll(dir, 0755)
	return &Store{Dir: dir}
}

func sanitize(v string) string {
	repl := strings.NewReplacer("/", "_", "\\", "_", "..", "_", ":", "_")
	v = repl.Replace(strings.TrimSpace(v))
	if v == "" || v == "." {
		return "_default"
	}
	return v
}

// MailboxDir returns the directory for mailbox's messages and greeting.
func (s *Store) MailboxDir(mailbox string) string {
	if strings.TrimSpace(mailbox) == "" {
		return s.Dir
	}
	return filepath.Join(s.Dir, sanitize(mailbox))
}

func (s *Store) metaPath(mailbox, id string) string {
	return filepath.Join(s.MailboxDir(mailbox), sanitize(id)+".json")
}

// SaveAudio writes mono 8 kHz 16-bit PCM samples as a WAV file inside mailbox.
func (s *Store) SaveAudio(mailbox, msgID string, pcm []int16) (string, error) {
	if msgID == "" {
		msgID = fmt.Sprintf("vm-%d", time.Now().UnixNano())
	}
	dir := s.MailboxDir(mailbox)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, sanitize(msgID)+".wav")
	w, err := recording.Create(path)
	if err != nil {
		return "", err
	}
	if err := w.Write(pcm); err != nil {
		_ = w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return path, nil
}

// Save stores or updates a voicemail message's JSON metadata.
func (s *Store) Save(msg *Message) error {
	if msg == nil {
		return fmt.Errorf("voicemail: nil message")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg.ID == "" {
		msg.ID = fmt.Sprintf("vm-%d", time.Now().UnixNano())
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	}
	dir := s.MailboxDir(msg.To)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(msg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.metaPath(msg.To, msg.ID), raw, 0644)
}

// List returns all messages for mailbox ordered oldest-first.
func (s *Store) List(mailbox string) ([]*Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listLocked(mailbox)
}

func (s *Store) listLocked(mailbox string) ([]*Message, error) {
	dir := s.MailboxDir(mailbox)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Message
	for _, ent := range entries {
		if ent.IsDir() || filepath.Ext(ent.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			continue
		}
		var m Message
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		out = append(out, &m)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Get loads a single message by mailbox and id.
func (s *Store) Get(mailbox, id string) (*Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, err := os.ReadFile(s.metaPath(mailbox, id))
	if err != nil {
		return nil, err
	}
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// MarkRead marks a message as listened to (read) for MWI accounting.
func (s *Store) MarkRead(mailbox, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.metaPath(mailbox, id)
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	if m.Read {
		return nil
	}
	m.Read = true
	updated, err := json.MarshalIndent(&m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, updated, 0644)
}

// Delete removes a message and its associated WAV file.
func (s *Store) Delete(mailbox, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.metaPath(mailbox, id)
	if raw, err := os.ReadFile(p); err == nil {
		var m Message
		if json.Unmarshal(raw, &m) == nil && m.AudioPath != "" {
			_ = os.Remove(m.AudioPath)
		}
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Counts returns (unread, read) message counts for MWI reporting.
func (s *Store) Counts(mailbox string) (unread, read int, err error) {
	msgs, err := s.List(mailbox)
	if err != nil {
		return 0, 0, err
	}
	for _, m := range msgs {
		if m.Read {
			read++
		} else {
			unread++
		}
	}
	return unread, read, nil
}

// SaveGreeting writes a personal mailbox greeting WAV file.
func (s *Store) SaveGreeting(mailbox string, pcm []int16) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := s.MailboxDir(mailbox)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "greeting.wav")
	w, err := recording.Create(path)
	if err != nil {
		return "", err
	}
	if err := w.Write(pcm); err != nil {
		_ = w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return path, nil
}

// GreetingPath returns mailbox's recorded greeting path if present, else "".
func (s *Store) GreetingPath(mailbox string) string {
	path := filepath.Join(s.MailboxDir(mailbox), "greeting.wav")
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		return path
	}
	return ""
}

// Prune deletes messages older than maxAge across all mailboxes and returns the
// number of deleted messages. Zero or negative maxAge is a no-op.
func (s *Store) Prune(maxAge time.Duration) (int, error) {
	if maxAge <= 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().UTC().Add(-maxAge)
	deleted := 0
	err := filepath.WalkDir(s.Dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || filepath.Ext(d.Name()) != ".json" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		var m Message
		if err := json.Unmarshal(raw, &m); err != nil || m.CreatedAt.IsZero() {
			return nil
		}
		if m.CreatedAt.Before(cutoff) {
			if m.AudioPath != "" {
				_ = os.Remove(m.AudioPath)
			}
			if os.Remove(path) == nil {
				deleted++
			}
		}
		return nil
	})
	if os.IsNotExist(err) {
		return deleted, nil
	}
	return deleted, err
}

// BuildMIMEEmail constructs a plain-text or multipart/mixed email with an
// optional WAV attachment.
func BuildMIMEEmail(from, to, subject, body, attachPath string) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("To: " + to + "\r\n")
	buf.WriteString("From: " + from + "\r\n")
	buf.WriteString("Subject: " + subject + "\r\n")
	buf.WriteString("MIME-Version: 1.0\r\n")

	if attachPath == "" {
		buf.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
		buf.WriteString(body + "\r\n")
		return buf.Bytes(), nil
	}

	raw, err := os.ReadFile(attachPath)
	if err != nil {
		return nil, err
	}
	const boundary = "gobelisk-vm-boundary"
	buf.WriteString("Content-Type: multipart/mixed; boundary=\"" + boundary + "\"\r\n\r\n")
	buf.WriteString("--" + boundary + "\r\n")
	buf.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
	buf.WriteString(body + "\r\n\r\n")
	buf.WriteString("--" + boundary + "\r\n")
	name := filepath.Base(attachPath)
	buf.WriteString("Content-Type: audio/wav; name=\"" + name + "\"\r\n")
	buf.WriteString("Content-Transfer-Encoding: base64\r\n")
	buf.WriteString("Content-Disposition: attachment; filename=\"" + name + "\"\r\n\r\n")
	encoded := base64.StdEncoding.EncodeToString(raw)
	for i := 0; i < len(encoded); i += 76 {
		end := i + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		buf.WriteString(encoded[i:end] + "\r\n")
	}
	buf.WriteString("--" + boundary + "--\r\n")
	return buf.Bytes(), nil
}

// SendEmail sends a plain-text voicemail notification via SMTP.
func SendEmail(smtpHost, smtpPort, from, to, subject, body string) error {
	return SendEmailWithAttachment(smtpHost, smtpPort, from, to, subject, body, "")
}

// SendEmailWithAttachment sends a voicemail notification email with an
// optional WAV attachment over SMTP.
func SendEmailWithAttachment(smtpHost, smtpPort, from, to, subject, body, attachPath string) error {
	if smtpPort == "" {
		smtpPort = "25"
	}
	msg, err := BuildMIMEEmail(from, to, subject, body, attachPath)
	if err != nil {
		return err
	}
	return smtp.SendMail(smtpHost+":"+smtpPort, nil, from, []string{to}, msg)
}
