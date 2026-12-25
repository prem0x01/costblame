package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/pkg/models"
)

func newUser(name string, role auth.Role) auth.User {
	return auth.User{ID: uuid.NewString(), Username: name, PasswordHash: "hash-" + name, Role: role, CreatedAt: time.Now().UTC()}
}

func TestUsers_CaseInsensitiveUniqueAndLookup(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.CreateUser(ctx, newUser("Alice", auth.RoleAdmin)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUser(ctx, newUser("alice", auth.RoleMember)); !errors.Is(err, auth.ErrUserExists) {
		t.Errorf("a second user differing only in case: err = %v, want ErrUserExists", err)
	}
	got, err := s.UserByUsername(ctx, "ALICE")
	if err != nil || got.Username != "Alice" || got.Role != auth.RoleAdmin || got.Disabled {
		t.Errorf("lookup is case-insensitive and keeps the stored spelling: %+v, %v", got, err)
	}
	if _, err := s.UserByUsername(ctx, "nobody"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("unknown user: %v", err)
	}
	if _, err := s.UserByID(ctx, uuid.NewString()); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("unknown id: %v", err)
	}
}

// The setup page must create exactly one admin however many requests race.
func TestCreateFirstAdmin_IsAtomic(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	var created, refused atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := s.CreateFirstAdmin(ctx, newUser(fmt.Sprintf("admin%d", i), auth.RoleAdmin))
			switch {
			case err == nil:
				created.Add(1)
			case errors.Is(err, auth.ErrSetupDone):
				refused.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if created.Load() != 1 || refused.Load() != 19 {
		t.Errorf("created %d, refused %d; want exactly 1 and 19", created.Load(), refused.Load())
	}
	if n, _ := s.CountUsers(ctx); n != 1 {
		t.Errorf("users = %d, want 1", n)
	}
	u, _ := s.ListUsers(ctx)
	if u[0].Role != auth.RoleAdmin {
		t.Errorf("the first user must be an admin, got %q", u[0].Role)
	}
	if err := s.CreateFirstAdmin(ctx, newUser("late", auth.RoleAdmin)); !errors.Is(err, auth.ErrSetupDone) {
		t.Errorf("after setup: %v, want ErrSetupDone", err)
	}
}

func TestUpdateUser_LastAdminGuard(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	only := newUser("root", auth.RoleAdmin)
	member := newUser("mia", auth.RoleMember)
	for _, u := range []auth.User{only, member} {
		if err := s.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	yes, member2 := true, auth.RoleMember

	if err := s.UpdateUser(ctx, only.ID, auth.UserUpdate{Disabled: &yes}); !errors.Is(err, auth.ErrLastAdmin) {
		t.Errorf("disabling the last admin: %v, want ErrLastAdmin", err)
	}
	if err := s.UpdateUser(ctx, only.ID, auth.UserUpdate{Role: &member2}); !errors.Is(err, auth.ErrLastAdmin) {
		t.Errorf("demoting the last admin: %v, want ErrLastAdmin", err)
	}
	if n, _ := s.CountActiveAdmins(ctx); n != 1 {
		t.Fatalf("the refused changes must not apply, admins = %d", n)
	}

	// With a second admin the first can be demoted, but then the second is the last.
	admin := auth.RoleAdmin
	if err := s.UpdateUser(ctx, member.ID, auth.UserUpdate{Role: &admin}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUser(ctx, only.ID, auth.UserUpdate{Role: &member2}); err != nil {
		t.Errorf("demoting one of two admins: %v", err)
	}
	if err := s.UpdateUser(ctx, member.ID, auth.UserUpdate{Disabled: &yes}); !errors.Is(err, auth.ErrLastAdmin) {
		t.Errorf("disabling the now-last admin: %v, want ErrLastAdmin", err)
	}
	// Non-admin changes are never guarded.
	name := "Renamed"
	if err := s.UpdateUser(ctx, only.ID, auth.UserUpdate{DisplayName: &name, Disabled: &yes}); err != nil {
		t.Errorf("disabling a non-admin: %v", err)
	}
	if err := s.UpdateUser(ctx, uuid.NewString(), auth.UserUpdate{Disabled: &yes}); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("unknown user: %v", err)
	}
}

func session(user string, ttl time.Duration) (auth.Session, string) {
	tok, hash, _ := auth.NewToken()
	now := time.Now().UTC()
	return auth.Session{ID: hash, UserID: user, CreatedAt: now, ExpiresAt: now.Add(ttl), LastSeenAt: now, IP: "10.0.0.1", UserAgent: "test"}, tok
}

func TestSessions_LifecycleAndDisableDeletesThem(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	admin, user := newUser("root", auth.RoleAdmin), newUser("mia", auth.RoleMember)
	_ = s.CreateUser(ctx, admin)
	_ = s.CreateUser(ctx, user)

	a, _ := session(user.ID, time.Hour)
	b, _ := session(user.ID, time.Hour)
	c, _ := session(admin.ID, time.Hour)
	for _, x := range []auth.Session{a, b, c} {
		if err := s.CreateSession(ctx, x); err != nil {
			t.Fatal(err)
		}
	}

	gotS, gotU, err := s.SessionWithUser(ctx, a.ID)
	if err != nil || gotU.Username != "mia" || gotS.IP != "10.0.0.1" {
		t.Fatalf("SessionWithUser: %+v %+v %v", gotS, gotU, err)
	}
	if _, _, err := s.SessionWithUser(ctx, "nope"); !errors.Is(err, auth.ErrSessionNotFound) {
		t.Errorf("unknown session: %v", err)
	}
	if list, _ := s.ListUserSessions(ctx, user.ID); len(list) != 2 {
		t.Errorf("sessions = %d, want 2", len(list))
	}

	// Revoke all but the current one.
	if n, _ := s.DeleteUserSessions(ctx, user.ID, a.ID); n != 1 {
		t.Errorf("revoked %d, want 1", n)
	}
	if _, _, err := s.SessionWithUser(ctx, a.ID); err != nil {
		t.Error("the excepted session was deleted")
	}

	// Disabling a user deletes their sessions in the same transaction.
	yes := true
	if err := s.UpdateUser(ctx, user.ID, auth.UserUpdate{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SessionWithUser(ctx, a.ID); !errors.Is(err, auth.ErrSessionNotFound) {
		t.Error("a disabled user's session survived")
	}
	if _, _, err := s.SessionWithUser(ctx, c.ID); err != nil {
		t.Error("someone else's session was deleted")
	}

	// Expired sessions are purged.
	old, _ := session(admin.ID, -time.Hour)
	_ = s.CreateSession(ctx, old)
	if n, _ := s.DeleteExpiredSessions(ctx, time.Now()); n != 1 {
		t.Errorf("purged %d expired sessions, want 1", n)
	}
	if err := s.DeleteSession(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SessionWithUser(ctx, c.ID); !errors.Is(err, auth.ErrSessionNotFound) {
		t.Error("DeleteSession did not delete")
	}
}

func TestAudit_NewestFirstWithTotalAndPaging(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	base := time.Now().UTC()
	for i := 0; i < 5; i++ {
		_ = s.AppendAudit(ctx, auth.AuditEvent{At: base.Add(time.Duration(i) * time.Second), ActorName: "root", Action: fmt.Sprintf("a%d", i), IP: "1.2.3.4"})
	}
	got, total, err := s.ListAudit(ctx, 2, 0)
	if err != nil || total != 5 || len(got) != 2 || got[0].Action != "a4" || got[1].Action != "a3" {
		t.Errorf("page 1 = %+v total=%d err=%v", got, total, err)
	}
	got, _, _ = s.ListAudit(ctx, 2, 4)
	if len(got) != 1 || got[0].Action != "a0" {
		t.Errorf("last page = %+v", got)
	}
}

func TestReviewBlameEdge_RecordsWhoAndWhen(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	snap, d := seedPair(t, s)
	e := edge(snap, d, 0.5, models.BlameStatusPending, "")
	if err := s.SaveBlameEdges(ctx, []models.BlameEdge{e}); err != nil {
		t.Fatal(err)
	}
	before, _ := s.BlameEdgeByID(ctx, e.ID)
	if before.ReviewedBy != "" || before.ReviewedAt != nil {
		t.Fatalf("an unreviewed edge must have no reviewer: %+v", before)
	}

	at := time.Now().UTC().Truncate(time.Second)
	if err := s.ReviewBlameEdge(ctx, e.ID, models.BlameStatusConfirmed, "alice", at); err != nil {
		t.Fatal(err)
	}
	got, _ := s.BlameEdgeByID(ctx, e.ID)
	if got.Status != models.BlameStatusConfirmed || got.ReviewedBy != "alice" || got.ReviewedAt == nil || !got.ReviewedAt.Equal(at) {
		t.Errorf("reviewed edge = %+v", got)
	}
	if err := s.ReviewBlameEdge(ctx, uuid.New(), models.BlameStatusConfirmed, "alice", at); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("unknown edge: %v, want sql.ErrNoRows", err)
	}
}
