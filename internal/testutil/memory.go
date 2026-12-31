// Package testutil provides in-memory implementations of the repository ports
// for router-level tests. It is imported only by tests.
package testutil

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/identity"
	"github.com/Arshad1996/go-microservices-platform/internal/orders"
)

// IdentityRepo is an in-memory identity.Repository with the same semantics as
// the PostgreSQL implementation.
type IdentityRepo struct {
	mu                sync.Mutex
	users             map[uuid.UUID]identity.User
	sessions          map[uuid.UUID]*identity.Session
	FindUserByIDCalls int
}

// NewIdentityRepo creates an empty repository.
func NewIdentityRepo() *IdentityRepo {
	return &IdentityRepo{users: map[uuid.UUID]identity.User{}, sessions: map[uuid.UUID]*identity.Session{}}
}

func (r *IdentityRepo) CreateUser(_ context.Context, u *identity.User) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.users {
		if strings.EqualFold(existing.Email, u.Email) {
			return identity.ErrEmailTaken
		}
	}
	cp := *u
	cp.Roles = append([]string(nil), u.Roles...)
	r.users[u.ID] = cp
	return nil
}

func (r *IdentityRepo) FindUserByEmail(_ context.Context, email string) (*identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range r.users {
		if strings.EqualFold(u.Email, email) {
			cp := u
			return &cp, nil
		}
	}
	return nil, identity.ErrNotFound
}

func (r *IdentityRepo) FindUserByID(_ context.Context, id uuid.UUID) (*identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.FindUserByIDCalls++
	u, ok := r.users[id]
	if !ok {
		return nil, identity.ErrNotFound
	}
	cp := u
	return &cp, nil
}

func (r *IdentityRepo) CreateSession(_ context.Context, s *identity.Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *s
	r.sessions[s.ID] = &cp
	return nil
}

func (r *IdentityRepo) FindSessionByTokenHash(_ context.Context, hash string) (*identity.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sessions {
		if s.TokenHash == hash {
			cp := *s
			return &cp, nil
		}
	}
	return nil, identity.ErrSessionNotFound
}

func (r *IdentityRepo) RotateSession(_ context.Context, oldSessionID uuid.UUID, newSession *identity.Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	old, ok := r.sessions[oldSessionID]
	if !ok || old.RevokedAt != nil {
		return identity.ErrSessionConflict
	}
	now := time.Now()
	old.RevokedAt = &now
	replacedBy := newSession.ID
	old.ReplacedBy = &replacedBy
	cp := *newSession
	r.sessions[newSession.ID] = &cp
	return nil
}

func (r *IdentityRepo) RevokeSession(_ context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[id]; ok && s.RevokedAt == nil {
		now := time.Now()
		s.RevokedAt = &now
	}
	return nil
}

func (r *IdentityRepo) RevokeFamily(_ context.Context, familyID uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sessions {
		if s.FamilyID == familyID && s.RevokedAt == nil {
			now := time.Now()
			s.RevokedAt = &now
		}
	}
	return nil
}

// OrdersRepo is an in-memory orders.Repository.
type OrdersRepo struct {
	mu          sync.Mutex
	orders      map[uuid.UUID]*orders.Order
	idem        map[string]*orders.IdempotencyRecord
	CreateCalls int
}

// NewOrdersRepo creates an empty repository.
func NewOrdersRepo() *OrdersRepo {
	return &OrdersRepo{orders: map[uuid.UUID]*orders.Order{}, idem: map[string]*orders.IdempotencyRecord{}}
}

func cloneOrder(o *orders.Order) *orders.Order {
	cp := *o
	cp.Items = append([]orders.Item(nil), o.Items...)
	return &cp
}

func (r *OrdersRepo) CreateOrder(_ context.Context, p orders.CreateOrderParams) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.CreateCalls++
	if p.IdempotencyKey != "" {
		k := p.Order.UserID.String() + "|" + orders.OperationCreateOrder + "|" + p.IdempotencyKey
		if _, exists := r.idem[k]; exists {
			return orders.ErrIdempotencyExists
		}
		r.idem[k] = &orders.IdempotencyRecord{
			RequestHash:    p.RequestHash,
			ResponseStatus: p.ResponseStatus,
			ResponseBody:   append([]byte(nil), p.ResponseBody...),
			CreatedAt:      p.Order.CreatedAt,
		}
	}
	r.orders[p.Order.ID] = cloneOrder(p.Order)
	return nil
}

// OrderIDs returns the IDs of all persisted orders (test assertions only).
func (r *OrdersRepo) OrderIDs() []uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]uuid.UUID, 0, len(r.orders))
	for id := range r.orders {
		ids = append(ids, id)
	}
	return ids
}

func (r *OrdersRepo) FindOrder(_ context.Context, userID, orderID uuid.UUID) (*orders.Order, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.orders[orderID]
	if !ok || o.UserID != userID {
		return nil, orders.ErrNotFound
	}
	return cloneOrder(o), nil
}

func (r *OrdersRepo) ListOrders(_ context.Context, userID uuid.UUID, limit int, cursor *orders.Cursor) ([]*orders.Order, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := make([]*orders.Order, 0)
	for _, o := range r.orders {
		if o.UserID != userID {
			continue
		}
		if cursor != nil {
			if o.CreatedAt.After(cursor.CreatedAt) {
				continue
			}
			if o.CreatedAt.Equal(cursor.CreatedAt) && o.ID.String() >= cursor.ID.String() {
				continue
			}
		}
		list = append(list, cloneOrder(o))
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.After(list[j].CreatedAt)
		}
		return list[i].ID.String() > list[j].ID.String()
	})
	if len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (r *OrdersRepo) FindIdempotency(_ context.Context, userID uuid.UUID, operation, key string) (*orders.IdempotencyRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.idem[userID.String()+"|"+operation+"|"+key]
	if !ok {
		return nil, orders.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}
