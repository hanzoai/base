//go:build linux && cgo && sqlcipher_recovery

package core_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanzoai/base/core"
	_ "github.com/hanzoai/base/migrations"
	"github.com/hanzoai/dbx"
	"github.com/hanzoai/sqlite"
	"golang.org/x/sync/errgroup"
)

const (
	recoveryCollection = "wal_recovery"
	recoveryWriters    = 4
	recoveryWrites     = 16
	recoverySignal     = "encrypted-wal-ready"
)

func TestSQLCipherWALRecovery(t *testing.T) {
	if !sqlite.CodecLinked() {
		t.Fatal("this test requires the live SQLCipher codec")
	}
	// Fixed test keys only. No user data or credentials are involved.
	key := bytes.Repeat([]byte{0x45}, 32)
	if dir := os.Getenv("BASE_WAL_RECOVERY_CHILD_DIR"); dir != "" {
		writeRecoveryRecords(t, dir, key)
		fmt.Println(recoverySignal)
		// The parent keeps stdin open until it kills this process.
		_, _ = io.Copy(io.Discard, os.Stdin)
		t.Fatal("writer exited without being killed")
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSQLCipherWALRecovery$")
	child.Env = append(os.Environ(), "BASE_WAL_RECOVERY_CHILD_DIR="+dir)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = child.Stdout
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})

	var output strings.Builder
	lines := bufio.NewScanner(stdout)
	for lines.Scan() && lines.Text() != recoverySignal {
		fmt.Fprintln(&output, lines.Text())
	}
	if lines.Text() != recoverySignal {
		t.Fatalf("writer did not finish committing: %v\n%s", lines.Err(), output.String())
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err = child.Wait()
	status, ok := child.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL || ctx.Err() != nil {
		t.Fatalf("expected a killed writer before the deadline, got %v (context: %v)", err, ctx.Err())
	}

	path := filepath.Join(dir, "data.db")
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) <= 32 || bytes.HasPrefix(raw, []byte("SQLite format 3")) ||
			bytes.Contains(raw, []byte(recoveryValue(0, 0))) {
			t.Fatalf("expected a populated encrypted file at %s", path+suffix)
		}
	}

	wrongKey := bytes.Repeat([]byte{0x54}, 32)
	db, err := sqlite.Open(path, sqlite.WithRawKey(wrongKey))
	if err == nil {
		var count int
		err = db.QueryRow("SELECT count(*) FROM " + recoveryCollection).Scan(&count)
		_ = db.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "file is not a database") {
		t.Fatalf("expected SQLCipher to reject the wrong key, got %v", err)
	}

	app := openRecoveryApp(t, dir, key)
	records, err := app.FindAllRecords(recoveryCollection)
	if err != nil {
		t.Fatal(err)
	}
	want := make(map[string]bool, recoveryWriters*recoveryWrites)
	for worker := range recoveryWriters {
		for row := range recoveryWrites {
			want[recoveryValue(worker, row)] = true
		}
	}
	for _, record := range records {
		value := record.GetString("payload")
		if !want[value] {
			t.Fatalf("unexpected or duplicate payload %q", value)
		}
		delete(want, value)
	}
	if len(want) != 0 {
		t.Fatalf("%d committed records missing after recovery", len(want))
	}
	t.Logf("recovered all %d committed records from the encrypted WAL", len(records))
}

func openRecoveryApp(t *testing.T, dir string, key []byte) *core.BaseApp {
	t.Helper()
	app := core.NewBaseApp(core.BaseAppConfig{
		DataDir: dir,
		DBConnect: func(path string) (*dbx.DB, error) {
			db, err := sqlite.Open(path, sqlite.WithRawKey(key))
			if err != nil {
				return nil, err
			}
			return dbx.NewFromDB(db.DB, "sqlite"), nil
		},
	})
	t.Cleanup(func() {
		if err := app.ResetBootstrapState(); err != nil {
			t.Error(err)
		}
	})
	if err := app.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	return app
}

func writeRecoveryRecords(t *testing.T, dir string, key []byte) {
	t.Helper()
	app := openRecoveryApp(t, dir, key)
	collection := core.NewBaseCollection(recoveryCollection)
	collection.Fields.Add(&core.TextField{Name: "payload", Required: true})
	if err := app.Save(collection); err != nil {
		t.Fatal(err)
	}

	if _, err := app.DB().NewQuery("PRAGMA wal_checkpoint(TRUNCATE)").Execute(); err != nil {
		t.Fatal(err)
	}

	var workers errgroup.Group
	start := make(chan struct{})
	for worker := range recoveryWriters {
		workers.Go(func() error {
			<-start
			for row := range recoveryWrites {
				record := core.NewRecord(collection)
				record.Set("payload", recoveryValue(worker, row))
				if err := app.Save(record); err != nil {
					return fmt.Errorf("save worker %d row %d: %w", worker, row, err)
				}
			}
			return nil
		})
	}
	workers.Go(func() error {
		<-start
		for range recoveryWrites {
			if _, err := app.FindAllRecords(recoveryCollection); err != nil {
				return fmt.Errorf("read during writes: %w", err)
			}
		}
		return nil
	})
	close(start)
	if err := workers.Wait(); err != nil {
		t.Fatal(err)
	}
}

func recoveryValue(worker, row int) string {
	return fmt.Sprintf("wal-recovery-payload-worker-%d-row-%d", worker, row)
}
