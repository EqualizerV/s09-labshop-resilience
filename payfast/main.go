// PayFast is a fake card payment provider for the LabShop exercise.
// Do not change this program: it plays a company you do not control.
//
// It keeps a charge per Idempotency-Key, like real providers do: the same key
// with the same body gets the stored charge back, not a second charge.
// The /admin endpoints are for chaos.sh and are not part of the "real" API.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// declinedCard is always declined, like the test cards of real providers.
const declinedCard = "4000000000000002"

type charge struct {
	ID          string    `json:"id"`
	Key         string    `json:"idempotency_key"`
	OrderID     int64     `json:"order_id"`
	AmountCents int       `json:"amount_cents"`
	Card        string    `json:"-"`
	Status      string    `json:"status"` // succeeded or declined
	CreatedAt   time.Time `json:"created_at"`
}

// request is one call to POST /v1/charges, kept so chaos.sh can count them.
type request struct {
	OrderID int64
	Card    string
	Code    int
}

type payfast struct {
	mu         sync.Mutex
	seq        int
	byKey      map[string]*charge
	charges    []*charge
	requests   []request
	failNext   int
	failStatus int
}

func main() {
	health := flag.Bool("healthcheck", false, "check /ready and exit")
	flag.Parse()
	if *health {
		os.Exit(healthcheck("9090"))
	}

	p := &payfast{byKey: map[string]*charge{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /v1/charges", p.create)
	mux.HandleFunc("GET /v1/charges", p.list)
	mux.HandleFunc("GET /admin/requests", p.stats)
	mux.HandleFunc("POST /admin/chaos", p.chaos)
	mux.HandleFunc("POST /admin/reset", p.reset)

	log.Println("payfast listening on :9090")
	log.Fatal(http.ListenAndServe(":9090", mux))
}

// POST /v1/charges  {"order_id": 1, "amount_cents": 700, "card": "4242..."}
func (p *payfast) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OrderID     int64  `json:"order_id"`
		AmountCents int    `json:"amount_cents"`
		Card        string `json:"card"`
	}
	key := r.Header.Get("Idempotency-Key")
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || key == "" || in.OrderID == 0 || in.AmountCents <= 0 || in.Card == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_request",
			"message": "Idempotency-Key header, order_id, amount_cents and card are required",
		})
		return
	}

	time.Sleep(250 * time.Millisecond) // talking to the card network

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.failNext > 0 {
		p.failNext--
		p.record(in.OrderID, in.Card, p.failStatus)
		log.Printf("order=%d answered %d (chaos)", in.OrderID, p.failStatus)
		writeJSON(w, p.failStatus, map[string]string{"error": "temporarily_unavailable"})
		return
	}

	if c, ok := p.byKey[key]; ok {
		if c.OrderID != in.OrderID || c.AmountCents != in.AmountCents || c.Card != in.Card {
			p.record(in.OrderID, in.Card, http.StatusConflict)
			writeJSON(w, http.StatusConflict, map[string]string{"error": "idempotency_key_reused"})
			return
		}
		code := http.StatusOK
		if c.Status == "declined" {
			code = http.StatusPaymentRequired
		}
		p.record(in.OrderID, in.Card, code)
		log.Printf("order=%d key=%s replayed %s", in.OrderID, key, c.ID)
		w.Header().Set("Idempotent-Replayed", "true")
		writeJSON(w, code, c)
		return
	}

	p.seq++
	c := &charge{
		ID:          fmt.Sprintf("ch_%06d", p.seq),
		Key:         key,
		OrderID:     in.OrderID,
		AmountCents: in.AmountCents,
		Card:        in.Card,
		Status:      "succeeded",
		CreatedAt:   time.Now().UTC(),
	}
	code := http.StatusCreated
	if in.Card == declinedCard {
		c.Status = "declined"
		code = http.StatusPaymentRequired
	}
	p.byKey[key] = c
	if c.Status == "succeeded" {
		p.charges = append(p.charges, c)
	}
	p.record(in.OrderID, in.Card, code)
	log.Printf("order=%d key=%s %s %s amount=%d", in.OrderID, key, c.ID, c.Status, c.AmountCents)
	writeJSON(w, code, c)
}

// GET /v1/charges?order_id=1  lists the charges made for one order.
func (p *payfast) list(w http.ResponseWriter, r *http.Request) {
	orderID, _ := strconv.ParseInt(r.URL.Query().Get("order_id"), 10, 64)
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []*charge{}
	for _, c := range p.byKey {
		if c.OrderID == orderID {
			out = append(out, c)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"charges": out})
}

// GET /admin/requests?order_id=1  or  ?card=4242...
// How many times PayFast was called, and how many cards were really charged.
func (p *payfast) stats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orderID, _ := strconv.ParseInt(q.Get("order_id"), 10, 64)
	card := q.Get("card")
	match := func(o int64, c string) bool {
		return (orderID == 0 || o == orderID) && (card == "" || c == card)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	requests, charges, total := 0, 0, 0
	for _, rq := range p.requests {
		if match(rq.OrderID, rq.Card) {
			requests++
		}
	}
	for _, c := range p.charges {
		if match(c.OrderID, c.Card) {
			charges++
			total += c.AmountCents
		}
	}
	writeJSON(w, http.StatusOK, map[string]int{"requests": requests, "charges": charges, "charged_cents": total})
}

// POST /admin/chaos  {"fail_next": 2, "fail_status": 503}
// The next N charge requests fail without charging anything.
func (p *payfast) chaos(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FailNext   int `json:"fail_next"`
		FailStatus int `json:"fail_status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	if in.FailStatus == 0 {
		in.FailStatus = http.StatusServiceUnavailable
	}
	p.mu.Lock()
	p.failNext, p.failStatus = in.FailNext, in.FailStatus
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, in)
}

func (p *payfast) reset(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.failNext = 0
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"chaos": "off"})
}

func (p *payfast) record(orderID int64, card string, code int) {
	p.requests = append(p.requests, request{OrderID: orderID, Card: card, Code: code})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func healthcheck(port string) int {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://localhost:" + port + "/ready")
	if err != nil || resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
