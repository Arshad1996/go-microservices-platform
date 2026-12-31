package identity

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
)

var emailPattern = regexp.MustCompile(`^[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}$`)

// Service implements the identity use cases.
type Service struct {
	repo       Repository
	tokens     *auth.TokenManager
	bcryptCost int
	accessTTL  time.Duration
	refreshTTL time.Duration

	now        func() time.Time
	newID      func() uuid.UUID
	newRefresh func() (raw string, hash string, err error)
}

// ServiceOptions carries the tunables for the identity service.
type ServiceOptions struct {
	BcryptCost int
	AccessTTL  time.Duration
	RefreshTTL time.Duration
}

// NewService builds the identity service.
func NewService(repo Repository, tokens *auth.TokenManager, opts ServiceOptions) *Service {
	return &Service{
		repo:       repo,
		tokens:     tokens,
		bcryptCost: opts.BcryptCost,
		accessTTL:  opts.AccessTTL,
		refreshTTL: opts.RefreshTTL,
		now:        func() time.Time { return time.Now().UTC() },
		newID:      uuid.New,
		newRefresh: auth.NewRefreshToken,
	}
}

// Register creates a new account with the "user" role.
func (s *Service) Register(ctx context.Context, in RegisterInput) (*User, error) {
	email := normalizeEmail(in.Email)
	displayName := strings.TrimSpace(in.DisplayName)

	var details []apperr.Detail
	if !isValidEmail(email) {
		details = append(details, apperr.Detail{Field: "email", Issue: "must be a valid email address"})
	}
	if err := validatePassword(in.Password); err != nil {
		details = append(details, apperr.Detail{Field: "password", Issue: err.Error()})
	}
	if n := utf8.RuneCountInString(displayName); n < 1 || n > 100 {
		details = append(details, apperr.Detail{Field: "display_name", Issue: "must be between 1 and 100 characters"})
	}
	if len(details) > 0 {
		return nil, apperr.Validation("request validation failed", details...)
	}

	hash, err := auth.HashPassword(in.Password, s.bcryptCost)
	if err != nil {
		return nil, apperr.Internal(err)
	}

	user := &User{
		ID:           s.newID(),
		Email:        email,
		DisplayName:  displayName,
		PasswordHash: hash,
		Roles:        []string{RoleUser},
		CreatedAt:    s.now(),
	}
	if err := s.repo.CreateUser(ctx, user); err != nil {
		if errors.Is(err, ErrEmailTaken) {
			return nil, apperr.Conflict("email_taken", "an account with this email already exists")
		}
		return nil, apperr.Internal(err)
	}
	return user, nil
}

// Login verifies credentials and starts a new refresh-token family.
func (s *Service) Login(ctx context.Context, in LoginInput) (*AuthResult, error) {
	email := normalizeEmail(in.Email)
	var details []apperr.Detail
	if email == "" {
		details = append(details, apperr.Detail{Field: "email", Issue: "is required"})
	}
	if in.Password == "" {
		details = append(details, apperr.Detail{Field: "password", Issue: "is required"})
	}
	if len(details) > 0 {
		return nil, apperr.Validation("request validation failed", details...)
	}

	user, err := s.repo.FindUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// Equalize timing between unknown accounts and wrong passwords.
			auth.VerifyDummy(in.Password)
			return nil, auth.ErrInvalidCredentials
		}
		return nil, apperr.Internal(err)
	}
	if !auth.VerifyPassword(user.PasswordHash, in.Password) {
		return nil, auth.ErrInvalidCredentials
	}

	tokens, err := s.startSession(ctx, user)
	if err != nil {
		return nil, err
	}
	return &AuthResult{User: user, Tokens: tokens}, nil
}

// Refresh rotates a refresh token. A token that was already rotated or
// revoked is treated as a reuse attempt: the whole family is revoked.
func (s *Service) Refresh(ctx context.Context, rawRefresh string) (*TokenPair, error) {
	if strings.TrimSpace(rawRefresh) == "" {
		return nil, apperr.Unauthorized("refresh token is required")
	}

	session, err := s.repo.FindSessionByTokenHash(ctx, auth.HashToken(rawRefresh))
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return nil, apperr.Unauthorized("invalid refresh token")
		}
		return nil, apperr.Internal(err)
	}

	if session.RevokedAt != nil {
		// Reuse of an already-rotated/revoked token: revoke the whole family.
		if err := s.repo.RevokeFamily(ctx, session.FamilyID); err != nil {
			return nil, apperr.Internal(err)
		}
		return nil, auth.ErrReuseDetected
	}
	if !session.ExpiresAt.After(s.now()) {
		return nil, apperr.Unauthorized("refresh token has expired")
	}

	user, err := s.repo.FindUserByID(ctx, session.UserID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, apperr.Unauthorized("invalid refresh token")
		}
		return nil, apperr.Internal(err)
	}

	rawNew, hashNew, err := s.newRefresh()
	if err != nil {
		return nil, apperr.Internal(err)
	}
	now := s.now()
	next := &Session{
		ID:        s.newID(),
		UserID:    user.ID,
		FamilyID:  session.FamilyID,
		TokenHash: hashNew,
		ExpiresAt: now.Add(s.refreshTTL),
		CreatedAt: now,
	}
	if err := s.repo.RotateSession(ctx, session.ID, next); err != nil {
		if errors.Is(err, ErrSessionConflict) {
			// Lost a race with another rotation of the same token: reuse.
			if err := s.repo.RevokeFamily(ctx, session.FamilyID); err != nil {
				return nil, apperr.Internal(err)
			}
			return nil, auth.ErrReuseDetected
		}
		return nil, apperr.Internal(err)
	}

	access, _, err := s.tokens.Issue(user.ID, user.Roles)
	if err != nil {
		return nil, apperr.Internal(err)
	}
	return &TokenPair{
		AccessToken:      access,
		RefreshToken:     rawNew,
		TokenType:        "Bearer",
		ExpiresIn:        int64(s.accessTTL.Seconds()),
		RefreshExpiresIn: int64(s.refreshTTL.Seconds()),
	}, nil
}

// Logout revokes the caller's session for the given refresh token. It is
// idempotent and never reveals whether the token existed or belonged to
// someone else.
func (s *Service) Logout(ctx context.Context, userID uuid.UUID, rawRefresh string) error {
	if strings.TrimSpace(rawRefresh) == "" {
		return nil
	}
	session, err := s.repo.FindSessionByTokenHash(ctx, auth.HashToken(rawRefresh))
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return nil
		}
		return apperr.Internal(err)
	}
	if session.UserID != userID {
		return nil
	}
	if err := s.repo.RevokeSession(ctx, session.ID); err != nil {
		return apperr.Internal(err)
	}
	return nil
}

// Me returns the authenticated user's profile.
func (s *Service) Me(ctx context.Context, userID uuid.UUID) (*User, error) {
	user, err := s.repo.FindUserByID(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, apperr.Unauthorized("account no longer exists")
		}
		return nil, apperr.Internal(err)
	}
	return user, nil
}

func (s *Service) startSession(ctx context.Context, user *User) (TokenPair, error) {
	rawRefresh, hash, err := s.newRefresh()
	if err != nil {
		return TokenPair{}, apperr.Internal(err)
	}
	now := s.now()
	session := &Session{
		ID:        s.newID(),
		UserID:    user.ID,
		FamilyID:  s.newID(),
		TokenHash: hash,
		ExpiresAt: now.Add(s.refreshTTL),
		CreatedAt: now,
	}
	if err := s.repo.CreateSession(ctx, session); err != nil {
		return TokenPair{}, apperr.Internal(err)
	}
	access, _, err := s.tokens.Issue(user.ID, user.Roles)
	if err != nil {
		return TokenPair{}, apperr.Internal(err)
	}
	return TokenPair{
		AccessToken:      access,
		RefreshToken:     rawRefresh,
		TokenType:        "Bearer",
		ExpiresIn:        int64(s.accessTTL.Seconds()),
		RefreshExpiresIn: int64(s.refreshTTL.Seconds()),
	}, nil
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func isValidEmail(email string) bool {
	return len(email) <= 254 && emailPattern.MatchString(email)
}

func validatePassword(password string) error {
	n := len(password)
	if n < auth.MinPasswordLength {
		return errors.New("must be at least 8 characters")
	}
	if n > auth.MaxPasswordLength {
		return errors.New("must be at most 72 bytes")
	}
	return nil
}
