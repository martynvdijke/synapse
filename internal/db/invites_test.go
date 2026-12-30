package db

import (
	"testing"
	"time"
)

func TestAdminUserRoles(t *testing.T) {
	database, err := Open(t.TempDir() + "/roles.db")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	adminID, err := database.CreateUser("alice", "hash1", "alice@example.com", true)
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	userID, err := database.CreateUser("bob", "hash2", "bob@example.com", false)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	alice, err := database.GetAdminUser("alice")
	if err != nil || alice == nil || !alice.IsAdmin || alice.Email != "alice@example.com" || !alice.EmailVerified {
		t.Fatalf("alice = %+v, %v", alice, err)
	}
	bob, err := database.GetAdminUser("bob")
	if err != nil || bob == nil || bob.IsAdmin || !bob.EmailVerified {
		t.Fatalf("bob = %+v, %v", bob, err)
	}
	unverifiedID, err := database.CreateUnverifiedUser("carol", "hash3", "carol@example.com", false)
	if err != nil {
		t.Fatalf("create unverified user: %v", err)
	}
	carol, err := database.GetAdminUserByID(unverifiedID)
	if err != nil || carol == nil || carol.EmailVerified {
		t.Fatalf("carol should start unverified: %+v, %v", carol, err)
	}
	if err := database.SetUserEmailVerified(unverifiedID, true); err != nil {
		t.Fatalf("mark carol verified: %v", err)
	}
	carol, _ = database.GetAdminUserByID(unverifiedID)
	if !carol.EmailVerified {
		t.Fatalf("carol should be verified: %+v", carol)
	}
	users, err := database.ListAdminUsers()
	if err != nil || len(users) != 3 {
		t.Fatalf("ListAdminUsers = %v, %v", users, err)
	}
	if err := database.UpdateAdminUserRole(userID, true); err != nil {
		t.Fatalf("promote bob: %v", err)
	}
	bob, _ = database.GetAdminUserByID(userID)
	if !bob.IsAdmin {
		t.Fatal("bob should be admin after update")
	}
	if err := database.DeleteAdminUser(adminID); err != nil {
		t.Fatalf("delete alice: %v", err)
	}
	if _, err := database.GetAdminUserByID(adminID); err == nil {
		t.Fatal("deleted user still lookup-able")
	}
}

func TestInviteCodeLifecycle(t *testing.T) {
	database, err := Open(t.TempDir() + "/invites.db")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	inv := &InviteCode{
		Code:               "code-1",
		CreatedBy:          7,
		ExpiresAt:          &exp,
		Note:               "for bob",
		AutheliaInstanceID: 3,
		AutheliaGroups:     []string{"users", "media"},
		RecipientEmail:     "bob@example.com",
	}
	id, err := database.CreateInviteCode(inv)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	got, err := database.GetInviteCode("code-1")
	if err != nil || got == nil {
		t.Fatalf("get invite: %v, %v", got, err)
	}
	if got.ID != id || got.Note != "for bob" || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("unexpected invite: %+v", got)
	}
	if got.AutheliaInstanceID != 3 || len(got.AutheliaGroups) != 2 {
		t.Fatalf("unexpected authelia fields: %+v", got)
	}
	if got.RecipientEmail != "bob@example.com" || got.EmailSentAt != nil {
		t.Fatalf("unexpected email fields: %+v", got)
	}
	sentAt := time.Now().UTC().Truncate(time.Second)
	if err := database.SetInviteCodeEmailSentAt(id, sentAt); err != nil {
		t.Fatalf("set email sent at: %v", err)
	}
	got, _ = database.GetInviteCode("code-1")
	if got.EmailSentAt == nil || !got.EmailSentAt.Equal(sentAt) {
		t.Fatalf("email_sent_at = %v, want %v", got.EmailSentAt, sentAt)
	}
	if missing, err := database.GetInviteCode("nope"); err != nil || missing != nil {
		t.Fatalf("missing invite = %+v, %v", missing, err)
	}

	forever := &InviteCode{Code: "forever", CreatedAt: time.Now()}
	if _, err := database.CreateInviteCode(forever); err != nil {
		t.Fatalf("create forever invite: %v", err)
	}
	list, err := database.ListInviteCodes()
	if err != nil || len(list) != 2 {
		t.Fatalf("ListInviteCodes = %v, %v", list, err)
	}

	claimed, err := database.MarkInviteCodeUsed(id, 42)
	if err != nil || !claimed {
		t.Fatalf("claim invite: %v, %v", claimed, err)
	}
	claimed, err = database.MarkInviteCodeUsed(id, 43)
	if err != nil || claimed {
		t.Fatalf("second claim should fail: %v, %v", claimed, err)
	}
	got, _ = database.GetInviteCode("code-1")
	if got.UsedAt == nil || got.UsedBy != 42 {
		t.Fatalf("used fields not persisted: %+v", got)
	}

	// Revoke an unused invite, then ensure it cannot be claimed.
	fid, err := database.GetInviteCode("forever")
	if err != nil || fid == nil {
		t.Fatalf("get forever: %v, %v", fid, err)
	}
	if err := database.RevokeInviteCode(fid.ID); err != nil {
		t.Fatalf("revoke invite: %v", err)
	}
	claimed, err = database.MarkInviteCodeUsed(fid.ID, 44)
	if err != nil || claimed {
		t.Fatalf("revoked invite claimed: %v, %v", claimed, err)
	}
	got, _ = database.GetInviteCodeByID(fid.ID)
	if got.RevokedAt == nil {
		t.Fatalf("revoked_at not set: %+v", got)
	}

	// Release returns a claimed invite to usable state.
	if err := database.ReleaseInviteCode(id); err != nil {
		t.Fatalf("release invite: %v", err)
	}
	claimed, err = database.MarkInviteCodeUsed(id, 45)
	if err != nil || !claimed {
		t.Fatalf("released invite claim: %v, %v", claimed, err)
	}
}
