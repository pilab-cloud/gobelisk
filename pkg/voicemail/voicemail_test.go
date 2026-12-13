package voicemail

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestStoreLifecycleCountsGreetingAndPrune(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	audioPath, err := store.SaveAudio("101", "m1", []int16{100, -100, 200})
	if err != nil {
		t.Fatalf("SaveAudio: %v", err)
	}
	if _, err := os.Stat(audioPath); err != nil {
		t.Fatalf("missing wav: %v", err)
	}

	now := time.Now().UTC()
	if err := store.Save(&Message{
		ID:        "m1",
		From:      "102",
		To:        "101",
		AudioPath: audioPath,
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("Save m1: %v", err)
	}
	if err := store.Save(&Message{
		ID:        "m2-old",
		From:      "103",
		To:        "101",
		CreatedAt: now.Add(-10 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("Save m2: %v", err)
	}

	unread, read, err := store.Counts("101")
	if err != nil || unread != 2 || read != 0 {
		t.Fatalf("Counts = (%d, %d, %v), want (2, 0, nil)", unread, read, err)
	}

	if err := store.MarkRead("101", "m1"); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	unread, read, _ = store.Counts("101")
	if unread != 1 || read != 1 {
		t.Fatalf("after MarkRead: Counts = (%d, %d), want (1, 1)", unread, read)
	}

	gPath, err := store.SaveGreeting("101", []int16{1, 2, 3, 4})
	if err != nil {
		t.Fatalf("SaveGreeting: %v", err)
	}
	if got := store.GreetingPath("101"); got != gPath {
		t.Fatalf("GreetingPath = %q, want %q", got, gPath)
	}

	pruned, err := store.Prune(7 * 24 * time.Hour)
	if err != nil || pruned != 1 {
		t.Fatalf("Prune = (%d, %v), want (1, nil)", pruned, err)
	}
	msgs, _ := store.List("101")
	if len(msgs) != 1 || msgs[0].ID != "m1" {
		t.Fatalf("remaining msgs = %+v, want [m1]", msgs)
	}

	if err := store.Delete("101", "m1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(audioPath); !os.IsNotExist(err) {
		t.Fatalf("expected deleted WAV, stat err=%v", err)
	}
}

func TestBuildMIMEEmailWithAttachment(t *testing.T) {
	store := NewStore(t.TempDir())
	wav, err := store.SaveAudio("101", "msg", []int16{500, -500})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := BuildMIMEEmail("pbx@example.com", "user@example.com", "New Voicemail", "From 102", wav)
	if err != nil {
		t.Fatalf("BuildMIMEEmail: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"Content-Type: multipart/mixed",
		"Content-Type: audio/wav; name=\"msg.wav\"",
		"Content-Transfer-Encoding: base64",
		"From 102",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("MIME email missing %q:\n%s", want, text)
		}
	}
}
