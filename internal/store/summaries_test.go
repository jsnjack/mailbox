package store

import (
	"context"
	"testing"

	"github.com/jsnjack/mailbox/internal/model"
)

func TestThreadSummary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	acc := seedAccount(t, s)

	// Absent summary: ok is false, no error.
	if fp, sum, ok, err := s.ThreadSummary(ctx, acc, "t1"); err != nil || ok || fp != "" || sum != "" {
		t.Fatalf("absent = (%q, %q, %v, %v), want empty/false/nil", fp, sum, ok, err)
	}

	if err := s.SetThreadSummary(ctx, acc, "t1", "t1|m1|m2", "• point one\n• point two"); err != nil {
		t.Fatalf("SetThreadSummary: %v", err)
	}
	fp, sum, ok, err := s.ThreadSummary(ctx, acc, "t1")
	if err != nil || !ok {
		t.Fatalf("ThreadSummary: ok=%v err=%v", ok, err)
	}
	if fp != "t1|m1|m2" || sum != "• point one\n• point two" {
		t.Fatalf("got (%q, %q), want fingerprint+summary", fp, sum)
	}

	// A new message changes the fingerprint; upsert replaces both.
	if err := s.SetThreadSummary(ctx, acc, "t1", "t1|m1|m2|m3", "• updated"); err != nil {
		t.Fatalf("SetThreadSummary update: %v", err)
	}
	fp, sum, _, err = s.ThreadSummary(ctx, acc, "t1")
	if err != nil {
		t.Fatalf("ThreadSummary after update: %v", err)
	}
	if fp != "t1|m1|m2|m3" || sum != "• updated" {
		t.Fatalf("after update got (%q, %q)", fp, sum)
	}
}

// TestDeleteMessageClearsAICaches verifies that deleting a message drops its
// persisted translation (by gmail_id) and its thread's summary (by thread_id),
// leaving no orphan rows.
func TestDeleteMessageClearsAICaches(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	acc := seedAccount(t, s)

	if _, err := s.UpsertMessage(ctx, model.Message{
		AccountID: acc, GmailID: "g1", ThreadID: "th1", Subject: "hi", Labels: []string{"INBOX"},
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	if err := s.SetTranslation(ctx, acc, "g1", "English", "<p>hi</p>"); err != nil {
		t.Fatalf("SetTranslation: %v", err)
	}
	if err := s.SetThreadSummary(ctx, acc, "th1", "th1|g1", "• summary"); err != nil {
		t.Fatalf("SetThreadSummary: %v", err)
	}

	if err := s.DeleteMessages(ctx, acc, []string{"g1"}); err != nil {
		t.Fatalf("DeleteMessages: %v", err)
	}

	tr, err := s.Translations(ctx, acc, []string{"g1"}, "English")
	if err != nil {
		t.Fatalf("Translations: %v", err)
	}
	if len(tr) != 0 {
		t.Fatalf("translation should be gone, got %v", tr)
	}
	_, _, ok, err := s.ThreadSummary(ctx, acc, "th1")
	if err != nil {
		t.Fatalf("ThreadSummary: %v", err)
	}
	if ok {
		t.Fatalf("thread summary should be gone")
	}
}

// TestClearAINotes verifies the AI-language reset: every cache holding AI prose
// about mail goes — thread summaries, per-message gists, phishing analyses —
// while a translation (already keyed by its target language) stays.
func TestClearAINotes(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	acc := seedAccount(t, s)

	if _, err := s.UpsertMessage(ctx, model.Message{
		AccountID: acc, GmailID: "g1", ThreadID: "th1", Subject: "hi", Labels: []string{"INBOX"},
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	if err := s.SetThreadSummary(ctx, acc, "th1", "th1|g1", "• summary"); err != nil {
		t.Fatalf("SetThreadSummary: %v", err)
	}
	if err := s.SetMessageGist(ctx, acc, "g1", "a gist"); err != nil {
		t.Fatalf("SetMessageGist: %v", err)
	}
	if err := s.SetAnalysis(ctx, acc, "g1", "Verdict: Be cautious"); err != nil {
		t.Fatalf("SetAnalysis: %v", err)
	}
	if err := s.SetTranslation(ctx, acc, "g1", "English", "<p>hi</p>"); err != nil {
		t.Fatalf("SetTranslation: %v", err)
	}

	n, err := s.ClearAINotes(ctx)
	if err != nil {
		t.Fatalf("ClearAINotes: %v", err)
	}
	if n != 3 {
		t.Fatalf("rows cleared = %d, want 3", n)
	}
	_, _, ok, err := s.ThreadSummary(ctx, acc, "th1")
	if err != nil {
		t.Fatalf("ThreadSummary: %v", err)
	}
	if ok {
		t.Fatalf("thread summary should be gone")
	}
	g, err := s.MessageGists(ctx, acc, []string{"g1"})
	if err != nil {
		t.Fatalf("MessageGists: %v", err)
	}
	if len(g) != 0 {
		t.Fatalf("gist should be gone, got %v", g)
	}
	a, ok, err := s.Analysis(ctx, acc, "g1")
	if err != nil {
		t.Fatalf("Analysis: %v", err)
	}
	if ok {
		t.Fatalf("analysis should be gone, got %q", a)
	}
	tr, err := s.Translations(ctx, acc, []string{"g1"}, "English")
	if err != nil {
		t.Fatalf("Translations: %v", err)
	}
	if len(tr) != 1 {
		t.Fatalf("translation should survive, got %v", tr)
	}

	// Idempotent: clearing an empty cache is not an error.
	if n, err := s.ClearAINotes(ctx); err != nil || n != 0 {
		t.Fatalf("second ClearAINotes = (%d, %v), want (0, nil)", n, err)
	}
}

func TestAINoteGeneration(t *testing.T) {
	for _, kind := range []string{"gist", "summary", "analysis"} {
		t.Run(kind, func(t *testing.T) {
			s := openTestStore(t)
			ctx := context.Background()
			acct := seedAccount(t, s)
			if _, err := s.UpsertMessage(ctx, model.Message{AccountID: acct, GmailID: "g1", ThreadID: "t1"}); err != nil {
				t.Fatal(err)
			}
			save := func() error {
				switch kind {
				case "gist":
					return s.SetMessageGist(ctx, acct, "g1", "old")
				case "summary":
					return s.SetThreadSummary(ctx, acct, "t1", "fp", "old")
				default:
					return s.SetAnalysis(ctx, acct, "g1", "old")
				}
			}
			generation := s.AINotesGeneration()
			if saved, err := s.SaveAINote(generation, save); err != nil || !saved {
				t.Fatalf("initial save = %v, %v", saved, err)
			}
			if _, err := s.ClearAINotes(ctx); err != nil {
				t.Fatal(err)
			}
			if saved, err := s.SaveAINote(generation, save); err != nil || saved {
				t.Fatalf("stale save = %v, %v", saved, err)
			}
			if n, err := s.ClearAINotes(ctx); err != nil || n != 0 {
				t.Fatalf("stale request restored %d notes: %v", n, err)
			}
			if saved, err := s.SaveAINote(s.AINotesGeneration(), save); err != nil || !saved {
				t.Fatalf("new save = %v, %v", saved, err)
			}
		})
	}
}
