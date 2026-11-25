package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	exchange         = "labshop.events"
	routingOrderPaid = "shop.OrderPaid"
)

// event is the envelope every LabShop event uses.
type event struct {
	EventID    string    `json:"event_id"`
	Type       string    `json:"type"`
	OccurredAt time.Time `json:"occurred_at"`
	Producer   string    `json:"producer"`
	Data       any       `json:"data"`
}

func orderPaid(o order) event {
	return event{
		EventID:    newID(),
		Type:       "OrderPaid",
		OccurredAt: time.Now().UTC(),
		Producer:   "shop",
		Data:       map[string]any{"order_id": o.ID, "item_id": o.ItemID, "qty": o.Qty},
	}
}

// insertEvent writes an event to the outbox table.
// Call it in the same transaction as the change the event describes;
// the relay publishes it later.
func insertEvent(ctx context.Context, q dbtx, routingKey string, ev event) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx,
		`INSERT INTO outbox (event_id, routing_key, payload) VALUES ($1, $2, $3)`,
		ev.EventID, routingKey, payload)
	return err
}

// runRelay publishes unsent outbox rows, oldest first, every half second.
func (s *server) runRelay(ctx context.Context) {
	for {
		time.Sleep(500 * time.Millisecond)
		n, err := s.relayOnce(ctx)
		if err != nil {
			log.Printf("outbox relay: %v (will retry)", err)
			time.Sleep(time.Second)
		} else if n > 0 {
			log.Printf("outbox relay: published %d event(s)", n)
		}
	}
}

func (s *server) relayOnce(ctx context.Context) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx,
		`SELECT id, event_id::text, routing_key, payload FROM outbox
		 WHERE published_at IS NULL ORDER BY id LIMIT 50 FOR UPDATE SKIP LOCKED`)
	if err != nil {
		return 0, err
	}
	type row struct {
		id      int64
		eventID string
		key     string
		payload []byte
	}
	var todo []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.eventID, &r.key, &r.payload); err != nil {
			return 0, err
		}
		todo = append(todo, r)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var done []int64
	for _, r := range todo {
		if err := s.events.Publish(ctx, r.key, r.eventID, r.payload); err != nil {
			break // keep the rest for the next round
		}
		done = append(done, r.id)
	}
	if len(done) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE outbox SET published_at = now() WHERE id = ANY($1)`, done); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	if len(done) < len(todo) {
		return len(done), errors.New("broker unavailable")
	}
	return len(done), nil
}

// Publisher sends messages to RabbitMQ with publisher confirms.
// It connects lazily and reconnects after the broker comes back.
type Publisher struct {
	url  string
	mu   sync.Mutex
	conn *amqp.Connection
	ch   *amqp.Channel
}

func NewPublisher(url string) *Publisher { return &Publisher{url: url} }

// Publish returns nil only after the broker confirmed the message.
func (p *Publisher) Publish(ctx context.Context, routingKey, messageID string, body []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.connect(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conf, err := p.ch.PublishWithDeferredConfirmWithContext(ctx, exchange, routingKey, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    messageID,
		Timestamp:    time.Now(),
		Body:         body,
	})
	if err != nil {
		p.close()
		return err
	}
	ok, err := conf.WaitContext(ctx)
	if err != nil || !ok {
		p.close()
		return errors.New("broker did not confirm the message")
	}
	return nil
}

func (p *Publisher) connect() error {
	if p.conn != nil && !p.conn.IsClosed() && p.ch != nil && !p.ch.IsClosed() {
		return nil
	}
	p.close()
	conn, err := amqp.DialConfig(p.url, amqp.Config{Dial: amqp.DefaultDial(2 * time.Second)})
	if err != nil {
		return err
	}
	ch, err := conn.Channel()
	if err == nil {
		err = ch.Confirm(false)
	}
	if err == nil {
		err = ch.ExchangeDeclare(exchange, "topic", true, false, false, false, nil)
	}
	if err != nil {
		conn.Close()
		return err
	}
	p.conn, p.ch = conn, ch
	return nil
}

func (p *Publisher) close() {
	if p.conn != nil {
		p.conn.Close()
	}
	p.conn, p.ch = nil, nil
}
