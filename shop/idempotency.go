package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Idempotency-Key support (GEN-07).
// Table idempotency_keys: see db/01-shop.sql.

const opCreateOrder = "POST /api/orders"

type storedResponse struct {
	hash string
	code *int // nil while the first request is still running
	body []byte
}

// requestHash is the sha256 of the request in a fixed field order.
func requestHash(in orderRequest) string {
	b, _ := json.Marshal(in)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// findKey looks for a key that was used before.
func findKey(ctx context.Context, q dbtx, key, op string) (prev storedResponse, found bool, err error) {
	err = q.QueryRow(ctx,
		`SELECT request_hash, status_code, response_body FROM idempotency_keys WHERE key = $1 AND operation = $2`,
		key, op).Scan(&prev.hash, &prev.code, &prev.body)
	if errors.Is(err, pgx.ErrNoRows) {
		return prev, false, nil
	}
	return prev, err == nil, err
}

// saveKey remembers the answer, so a retry with the same key gets the same answer.
func saveKey(ctx context.Context, q dbtx, key, op, hash string, resp response) error {
	_, err := q.Exec(ctx,
		`INSERT INTO idempotency_keys (key, operation, request_hash, status_code, response_body)
		 VALUES ($1, $2, $3, $4, $5) ON CONFLICT (key, operation) DO NOTHING`,
		key, op, hash, resp.code, resp.body)
	return err
}

// replay answers a request whose key was used before.
func replay(prev storedResponse) response {
	return response{code: *prev.code, body: prev.body}
}
