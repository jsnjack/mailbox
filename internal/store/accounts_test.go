package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jsnjack/mailbox/internal/model"
)

func TestUpsertAccount(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	tests := []struct {
		name    string
		account model.Account
	}{
		{
			name: "minimal",
			account: model.Account{
				Email: "a@example.com",
			},
		},
		{
			name: "full",
			account: model.Account{
				Email:        "b@example.com",
				DisplayName:  "Bee",
				Type:         model.AccountIMAP,
				TokenExpiry:  time.Unix(1_700_000_000, 0),
				Scopes:       []string{"https://mail.google.com/", "openid"},
				SyncCursor:   "12345",
				BackfilledAt: time.Unix(1_700_000_100, 0),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, err := s.UpsertAccount(ctx, tc.account)
			if err != nil {
				t.Fatalf("UpsertAccount: %v", err)
			}
			if id == 0 {
				t.Fatal("expected non-zero id")
			}
			got, err := s.GetAccountByEmail(ctx, tc.account.Email)
			if err != nil {
				t.Fatalf("GetAccountByEmail: %v", err)
			}
			if got.Email != tc.account.Email || got.DisplayName != tc.account.DisplayName {
				t.Fatalf("got %+v, want email/name to match %+v", got, tc.account)
			}
			if got.SyncCursor != tc.account.SyncCursor {
				t.Fatalf("sync cursor: got %q, want %q", got.SyncCursor, tc.account.SyncCursor)
			}
			// An unset type defaults to Gmail; an explicit type round-trips.
			wantType := tc.account.Type
			if wantType == "" {
				wantType = model.AccountGmail
			}
			if got.Type != wantType {
				t.Fatalf("account type: got %q, want %q", got.Type, wantType)
			}
			if len(got.Scopes) != len(tc.account.Scopes) {
				t.Fatalf("scopes: got %v, want %v", got.Scopes, tc.account.Scopes)
			}
		})
	}
}

func TestUpsertAccountUpdatesExisting(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	id1, err := s.UpsertAccount(ctx, model.Account{Email: "x@example.com", DisplayName: "Old"})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	id2, err := s.UpsertAccount(ctx, model.Account{Email: "x@example.com", DisplayName: "New"})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if id1 != id2 {
		t.Fatalf("id changed on update: %d != %d", id1, id2)
	}
	got, err := s.GetAccountByEmail(ctx, "x@example.com")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.DisplayName != "New" {
		t.Fatalf("display name not updated: %q", got.DisplayName)
	}
}

func TestGetAccountNotFound(t *testing.T) {
	s := openTestStore(t)
	_, err := s.GetAccountByEmail(context.Background(), "missing@example.com")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestDeleteAccount(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	keep, err := s.UpsertAccount(ctx, model.Account{Email: "keep@example.com"})
	if err != nil {
		t.Fatalf("upsert keep: %v", err)
	}
	drop, err := s.UpsertAccount(ctx, model.Account{Email: "drop@example.com"})
	if err != nil {
		t.Fatalf("upsert drop: %v", err)
	}
	msgs := []model.Message{
		{AccountID: keep, GmailID: "k1", ThreadID: "kt", InternalDate: time.Unix(100, 0), Subject: "keeper alpha", Labels: []string{"INBOX"}},
		{AccountID: drop, GmailID: "d1", ThreadID: "dt", InternalDate: time.Unix(200, 0), Subject: "dropme alpha", Labels: []string{"INBOX"}},
	}
	if err := s.UpsertMessages(ctx, msgs); err != nil {
		t.Fatalf("UpsertMessages: %v", err)
	}

	if err := s.DeleteAccount(ctx, drop); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	cleanups, err := s.PendingAccountCleanups(ctx)
	if err != nil {
		t.Fatalf("PendingAccountCleanups: %v", err)
	}
	if len(cleanups) != 1 || cleanups[0].Email != "drop@example.com" || cleanups[0].AccountType != model.AccountGmail {
		t.Fatalf("pending cleanups = %+v", cleanups)
	}

	// The account row is gone.
	if _, err := s.GetAccountByID(ctx, drop); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAccountByID(drop): got %v, want ErrNotFound", err)
	}
	// Its messages cascaded away, and its FTS rows with them (no orphan hits).
	if got, err := s.ListByLabel(ctx, drop, "INBOX", 50, 0); err != nil || len(got) != 0 {
		t.Fatalf("dropped account still has %d messages (err %v)", len(got), err)
	}
	if hits, err := s.Search(ctx, drop, "dropme", 50); err != nil || len(hits) != 0 {
		t.Fatalf("dropped account still has %d FTS hits (err %v)", len(hits), err)
	}
	// The other account is untouched (rows and FTS intact).
	if got, err := s.ListByLabel(ctx, keep, "INBOX", 50, 0); err != nil || len(got) != 1 {
		t.Fatalf("kept account has %d messages (err %v), want 1", len(got), err)
	}
	if hits, err := s.Search(ctx, keep, "keeper", 50); err != nil || len(hits) != 1 {
		t.Fatalf("kept account has %d FTS hits (err %v), want 1", len(hits), err)
	}
	if err := s.CompleteAccountCleanup(ctx, "drop@example.com"); err != nil {
		t.Fatalf("CompleteAccountCleanup: %v", err)
	}
	if cleanups, err := s.PendingAccountCleanups(ctx); err != nil || len(cleanups) != 0 {
		t.Fatalf("completed cleanup remains: %+v (err %v)", cleanups, err)
	}
}

func TestReaddingAccountCancelsPendingCleanup(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	id, err := s.UpsertAccount(ctx, model.Account{Email: "again@example.com", Type: model.AccountIMAP})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertAccount(ctx, model.Account{Email: "again@example.com", Type: model.AccountIMAP}); err != nil {
		t.Fatal(err)
	}
	if cleanups, err := s.PendingAccountCleanups(ctx); err != nil || len(cleanups) != 0 {
		t.Fatalf("re-added account still queued for cleanup: %+v (err %v)", cleanups, err)
	}
}

func TestSetWatermarks(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	id, err := s.UpsertAccount(ctx, model.Account{Email: "w@example.com"})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := s.SetSyncCursor(ctx, id, "99999"); err != nil {
		t.Fatalf("SetSyncCursor: %v", err)
	}
	now := time.Unix(1_700_001_000, 0)
	if err := s.SetBackfilledAt(ctx, id, now); err != nil {
		t.Fatalf("SetBackfilledAt: %v", err)
	}
	got, err := s.GetAccountByEmail(ctx, "w@example.com")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.SyncCursor != "99999" {
		t.Fatalf("sync cursor: got %q", got.SyncCursor)
	}
	if !got.BackfilledAt.Equal(now) {
		t.Fatalf("backfilled_at: got %v, want %v", got.BackfilledAt, now)
	}
}
