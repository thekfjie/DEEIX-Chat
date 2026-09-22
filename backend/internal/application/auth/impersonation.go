package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"time"

	domainuser "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/user"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/repository"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/shared/requestmeta"
	"go.uber.org/zap"
)

const (
	defaultImpersonationTTL = 10 * time.Minute
	minImpersonationTTL     = time.Minute
	maxImpersonationTTL     = time.Hour
)

var errImpersonationRepositoryUnavailable = errors.New("impersonation repository unavailable")

type impersonationTokenRepository interface {
	CreateImpersonationToken(ctx context.Context, item *domainuser.ImpersonationToken) error
	ConsumeImpersonationToken(ctx context.Context, tokenHash string, now time.Time, requestID string, clientIP string, userAgent string) (*domainuser.ImpersonationToken, error)
	SetImpersonationTokenLoginSession(ctx context.Context, tokenID uint, sessionID string) error
}

func (s *Service) impersonationRepo() (impersonationTokenRepository, error) {
	repo, ok := s.repo.(impersonationTokenRepository)
	if !ok {
		return nil, errImpersonationRepositoryUnavailable
	}
	return repo, nil
}

// CreateImpersonationLink creates a short-lived one-time admin test login token.
func (s *Service) CreateImpersonationLink(
	ctx context.Context,
	actorUserID uint,
	targetUserID uint,
	expiresInSeconds int,
	redirectPath string,
	requestID string,
	auditCtx requestmeta.SessionAuditContext,
) (*ImpersonationLinkResult, error) {
	repo, err := s.impersonationRepo()
	if err != nil {
		return nil, err
	}
	normalizedAuditCtx := s.resolveSessionAuditContext(ctx, auditCtx)
	actor, err := s.repo.GetByID(ctx, actorUserID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrImpersonationPermissionDenied
		}
		return nil, err
	}
	if actor.Status != domainuser.StatusActive || actor.Role != domainuser.RoleSuperAdmin {
		return nil, ErrImpersonationPermissionDenied
	}
	target, err := s.repo.GetByID(ctx, targetUserID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrImpersonationTargetNotAllowed
		}
		return nil, err
	}
	if target.Status != domainuser.StatusActive || target.Role == domainuser.RoleSuperAdmin {
		return nil, ErrImpersonationTargetNotAllowed
	}

	now := time.Now()
	ttl := normalizeImpersonationTTL(expiresInSeconds)
	rawToken, err := generateImpersonationToken()
	if err != nil {
		return nil, err
	}
	item := &domainuser.ImpersonationToken{
		TokenHash:    hashToken(rawToken),
		ActorUserID:  actor.ID,
		TargetUserID: target.ID,
		RedirectPath: normalizeImpersonationRedirectPath(redirectPath),
		ExpiresAt:    now.Add(ttl),
	}
	if err = repo.CreateImpersonationToken(ctx, item); err != nil {
		return nil, err
	}

	detail := map[string]any{
		"actor_user_id":  actor.ID,
		"actor_username": actor.Username,
		"target_user_id": target.ID,
		"target":         target.Username,
		"expires_at":     item.ExpiresAt,
		"redirect_path":  item.RedirectPath,
	}
	s.RecordAuthEvent(ctx, repository.AuthEventInput{
		UserID: target.ID, RequestID: requestID, EventType: "impersonation_link_created", Result: "success",
		ClientIP: normalizedAuditCtx.ClientIP, UserAgent: normalizedAuditCtx.UserAgent, DetailJSON: marshalAuthEventDetail(detail),
	})
	s.RecordAudit(ctx, AuditInput{
		ActorUserID: actor.ID,
		RequestID:   requestID,
		Action:      "admin_create_impersonation_link",
		Resource:    "user",
		ResourceID:  target.PublicID,
		IP:          normalizedAuditCtx.ClientIP,
		UserAgent:   normalizedAuditCtx.UserAgent,
		Detail:      detail,
	})

	return &ImpersonationLinkResult{
		Token:          rawToken,
		RedirectPath:   item.RedirectPath,
		ExpiresAt:      item.ExpiresAt,
		ActorUserID:    actor.ID,
		TargetUserID:   target.ID,
		TargetUsername: target.Username,
	}, nil
}

// ConsumeImpersonationToken consumes an admin test login token and issues a normal user session.
func (s *Service) ConsumeImpersonationToken(
	ctx context.Context,
	rawToken string,
	requestID string,
	auditCtx requestmeta.SessionAuditContext,
) (*LoginResult, error) {
	repo, err := s.impersonationRepo()
	if err != nil {
		return nil, err
	}
	normalizedToken := strings.TrimSpace(rawToken)
	if normalizedToken == "" {
		return nil, ErrInvalidImpersonationToken
	}

	normalizedAuditCtx := s.resolveSessionAuditContext(ctx, auditCtx)
	now := time.Now()
	item, err := repo.ConsumeImpersonationToken(ctx, hashToken(normalizedToken), now, requestID, normalizedAuditCtx.ClientIP, normalizedAuditCtx.UserAgent)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrInvalidImpersonationToken
		}
		return nil, err
	}

	actor, err := s.repo.GetByID(ctx, item.ActorUserID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrImpersonationPermissionDenied
		}
		return nil, err
	}
	if actor.Status != domainuser.StatusActive || actor.Role != domainuser.RoleSuperAdmin {
		s.recordImpersonationFailure(ctx, item, requestID, "actor_not_superadmin", normalizedAuditCtx)
		return nil, ErrImpersonationPermissionDenied
	}
	target, err := s.repo.GetByID(ctx, item.TargetUserID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrImpersonationTargetNotAllowed
		}
		return nil, err
	}
	if target.Status != domainuser.StatusActive || target.Role == domainuser.RoleSuperAdmin {
		s.recordImpersonationFailure(ctx, item, requestID, "target_not_allowed", normalizedAuditCtx)
		return nil, ErrImpersonationTargetNotAllowed
	}

	result, err := s.issueLoginResult(ctx, target, normalizedAuditCtx, now)
	if err != nil {
		s.recordImpersonationFailure(ctx, item, requestID, "issue_session_failed", normalizedAuditCtx)
		return nil, err
	}
	if err = repo.SetImpersonationTokenLoginSession(ctx, item.ID, result.SessionID); err != nil {
		s.warn("record_impersonation_session_failed", zap.Uint("token_id", item.ID), zap.String("session_id", result.SessionID), zap.Error(err))
	}

	detail := map[string]any{
		"actor_user_id":  actor.ID,
		"actor_username": actor.Username,
		"target_user_id": target.ID,
		"target":         target.Username,
		"session_id":     result.SessionID,
		"redirect_path":  item.RedirectPath,
	}
	s.RecordAuthEvent(ctx, repository.AuthEventInput{
		UserID: target.ID, RequestID: requestID, EventType: "impersonation_login", Result: "success",
		ClientIP: normalizedAuditCtx.ClientIP, UserAgent: normalizedAuditCtx.UserAgent, DetailJSON: marshalAuthEventDetail(detail),
	})
	s.RecordAudit(ctx, AuditInput{
		ActorUserID: actor.ID,
		RequestID:   requestID,
		Action:      "admin_impersonation_login",
		Resource:    "user",
		ResourceID:  target.PublicID,
		IP:          normalizedAuditCtx.ClientIP,
		UserAgent:   normalizedAuditCtx.UserAgent,
		Detail:      detail,
	})

	return result, nil
}

func (s *Service) recordImpersonationFailure(
	ctx context.Context,
	item *domainuser.ImpersonationToken,
	requestID string,
	reason string,
	auditCtx requestmeta.SessionAuditContext,
) {
	if item == nil {
		return
	}
	s.RecordAuthEvent(ctx, repository.AuthEventInput{
		UserID: item.TargetUserID, RequestID: requestID, EventType: "impersonation_login", Result: "failure", Reason: reason,
		ClientIP: auditCtx.ClientIP, UserAgent: auditCtx.UserAgent,
		DetailJSON: marshalAuthEventDetail(map[string]any{"actor_user_id": item.ActorUserID, "target_user_id": item.TargetUserID}),
	})
}

func normalizeImpersonationTTL(expiresInSeconds int) time.Duration {
	if expiresInSeconds <= 0 {
		return defaultImpersonationTTL
	}
	ttl := time.Duration(expiresInSeconds) * time.Second
	if ttl < minImpersonationTTL {
		return minImpersonationTTL
	}
	if ttl > maxImpersonationTTL {
		return maxImpersonationTTL
	}
	return ttl
}

func normalizeImpersonationRedirectPath(raw string) string {
	value := strings.TrimSpace(raw)
	parsed, err := url.Parse(value)
	if err != nil || value == "" || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || strings.ContainsAny(value, "\\\r\n") || parsed.Host != "" {
		return "/chat"
	}
	if len(value) > 512 {
		return value[:512]
	}
	return value
}

func generateImpersonationToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// ImpersonationWebOrigin uses the configured public URL; the browser resolves
// the returned relative path when no public URL has been configured.
func (s *Service) ImpersonationWebOrigin() string {
	return strings.TrimRight(strings.TrimSpace(s.cfg.Snapshot().PublicWebBaseURL), "/")
}
