package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"
)

// ChargeResult is what we learned from PayFast.
type ChargeResult int

const (
	Charged     ChargeResult = iota // the card was charged
	Declined                        // PayFast said no: the card was declined
	Unavailable                     // nothing was charged: PayFast refused the connection or answered 5xx
	Unknown                         // the request may have reached PayFast, but no answer came back
)

const maxAttempts = 3

type PayFast struct {
	base   string
	client *http.Client
}

func NewPayFast(base string) *PayFast {
	ms, err := strconv.Atoi(env("PAYFAST_TIMEOUT_MS", "800"))
	if err != nil || ms <= 0 {
		log.Printf("payfast: PAYFAST_TIMEOUT_MS is not a positive number, using 800ms")
		ms = 800
	}
	return &PayFast{
		base:   base,
		client: &http.Client{Timeout: time.Duration(ms) * time.Millisecond},
	}
}

// Charge charges the card for one order.
// PayFast is sometimes flaky on the café wifi, so we try a few times.
func (p *PayFast) Charge(ctx context.Context, orderID int64, amountCents int, card string) ChargeResult {
	body, _ := json.Marshal(map[string]any{"order_id": orderID, "amount_cents": amountCents, "card": card})

	// One key for this order, reused by every attempt: a retry is the same
	// logical charge, so PayFast replays the first answer instead of charging
	// the card again.
	key := newID()

	result := Unavailable
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		code, err := p.post(ctx, key, body)
		var retry bool
		result, retry = classify(code, err)

		if !retry || attempt == maxAttempts {
			log.Printf("payfast order=%d attempt=%d result=%s next_wait=none", orderID, attempt, describe(code, err))
			break
		}
		wait := backoffDelay(attempt)
		log.Printf("payfast order=%d attempt=%d result=%s next_wait=%dms", orderID, attempt, describe(code, err), wait.Milliseconds())
		if !sleep(ctx, wait) {
			break
		}
	}
	return result
}

// classify says what one attempt taught us, and whether another try can help.
// A declined card (402) or a malformed request is an answer; a 5xx and a
// Timeout are accidents that retrying may fix.
func classify(code int, err error) (ChargeResult, bool) {
	switch {
	case err == nil && (code == http.StatusCreated || code == http.StatusOK):
		return Charged, false
	case err == nil && code == http.StatusPaymentRequired:
		return Declined, false
	case err != nil && refused(err):
		return Unavailable, true // the connection was never made: nothing was sent
	case err != nil:
		return Unknown, true // the request may have reached PayFast
	case retryableStatus(code):
		return Unavailable, true // PayFast answered, and charged nothing
	default:
		return Unavailable, false // a real answer; asking again would only repeat it
	}
}

// retryableStatus is the set of answers where nothing was charged and a
// later attempt has a chance: too many requests, or a gateway that is down.
func retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,  // 429
		http.StatusBadGateway,        // 502
		http.StatusServiceUnavailable, // 503
		http.StatusGatewayTimeout:    // 504
		return true
	}
	return false
}

// backoffDelay is exponential backoff with full jitter:
// random(0, min(1s, 200ms * 2^(attempt-1))).
// The randomness matters: without it every client retries at the same instant
// and the recovering server gets a second stampede.
func backoffDelay(attempt int) time.Duration {
	maxMS := int64(200) << (attempt - 1)
	if maxMS > 1000 {
		maxMS = 1000
	}
	return time.Duration(mathrand.Int64N(maxMS+1)) * time.Millisecond
}

// sleep waits, unless the caller gives up first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Find tells whether PayFast holds a successful charge for this order.
func (p *PayFast) Find(ctx context.Context, orderID int64) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+"/v1/charges?order_id="+strconv.FormatInt(orderID, 10), nil)
	if err != nil {
		return false, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("payfast answered %d", resp.StatusCode)
	}
	var out struct {
		Charges []struct {
			Status string `json:"status"`
		} `json:"charges"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, err
	}
	for _, c := range out.Charges {
		if c.Status == "succeeded" {
			return true, nil
		}
	}
	return false, nil
}

func (p *PayFast) post(ctx context.Context, key string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+"/v1/charges", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// refused means the connection was never made, so nothing was sent.
func refused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}

func describe(code int, err error) string {
	var ne net.Error
	switch {
	case err != nil && errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case err != nil && refused(err):
		return "refused"
	case err != nil:
		return "error"
	}
	return strconv.Itoa(code)
}

// newID returns a random UUID (version 4).
func newID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
