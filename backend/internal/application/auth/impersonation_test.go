package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	domainuser "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/user"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/config"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/repository"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/shared/requestmeta"
)

type impersonationTestRepo struct {
	repository.AuthRepository
	users   map[uint]*domainuser.User
	link    *domainuser.ImpersonationToken
	session *domainuser.Session
	events  []repository.AuthEventInput
}

func (r *impersonationTestRepo) GetByID(_ context.Context, id uint) (*domainuser.User, error) {
	return r.users[id], nil
}
func (r *impersonationTestRepo) CreateImpersonationToken(_ context.Context, item *domainuser.ImpersonationToken) error {
	item.ID = 1
	r.link = item
	return nil
}
func (r *impersonationTestRepo) ConsumeImpersonationToken(_ context.Context, hash string, now time.Time, _, _, _ string) (*domainuser.ImpersonationToken, error) {
	if r.link == nil || hash != r.link.TokenHash || r.link.ConsumedAt != nil || !r.link.ExpiresAt.After(now) {
		return nil, repository.ErrNotFound
	}
	r.link.ConsumedAt = &now
	return r.link, nil
}
func (r *impersonationTestRepo) SetImpersonationTokenLoginSession(_ context.Context, _ uint, session string) error {
	r.link.LoginSession = session
	return nil
}
func (r *impersonationTestRepo) RecordAuthEvent(_ context.Context, input repository.AuthEventInput) error {
	r.events = append(r.events, input)
	return nil
}
func (r *impersonationTestRepo) CreateSession(_ context.Context, session *domainuser.Session) error {
	r.session = session
	return nil
}
func (r *impersonationTestRepo) UpdateLastLogin(context.Context, uint) error { return nil }
func (r *impersonationTestRepo) GetCredentialByUserID(context.Context, uint) (*domainuser.Credential, error) {
	return nil, repository.ErrNotFound
}
func (r *impersonationTestRepo) GetUserTwoFactorByUserID(context.Context, uint) (*domainuser.UserTwoFactor, error) {
	return nil, repository.ErrNotFound
}

func newImpersonationTestService(t *testing.T) (*Service, *impersonationTestRepo) {
	t.Helper()
	repo := &impersonationTestRepo{users: map[uint]*domainuser.User{
		1: {ID: 1, Username: "admin", Role: domainuser.RoleSuperAdmin, Status: domainuser.StatusActive},
		2: {ID: 2, Username: "target", Role: domainuser.RoleUser, Status: domainuser.StatusActive},
	}}
	return newTestService(config.Config{JWTSecret: "impersonation-test-secret", PublicWebBaseURL: "https://chat.example"}, repo, nil), repo
}

func TestImpersonationPreservesOneTimeTargetLoginAndAudit(t *testing.T) {
	s, repo := newImpersonationTestService(t)
	link, err := s.CreateImpersonationLink(t.Context(), 1, 2, 0, "/chat", "create", requestmeta.SessionAuditContext{})
	if err != nil {
		t.Fatal(err)
	}
	if repo.link.TokenHash == link.Token || repo.link.TokenHash != hashToken(link.Token) {
		t.Fatal("raw token must not be stored")
	}
	if remaining := time.Until(link.ExpiresAt); remaining < 9*time.Minute || remaining > 10*time.Minute {
		t.Fatalf("link lifetime=%s", remaining)
	}
	login, err := s.ConsumeImpersonationToken(t.Context(), link.Token, "consume", requestmeta.SessionAuditContext{})
	if err != nil {
		t.Fatal(err)
	}
	if login.AccessToken == "" || repo.session.UserID != 2 || repo.link.LoginSession != login.SessionID {
		t.Fatal("target session was not recorded")
	}
	if len(repo.events) != 2 || repo.events[1].EventType != "impersonation_login" {
		t.Fatalf("events=%+v", repo.events)
	}
	if _, err = s.ConsumeImpersonationToken(t.Context(), link.Token, "replay", requestmeta.SessionAuditContext{}); !errors.Is(err, ErrInvalidImpersonationToken) {
		t.Fatalf("replay=%v", err)
	}
}

func TestImpersonationRechecksActorAndTarget(t *testing.T) {
	for _, condition := range []string{"actor", "target_role", "target_status", "expired"} {
		t.Run(condition, func(t *testing.T) {
			s, repo := newImpersonationTestService(t)
			link, err := s.CreateImpersonationLink(t.Context(), 1, 2, 60, "/chat", "create", requestmeta.SessionAuditContext{})
			if err != nil {
				t.Fatal(err)
			}
			want := ErrImpersonationTargetNotAllowed
			switch condition {
			case "actor":
				repo.users[1].Role = domainuser.RoleUser
				want = ErrImpersonationPermissionDenied
			case "target_role":
				repo.users[2].Role = domainuser.RoleSuperAdmin
			case "target_status":
				repo.users[2].Status = "disabled"
			case "expired":
				repo.link.ExpiresAt = time.Now().Add(-time.Second)
				want = ErrInvalidImpersonationToken
			}
			if _, err = s.ConsumeImpersonationToken(t.Context(), link.Token, "consume", requestmeta.SessionAuditContext{}); !errors.Is(err, want) {
				t.Fatalf("error=%v want=%v", err, want)
			}
			if repo.session != nil {
				t.Fatal("unexpected session")
			}
		})
	}
}

func TestImpersonationRedirectIsLocal(t *testing.T) {
	for _, path := range []string{"https://evil.example", "//evil.example", "/\\evil.example", "/\r\nevil", ""} {
		if got := normalizeImpersonationRedirectPath(path); got != "/chat" {
			t.Fatalf("path %q -> %q", path, got)
		}
	}
}
