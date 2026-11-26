// LabShop kitchen. It listens for OrderPaid events and makes one ticket
// (one drink to prepare) per paid order.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	exchange = "labshop.events"
	queue    = "kitchen.order-paid"
	binding  = "shop.OrderPaid"
)

type envelope struct {
	EventID string `json:"event_id"`
	Type    string `json:"type"`
	Data    struct {
		OrderID int64 `json:"order_id"`
		ItemID  int   `json:"item_id"`
		Qty     int   `json:"qty"`
	} `json:"data"`
}

func main() {
	health := flag.Bool("healthcheck", false, "check /ready and exit")
	flag.Parse()
	port := env("PORT", "8082")
	if *health {
		os.Exit(healthcheck(port))
	}

	ctx := context.Background()
	db, err := pgxpool.New(ctx, env("DB_URL", "postgres://labshop:labshop@localhost:5432/kitchen"))
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		if err := db.Ping(r.Context()); err != nil {
			http.Error(w, "database not ready", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /tickets", func(w http.ResponseWriter, r *http.Request) {
		orderID, _ := strconv.ParseInt(r.URL.Query().Get("order_id"), 10, 64)
		var n int
		if err := db.QueryRow(r.Context(), `SELECT count(*) FROM tickets WHERE order_id = $1`, orderID).Scan(&n); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"order_id": orderID, "tickets": n})
	})
	go func() {
		log.Printf("kitchen listening on :%s", port)
		log.Fatal(http.ListenAndServe(":"+port, mux))
	}()

	url := env("AMQP_URL", "amqp://guest:guest@localhost:5672/")
	for {
		err := consume(ctx, db, url)
		log.Printf("consumer stopped: %v (reconnecting)", err)
		time.Sleep(2 * time.Second)
	}
}

func consume(ctx context.Context, db *pgxpool.Pool, url string) error {
	conn, err := amqp.DialConfig(url, amqp.Config{Dial: amqp.DefaultDial(2 * time.Second)})
	if err != nil {
		return err
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	if err := ch.ExchangeDeclare(exchange, "topic", true, false, false, false, nil); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare(queue, true, false, false, false, nil); err != nil {
		return err
	}
	if err := ch.QueueBind(queue, binding, exchange, false, nil); err != nil {
		return err
	}
	if err := ch.Qos(10, 0, false); err != nil {
		return err
	}
	msgs, err := ch.Consume(queue, "kitchen", true, false, false, false, nil)
	if err != nil {
		return err
	}
	log.Printf("consuming %s", queue)
	for d := range msgs {
		if err := handle(ctx, db, d.Body); err != nil {
			log.Printf("could not handle message %s: %v", d.MessageId, err)
		}
	}
	return errors.New("channel closed")
}

// handle makes a ticket for a paid order.
func handle(ctx context.Context, db *pgxpool.Pool, body []byte) error {
	var ev envelope
	if err := json.Unmarshal(body, &ev); err != nil || ev.Data.OrderID == 0 {
		log.Printf("dropping a malformed message: %s", body)
		return nil
	}
	if _, err := db.Exec(ctx, `INSERT INTO tickets (order_id, item_id, qty) VALUES ($1, $2, $3)`,
		ev.Data.OrderID, ev.Data.ItemID, ev.Data.Qty); err != nil {
		return err
	}
	log.Printf("ticket for order=%d (item %d x%d)", ev.Data.OrderID, ev.Data.ItemID, ev.Data.Qty)
	return nil
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func healthcheck(port string) int {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://localhost:" + port + "/ready")
	if err != nil || resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
