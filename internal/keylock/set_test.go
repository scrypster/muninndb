package keylock

import (
	"testing"
	"testing/synctest"
)

func TestLockWaitsWithoutHoldingOtherKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var locks Set[string]
		release := locks.Lock("shared")
		acquired := make(chan struct{})
		go func() {
			unlock := locks.Lock("private", "shared", "shared")
			close(acquired)
			unlock()
		}()
		synctest.Wait()
		select {
		case <-acquired:
			t.Fatal("concurrent holders of a shared key")
		default:
		}
		unlock := locks.Lock("private")
		unlock()
		release()
		<-acquired
		synctest.Wait()
		if n := len(locks.held); n != 0 {
			t.Fatalf("%d keys retained after release", n)
		}
	})
}
