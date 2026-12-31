package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
)

// fakeRepo is an in-memory Repository for service tests.
type fakeRepo struct {
	mu           sync.Mutex
	users        map[uuid.UUID]User
	sessions     map[uuid.UUID]*Session
	findByIDCall int
	rotateForce  bool // when true RotateSession reports a lost race
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{users: map[uuid.UUID]User{}, sessions: map[uuid.UUID]*Session{}}
}

func (f *fakeRepo) CreateUser(_ context.Context, u *User) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.users {
		if strings.EqualFold(existing.Email, u.Email) {
			return ErrEmailTaken
		}
	}
	cp := *u
	cp.Roles = append([]string(nil), u.Roles...)
	f.users[u.ID] = cp
	return nil
}

func (f *fakeRepo) FindUserByEmail(_ context.Context, email string) (*User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.users {
		if strings.EqualFold(u.Email, email) {
			cp := u
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (f *fakeRepo) FindUserByID(_ context.Context, id uuid.UUID) (*User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findByIDCall++
	u, ok := f.users[id]
	if !ok {
		return nil, ErrNotFound
	}
	cp := u
	return &cp, nil
}

func (f *fakeRepo) CreateSession(_ context.Context, s *Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *s
	f.sessions[s.ID] = &cp
	return nil
}

func (f *fakeRepo) FindSessionByTokenHash(_ context.Context, hash string) (*Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if s.TokenHash == hash {
			cp := *s
			return &cp, nil
		}
	}
	return nil, ErrSessionNotFound
}

func (f *fakeRepo) RotateSession(_ context.Context, oldSessionID uuid.UUID, newSession *Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	old, ok := f.sessions[oldSessionID]
	if !ok || old.RevokedAt != nil || f.rotateForce {
		return ErrSessionConflict
	}
	now := time.Now()
	old.RevokedAt = &now
	replacedBy := newSession.ID
	old.ReplacedBy = &replacedBy
	cp := *newSession
	f.sessions[newSession.ID] = &cp
	return nil
}

func (f *fakeRepo) RevokeSession(_ context.Context, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[id]; ok && s.RevokedAt == nil {
		now := time.Now()
		s.RevokedAt = &now
	}
	return nil
}

func (f *fakeRepo) RevokeFamily(_ context.Context, familyID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if s.FamilyID == familyID && s.RevokedAt == nil {
			now := time.Now()
			s.RevokedAt = &now
		}
	}
	return nil
}

const testSecret = "0123456789abcdef0123456789abcdef"

func newTestService(repo Repository) (*Service, *auth.TokenManager) {
	tm := auth.NewTokenManager(testSecret, "test-issuer", "test-audience", 15*time.Minute)
	svc := NewService(repo, tm, ServiceOptions{BcryptCost: 4, AccessTTL: 15 * time.Minute, RefreshTTL: 24 * time.Hour})
	return svc, tm
}

func wantAppErr(t *testing.T, err error, status int, code string) *apperr.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %d %s, got nil", status, code)
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		t.Fatalf("expected *apperr.Error, got %T: %v", err, err)
	}
	if appErr.Status != status || appErr.Code != code {
		t.Fatalf("error = %d %s, want %d %s", appErr.Status, appErr.Code, status, code)
	}
	return appErr
}

func TestRegisterAndLogin(t *testing.T) {
	repo := newFakeRepo()
	svc, tm := newTestService(repo)
	ctx := context.Background()

	user, err := svc.Register(ctx, RegisterInput{Email: "  Arshad@Example.COM ", Password: "s3cret-pass", DisplayName: "  Arshad  "})
	if err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	if user.Email != "arshad@example.com" || user.DisplayName != "Arshad" {
		t.Errorf("input was not normalized: %+v", user)
	}
	if len(user.Roles) != 1 || user.Roles[0] != RoleUser {
		t.Errorf("Roles = %v, want [user]", user.Roles)
	}
	if user.PasswordHash == "s3cret-pass" || !auth.VerifyPassword(user.PasswordHash, "s3cret-pass") {
		t.Error("password was not stored as a verifiable bcrypt hash")
	}

	res, err := svc.Login(ctx, LoginInput{Email: "ARSHAD@example.com", Password: "s3cret-pass"})
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	if res.Tokens.TokenType != "Bearer" || res.Tokens.AccessToken == "" || res.Tokens.RefreshToken == "" {
		t.Errorf("unexpected tokens: %+v", res.Tokens)
	}
	if res.Tokens.ExpiresIn != 900 || res.Tokens.RefreshExpiresIn != 86400 {
		t.Errorf("unexpected expiries: %+v", res.Tokens)
	}
	principal, err := tm.Verify(res.Tokens.AccessToken)
	if err != nil {
		t.Fatalf("issued access token does not verify: %v", err)
	}
	if principal.UserID != user.ID || len(principal.Roles) != 1 || principal.Roles[0] != RoleUser {
		t.Errorf("unexpected principal: %+v", principal)
	}

	// Only the hash of the refresh token is persisted.
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.sessions) != 1 {
		t.Fatalf("sessions stored = %d, want 1", len(repo.sessions))
	}
	for _, s := range repo.sessions {
		if s.TokenHash == res.Tokens.RefreshToken {
			t.Error("raw refresh token was stored")
		}
		if s.TokenHash != auth.HashToken(res.Tokens.RefreshToken) {
			t.Error("stored hash does not match the returned refresh token")
		}
	}
}

func TestRegisterValidation(t *testing.T) {
	svc, _ := newTestService(newFakeRepo())
	ctx := context.Background()

	cases := []struct {
		name      string
		in        RegisterInput
		wantField string
	}{
		{"invalid email", RegisterInput{Email: "not-an-email", Password: "password123", DisplayName: "A"}, "email"},
		{"short password", RegisterInput{Email: "a@example.com", Password: "short", DisplayName: "A"}, "password"},
		{"long password", RegisterInput{Email: "a@example.com", Password: strings.Repeat("x", 73), DisplayName: "A"}, "password"},
		{"empty name", RegisterInput{Email: "a@example.com", Password: "password123", DisplayName: "   "}, "display_name"},
		{"long name", RegisterInput{Email: "a@example.com", Password: "password123", DisplayName: strings.Repeat("n", 101)}, "display_name"},
		{"multiple problems", RegisterInput{Email: "bad", Password: "x", DisplayName: ""}, "email"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Register(ctx, tc.in)
			appErr := wantAppErr(t, err, 422, "validation_error")
			found := false
			for _, d := range appErr.Details {
				if d.Field == tc.wantField {
					found = true
				}
			}
			if !found {
				t.Errorf("details %+v do not mention field %q", appErr.Details, tc.wantField)
			}
		})
	}
}

func TestRegisterDuplicateEmailIsCaseInsensitive(t *testing.T) {
	repo := newFakeRepo()
	svc, _ := newTestService(repo)
	ctx := context.Background()

	if _, err := svc.Register(ctx, RegisterInput{Email: "dup@example.com", Password: "password123", DisplayName: "One"}); err != nil {
		t.Fatalf("first Register() error = %v", err)
	}
	_, err := svc.Register(ctx, RegisterInput{Email: "DUP@example.com", Password: "password123", DisplayName: "Two"})
	wantAppErr(t, err, 409, "email_taken")
}

func TestLoginFailures(t *testing.T) {
	repo := newFakeRepo()
	svc, _ := newTestService(repo)
	ctx := context.Background()
	if _, err := svc.Register(ctx, RegisterInput{Email: "user@example.com", Password: "password123", DisplayName: "User"}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	_, err := svc.Login(ctx, LoginInput{Email: "user@example.com", Password: "wrong-password"})
	wantAppErr(t, err, 401, "invalid_credentials")

	// Unknown account and wrong password must be indistinguishable.
	_, err = svc.Login(ctx, LoginInput{Email: "nobody@example.com", Password: "password123"})
	wantAppErr(t, err, 401, "invalid_credentials")

	_, err = svc.Login(ctx, LoginInput{Email: "", Password: ""})
	wantAppErr(t, err, 422, "validation_error")

	repo.mu.Lock()
	sessions := len(repo.sessions)
	repo.mu.Unlock()
	if sessions != 0 {
		t.Errorf("failed logins created %d sessions", sessions)
	}
}

func TestRefreshRotationAndReuseDetection(t *testing.T) {
	repo := newFakeRepo()
	svc, tm := newTestService(repo)
	ctx := context.Background()
	if _, err := svc.Register(ctx, RegisterInput{Email: "user@example.com", Password: "password123", DisplayName: "User"}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	login, err := svc.Login(ctx, LoginInput{Email: "user@example.com", Password: "password123"})
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}

	rotated, err := svc.Refresh(ctx, login.Tokens.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if rotated.RefreshToken == login.Tokens.RefreshToken {
		t.Error("refresh token was not rotated")
	}
	if rotated.AccessToken == login.Tokens.AccessToken {
		t.Error("access token was not re-issued")
	}
	if _, err := tm.Verify(rotated.AccessToken); err != nil {
		t.Errorf("rotated access token does not verify: %v", err)
	}

	// Replaying the old token is treated as reuse and revokes the whole family.
	_, err = svc.Refresh(ctx, login.Tokens.RefreshToken)
	wantAppErr(t, err, 401, "refresh_token_reused")

	// The newest token is now invalid too, because its family was revoked.
	_, err = svc.Refresh(ctx, rotated.RefreshToken)
	wantAppErr(t, err, 401, "refresh_token_reused")

	repo.mu.Lock()
	defer repo.mu.Unlock()
	for id, s := range repo.sessions {
		if s.RevokedAt == nil {
			t.Errorf("session %s is still active after reuse detection", id)
		}
	}
}

func TestRefreshExpiredAndUnknown(t *testing.T) {
	repo := newFakeRepo()
	svc, _ := newTestService(repo)
	ctx := context.Background()
	if _, err := svc.Register(ctx, RegisterInput{Email: "user@example.com", Password: "password123", DisplayName: "User"}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	login, _ := svc.Login(ctx, LoginInput{Email: "user@example.com", Password: "password123"})

	_, err := svc.Refresh(ctx, "unknown-token")
	wantAppErr(t, err, 401, "unauthorized")

	_, err = svc.Refresh(ctx, "   ")
	wantAppErr(t, err, 401, "unauthorized")

	// Move the clock past the refresh TTL.
	svc.now = func() time.Time { return time.Now().UTC().Add(25 * time.Hour) }
	_, err = svc.Refresh(ctx, login.Tokens.RefreshToken)
	wantAppErr(t, err, 401, "unauthorized")
}

func TestRefreshRotationConflictRevokesFamily(t *testing.T) {
	repo := newFakeRepo()
	svc, _ := newTestService(repo)
	ctx := context.Background()
	if _, err := svc.Register(ctx, RegisterInput{Email: "user@example.com", Password: "password123", DisplayName: "User"}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	login, _ := svc.Login(ctx, LoginInput{Email: "user@example.com", Password: "password123"})

	// Simulate losing the rotation race in the repository.
	repo.rotateForce = true
	_, err := svc.Refresh(ctx, login.Tokens.RefreshToken)
	wantAppErr(t, err, 401, "refresh_token_reused")

	repo.mu.Lock()
	defer repo.mu.Unlock()
	for id, s := range repo.sessions {
		if s.RevokedAt == nil {
			t.Errorf("session %s is still active after rotation conflict", id)
		}
	}
}

func TestConcurrentRefreshOnlyOneWins(t *testing.T) {
	repo := newFakeRepo()
	svc, _ := newTestService(repo)
	ctx := context.Background()
	if _, err := svc.Register(ctx, RegisterInput{Email: "user@example.com", Password: "password123", DisplayName: "User"}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	login, _ := svc.Login(ctx, LoginInput{Email: "user@example.com", Password: "password123"})

	const n = 8
	var wg sync.WaitGroup
	results := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.Refresh(ctx, login.Tokens.RefreshToken)
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		wantAppErr(t, err, 401, "refresh_token_reused")
	}
	if successes != 1 {
		t.Errorf("successful concurrent refreshes = %d, want exactly 1", successes)
	}
}

func TestLogout(t *testing.T) {
	repo := newFakeRepo()
	svc, _ := newTestService(repo)
	ctx := context.Background()
	user, _ := svc.Register(ctx, RegisterInput{Email: "user@example.com", Password: "password123", DisplayName: "User"})
	other, _ := svc.Register(ctx, RegisterInput{Email: "other@example.com", Password: "password123", DisplayName: "Other"})

	first, _ := svc.Login(ctx, LoginInput{Email: "user@example.com", Password: "password123"})
	second, _ := svc.Login(ctx, LoginInput{Email: "user@example.com", Password: "password123"})

	// Another user cannot revoke this session.
	if err := svc.Logout(ctx, other.ID, first.Tokens.RefreshToken); err != nil {
		t.Fatalf("Logout(other) error = %v", err)
	}
	if _, err := svc.Refresh(ctx, first.Tokens.RefreshToken); err != nil {
		t.Fatalf("session was revoked by another user: %v", err)
	}

	// The owner revokes one of the two sessions (first was rotated above, so
	// log in again for a fresh one).
	third, _ := svc.Login(ctx, LoginInput{Email: "user@example.com", Password: "password123"})
	if err := svc.Logout(ctx, user.ID, second.Tokens.RefreshToken); err != nil {
		t.Fatalf("Logout() error = %v", err)
	}
	// Revoked token reuse is detected.
	_, err := svc.Refresh(ctx, second.Tokens.RefreshToken)
	wantAppErr(t, err, 401, "refresh_token_reused")

	// Other sessions are untouched and logout is idempotent.
	if _, err := svc.Refresh(ctx, third.Tokens.RefreshToken); err != nil {
		t.Errorf("unrelated session was revoked: %v", err)
	}
	if err := svc.Logout(ctx, user.ID, "unknown-token"); err != nil {
		t.Errorf("Logout(unknown) error = %v", err)
	}
	if err := svc.Logout(ctx, user.ID, ""); err != nil {
		t.Errorf("Logout(empty) error = %v", err)
	}
}

func TestMe(t *testing.T) {
	svc, _ := newTestService(newFakeRepo())
	ctx := context.Background()
	user, _ := svc.Register(ctx, RegisterInput{Email: "user@example.com", Password: "password123", DisplayName: "User"})

	got, err := svc.Me(ctx, user.ID)
	if err != nil {
		t.Fatalf("Me() error = %v", err)
	}
	if got.ID != user.ID || got.Email != "user@example.com" {
		t.Errorf("unexpected user: %+v", got)
	}
	_, err = svc.Me(ctx, uuid.New())
	wantAppErr(t, err, 401, "unauthorized")
}

func TestServiceGeneratesUniqueIDs(t *testing.T) {
	repo := newFakeRepo()
	svc, _ := newTestService(repo)
	ctx := context.Background()
	seen := map[uuid.UUID]bool{}
	for i := 0; i < 5; i++ {
		u, err := svc.Register(ctx, RegisterInput{Email: fmt.Sprintf("u%d@example.com", i), Password: "password123", DisplayName: "U"})
		if err != nil {
			t.Fatalf("Register() error = %v", err)
		}
		if seen[u.ID] {
			t.Fatalf("duplicate user id %s", u.ID)
		}
		seen[u.ID] = true
	}
}
