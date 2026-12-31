package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresRepository is the pgx implementation of Repository.
type PostgresRepository struct {
	pool *pgxpool.Pool
}

// NewPostgresRepository builds the repository over a pgx pool.
func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{pool: pool}
}

// CreateOrder writes order, items, idempotency record and outbox event in one
// transaction, so either all of them exist or none do.
func (r *PostgresRepository) CreateOrder(ctx context.Context, p CreateOrderParams) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin create order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	o := p.Order
	var idemKey *string
	if p.IdempotencyKey != "" {
		idemKey = &p.IdempotencyKey
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO orders (id, user_id, status, currency, total_minor, idempotency_key, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
		o.ID, o.UserID, o.Status, o.Currency, o.TotalMinor, idemKey, o.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert order: %w", err)
	}

	for _, it := range o.Items {
		_, err = tx.Exec(ctx,
			`INSERT INTO order_items (id, order_id, line_no, sku, name, quantity, unit_price_minor, line_total_minor, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			it.ID, o.ID, it.LineNo, it.SKU, it.Name, it.Quantity, it.UnitPriceMinor, it.LineTotalMinor, o.CreatedAt)
		if err != nil {
			return fmt.Errorf("insert order item: %w", err)
		}
	}

	if p.IdempotencyKey != "" {
		_, err = tx.Exec(ctx,
			`INSERT INTO idempotency_records (user_id, operation, idempotency_key, request_hash, response_status, response_body, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			o.UserID, OperationCreateOrder, p.IdempotencyKey, p.RequestHash, p.ResponseStatus, p.ResponseBody, o.CreatedAt)
		if err != nil {
			if isUniqueViolation(err) {
				return ErrIdempotencyExists
			}
			return fmt.Errorf("insert idempotency record: %w", err)
		}
	}

	headers, err := json.Marshal(p.Outbox.Headers)
	if err != nil {
		return fmt.Errorf("encode outbox headers: %w", err)
	}
	if p.Outbox.Headers == nil {
		headers = []byte("{}")
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO outbox_events (id, aggregate_type, aggregate_id, event_type, routing_key, payload, headers, created_at, next_attempt_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)`,
		p.Outbox.ID, p.Outbox.AggregateType, p.Outbox.AggregateID, p.Outbox.EventType, p.Outbox.RoutingKey,
		p.Outbox.Payload, headers, p.Outbox.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert outbox event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit create order: %w", err)
	}
	return nil
}

// FindOrder loads one order owned by userID with its items.
func (r *PostgresRepository) FindOrder(ctx context.Context, userID, orderID uuid.UUID) (*Order, error) {
	row := r.pool.QueryRow(ctx,
		`SELECT id, user_id, status, currency, total_minor, created_at, updated_at
		 FROM orders WHERE id = $1 AND user_id = $2`, orderID, userID)
	o, err := scanOrder(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("find order: %w", err)
	}
	orders := []*Order{o}
	if err := r.attachItems(ctx, orders); err != nil {
		return nil, err
	}
	return o, nil
}

// ListOrders returns orders for the owner newest first using keyset pagination.
func (r *PostgresRepository) ListOrders(ctx context.Context, userID uuid.UUID, limit int, cursor *Cursor) ([]*Order, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if cursor == nil {
		rows, err = r.pool.Query(ctx,
			`SELECT id, user_id, status, currency, total_minor, created_at, updated_at
			 FROM orders WHERE user_id = $1
			 ORDER BY created_at DESC, id DESC
			 LIMIT $2`, userID, limit)
	} else {
		rows, err = r.pool.Query(ctx,
			`SELECT id, user_id, status, currency, total_minor, created_at, updated_at
			 FROM orders WHERE user_id = $1 AND (created_at, id) < ($3, $4)
			 ORDER BY created_at DESC, id DESC
			 LIMIT $2`, userID, limit, cursor.CreatedAt, cursor.ID)
	}
	if err != nil {
		return nil, fmt.Errorf("list orders: %w", err)
	}
	defer rows.Close()

	result := make([]*Order, 0, limit)
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, fmt.Errorf("scan order: %w", err)
		}
		result = append(result, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate orders: %w", err)
	}
	if len(result) == 0 {
		return result, nil
	}
	if err := r.attachItems(ctx, result); err != nil {
		return nil, err
	}
	return result, nil
}

// FindIdempotency loads a stored idempotent response.
func (r *PostgresRepository) FindIdempotency(ctx context.Context, userID uuid.UUID, operation, key string) (*IdempotencyRecord, error) {
	row := r.pool.QueryRow(ctx,
		`SELECT request_hash, response_status, response_body, created_at
		 FROM idempotency_records
		 WHERE user_id = $1 AND operation = $2 AND idempotency_key = $3`,
		userID, operation, key)
	var rec IdempotencyRecord
	var body []byte
	if err := row.Scan(&rec.RequestHash, &rec.ResponseStatus, &body, &rec.CreatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("find idempotency record: %w", err)
	}
	rec.ResponseBody = body
	return &rec, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOrder(s rowScanner) (*Order, error) {
	var o Order
	if err := s.Scan(&o.ID, &o.UserID, &o.Status, &o.Currency, &o.TotalMinor, &o.CreatedAt, &o.UpdatedAt); err != nil {
		return nil, err
	}
	o.Items = []Item{}
	return &o, nil
}

// attachItems loads items for the given orders in one query and groups them
// by order, preserving line_no order.
func (r *PostgresRepository) attachItems(ctx context.Context, list []*Order) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	byID := make(map[uuid.UUID]*Order, len(list))
	for i, o := range list {
		ids[i] = o.ID.String()
		byID[o.ID] = o
	}
	rows, err := r.pool.Query(ctx,
		`SELECT id, order_id, line_no, sku, name, quantity, unit_price_minor, line_total_minor
		 FROM order_items
		 WHERE order_id = ANY($1::uuid[])
		 ORDER BY order_id, line_no`, ids)
	if err != nil {
		return fmt.Errorf("load order items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.ID, &it.OrderID, &it.LineNo, &it.SKU, &it.Name, &it.Quantity, &it.UnitPriceMinor, &it.LineTotalMinor); err != nil {
			return fmt.Errorf("scan order item: %w", err)
		}
		if o, ok := byID[it.OrderID]; ok {
			o.Items = append(o.Items, it)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate order items: %w", err)
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
