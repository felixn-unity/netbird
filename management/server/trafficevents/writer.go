package trafficevents

import (
	"context"
	"time"

	log "github.com/sirupsen/logrus"
)

const flushTimeout = 30 * time.Second

// runWriter commits queued events in batches and reports each result to its
// stream. It is the only writer, so seq values become visible in commit order
// and an export cursor never skips a row.
func runWriter(ctx context.Context, queue <-chan pending, store *eventStore) {
	ticker := time.NewTicker(batchMaxDelay)
	defer ticker.Stop()

	batch := make([]pending, 0, batchMaxEvents)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		writeBatch(store, batch)
		batch = batch[:0]
	}

	for {
		select {
		case <-ctx.Done():
			flush()
			return
		case p := <-queue:
			batch = append(batch, p)
			if len(batch) >= batchMaxEvents {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// writeBatch uses its own deadline so a shutdown still commits the last batch.
func writeBatch(store *eventStore, batch []pending) {
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()

	rows := make([]*eventRow, len(batch))
	for i, p := range batch {
		rows[i] = p.row
	}
	err := store.insert(ctx, rows)
	if err != nil {
		log.Errorf("traffic events: write %d events: %v", len(rows), err)
	}
	for _, p := range batch {
		p.notify(err)
	}
}
