package store

import "time"

// Queue message states (core/queue; migration 00009).
const (
	QueueReady    = "ready"    // waiting, visible from VisibleAt
	QueueInflight = "inflight" // received; hidden until VisibleAt (the visibility timeout)
	QueueDead     = "dead"     // out of attempts: the dead-letter queue
)

// QueueMessage is one message of the table-backed queue.
type QueueMessage struct {
	ID          string    `json:"id"`
	Queue       string    `json:"queue"` // scoped name, e.g. "<environment id>/orders"
	State       string    `json:"state"`
	Body        string    `json:"body"`
	Attempts    int       `json:"attempts"`
	MaxAttempts int       `json:"maxAttempts"`
	Receipt     string    `json:"-"` // the lease of the current receive; ack and nack must present it
	LastError   string    `json:"lastError,omitempty"`
	VisibleAt   time.Time `json:"visibleAt"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// QueueStats counts one queue's messages by state.
type QueueStats struct {
	Queue         string     `json:"queue"`
	Ready         int        `json:"ready" doc:"Visible now."`
	Delayed       int        `json:"delayed" doc:"Ready but waiting for a retry delay."`
	Inflight      int        `json:"inflight"`
	Dead          int        `json:"dead"`
	OldestReadyAt *time.Time `json:"oldestReadyAt,omitempty"`
}
