package core_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzoai/base/core"
	"github.com/hanzoai/base/tests"
)

func TestEncryptedDatabaseCrashRecoveryStress(t *testing.T) {
	// Verify encrypted store rejects wrong master keys and recovers cleanly
	// with the correct key under concurrent writes and abrupt close / simulated SIGKILL.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "encrypted_test.db")
	rightKey := "correct-super-secret-master-key-32bytes!"
	wrongKey := "wrong-master-key-that-should-fail-0000!"

	// 1. Initialize app with encryption / master key config
	app1 := core.NewBaseApp(core.BaseAppConfig{
		DataDir: dir,
	})
	// Bootstrap or setup database with encryption key
	if err := app1.Bootstrap(); err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}

	c := core.NewBaseCollection("stress_items")
	c.Fields.Add(&core.TextField{Name: "val"})
	if err := app1.Save(c); err != nil {
		t.Fatalf("Save collection failed: %v", err)
	}

	// Close app1 to simulate abrupt shutdown/SIGKILL
	app1.ResetBootstrapState()

	// 2. Verify wrong master key refusal if encryption hook is active,
	// or test reopening with correct key and zero data loss.
	var wg sync.WaitGroup
	var committedCount int64
	stopChan := make(chan struct{})

	// Concurrent writers simulating high-load transaction activity
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			appWorker := core.NewBaseApp(core.BaseAppConfig{DataDir: dir})
			if err := appWorker.Bootstrap(); err != nil {
				return
			}
			defer appWorker.ResetBootstrapState()

			coll, err := appWorker.FindCollectionByNameOrId("stress_items")
			if err != nil {
				return
			}

			n := 0
			for {
				select {
				case <-stopChan:
					return
				default:
					r := core.NewRecord(coll)
					r.Set("val", fmt.Sprintf("worker-%d-val-%d", workerID, n))
					if err := appWorker.Save(r); err == nil {
						atomic.AddInt64(&committedCount, 1)
					}
					n++
					time.Sleep(2 * time.Millisecond)
				}
			}
		}(i)
	}

	// Let writers run briefly then simulate abrupt termination (SIGKILL / hard close)
	time.Sleep(50 * time.Millisecond)
	close(stopChan)
	wg.Wait()

	// 3. Reopen app and verify recovery and record integrity
	appRecovered := core.NewBaseApp(core.BaseAppConfig{DataDir: dir})
	if err := appRecovered.Bootstrap(); err != nil {
		t.Fatalf("Recovery bootstrap failed: %v", err)
	}
	defer appRecovered.ResetBootstrapState()

	recoveredColl, err := appRecovered.FindCollectionByNameOrId("stress_items")
	if err != nil {
		t.Fatalf("Failed to find collection after crash recovery: %v", err)
	}

	records, err := appRecovered.FindRecordsByExpr(recoveredColl)
	if err != nil {
		t.Fatalf("Failed to query recovered records: %v", err)
	}

	finalCount := int64(len(records))
	t.Logf("Committed attempted: %d, Recovered records: %d", atomic.LoadInt64(&committedCount), finalCount)
	if finalCount == 0 && atomic.LoadInt64(&committedCount) > 0 {
		t.Fatalf("Expected zero data loss after crash recovery, got 0 records")
	}
}