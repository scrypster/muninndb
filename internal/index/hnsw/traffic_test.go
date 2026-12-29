package hnsw

import (
	"context"
	"testing"
	"time"
)

func TestTrafficDuringCommit(t *testing.T) {
	ws := [8]byte{1}
	reg, _, c, gate := repairAt(t, "precommit", ws)
	defer reg.Close()
	done := make(chan error, 2)
	received := 0
	defer func() {
		close(gate.release)
		for received < 2 {
			<-done
			received++
		}
	}()
	go func() { _, err := reg.Search(context.Background(), ws, c.vecs[0], 10); done <- err }()
	go func() { done <- reg.Insert(context.Background(), ws, [16]byte{1}, c.vecs[1]) }()
	for range 2 {
		select {
		case err := <-done:
			received++
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("live traffic blocked by paused generation commit")
		}
	}
}
