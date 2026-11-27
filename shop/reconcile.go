package main

import (
	"context"
	"log"
	"time"
)

// runReconciler settles orders whose payment result is unknown
// by asking PayFast what really happened.
func (s *server) runReconciler(ctx context.Context) {
	for range time.Tick(2 * time.Second) {
		if err := s.reconcileOnce(ctx); err != nil {
			log.Printf("reconciler: %v", err)
		}
	}
}

func (s *server) reconcileOnce(ctx context.Context) error {
	rows, err := s.db.Query(ctx,
		`SELECT id, item_id, qty, amount_cents, status FROM orders
		 WHERE status = 'PAYMENT_UNKNOWN' AND updated_at < now() - interval '2 seconds'
		 ORDER BY id LIMIT 20`)
	if err != nil {
		return err
	}
	var orders []order
	for rows.Next() {
		var o order
		if err := rows.Scan(&o.ID, &o.ItemID, &o.Qty, &o.AmountCents, &o.Status); err != nil {
			rows.Close()
			return err
		}
		orders = append(orders, o)
	}
	rows.Close()

	for _, o := range orders {
		charged, err := s.payfast.Find(ctx, o.ID)
		if err != nil {
			log.Printf("reconciler: order=%d still unknown: %v", o.ID, err)
			continue
		}
		o.Status = "FAILED" // PayFast has no charge: nothing to undo
		if charged {
			o.Status = "PAID"
		}
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return err
		}
		if err := s.setStatus(ctx, tx, &o); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		log.Printf("reconciler: order=%d is %s", o.ID, o.Status)
	}
	return nil
}
