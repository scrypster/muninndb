package storage

// IdempotencyReceipt is the value stored at an idempotency key.
type IdempotencyReceipt struct {
	EngramID  string `json:"engram_id"`
	CreatedAt int64  `json:"created_at"` // unix nanos
}
