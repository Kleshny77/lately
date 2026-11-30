//go:build unix

package nutrition

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	backupTestOptIn    = "LATELY_TEST_POSTGRES_RESTORE"
	backupTestPort     = "5432"
	backupTestUser     = "backup_rehearsal"
	backupTestSourceDB = "backup_source"
	backupTestTargetDB = "backup_target"
	backupTestDate     = "2025-02-02"
	backupTestAccount  = "local-development"
)

func TestPostgresBackupRestore(t *testing.T) {
	if os.Getenv(backupTestOptIn) != "1" {
		t.Skip("set " + backupTestOptIn + "=1 to run the isolated PostgreSQL backup and restore")
	}
	runPostgresBackupRestore(t, nil)
}

func runPostgresBackupRestore(t *testing.T, original *backupTestOriginal) {
	t.Helper()
	binary := buildBackupTestAPI(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	sourceCluster, sourceAdmin := startBackupTestPostgres(t, ctx)
	if _, err := sourceAdmin.Exec(ctx, "CREATE DATABASE "+backupTestSourceDB+" TEMPLATE template0"); err != nil {
		t.Fatal(err)
	}
	source := sourceCluster.pool(t, ctx, backupTestSourceDB)
	imageDigest := strings.Repeat("ab", 32)
	if original != nil {
		imageDigest = original.imageDigest
	}
	fixture := seedBackupTestData(t, ctx, source, imageDigest)
	stockInput, stockResult := seedBackupStockRefinement(t, NewStore(source))
	originalExport := ""
	if original != nil {
		originalExport = writeBackupOriginalExport(t, sourceCluster.dir, fixture.current.ID, *original)
	}
	before := snapshotRecoveryRehearsal(t, source)
	archive := filepath.Join(sourceCluster.dir, "backup.dump")
	dumpArgs := append(sourceCluster.databaseArgs(backupTestSourceDB), "--format=custom", "--file", archive)
	dumpStarted := time.Now()
	sourceCluster.run(t, ctx, "pg_dump", dumpArgs...)
	dumpDuration := time.Since(dumpStarted)
	targetCluster, targetAdmin := startBackupTestPostgres(t, ctx)
	if _, err := targetAdmin.Exec(ctx, "CREATE DATABASE "+backupTestTargetDB+" TEMPLATE template0"); err != nil {
		t.Fatal(err)
	}
	restored := targetCluster.pool(t, ctx, backupTestTargetDB)
	restoreArgs := append(targetCluster.databaseArgs(backupTestTargetDB), "--single-transaction", "--exit-on-error", archive)
	verifyBackupRestoreRollback(t, ctx, targetCluster, restored, restoreArgs)
	started := time.Now()
	targetCluster.run(t, ctx, "pg_restore", restoreArgs...)
	restoreDuration := time.Since(started)
	// Open the restored schema directly so a migration cannot hide missing objects.
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, restored))
	replayedStock, err := NewStore(restored).RefineStockMeal(ctx, inventoryOwner, "backup-timed-refinement", stockResult.Meal.ID, stockInput)
	if err != nil || !reflect.DeepEqual(replayedStock, stockResult) {
		t.Fatalf("restored stock refinement receipt: %+v, err=%v", replayedStock, err)
	}
	meal, reading := verifyRestoredBackup(t, ctx, NewStore(restored), fixture, imageDigest)
	verifyRestoredBackupAPI(t, ctx, binary, targetCluster, fixture)
	verifiedDuration := time.Since(started)
	if original != nil {
		sqliteMS := verifyRestoredBackupOriginal(t, ctx, targetCluster.dir, originalExport, *original, meal.ID, reading.Panels[0].ImageSHA256)
		t.Logf("SQLite restore and verification took %.3f ms for %d original bytes; successful PostgreSQL restore through verified HTTP and SQLite took %s",
			sqliteMS, len(original.data), time.Since(started).Round(time.Millisecond))
	}

	info, err := os.Stat(archive)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("restore took %s for %d archive bytes (%s; %s; %s)", restoreDuration.Round(time.Millisecond),
		info.Size(), strings.TrimSpace(targetCluster.run(t, ctx, "postgres", "--version")),
		strings.TrimSpace(sourceCluster.run(t, ctx, "pg_dump", "--version")),
		strings.TrimSpace(targetCluster.run(t, ctx, "pg_restore", "--version")))
	t.Logf("dump took %s; restore through verified HTTP reads and session revocation took %s",
		dumpDuration.Round(time.Millisecond), verifiedDuration.Round(time.Millisecond))
	t.Logf("compared values across %d tables; verified Store reads, authenticated HTTP, 2 meal revisions and sync changes, daily protein, receipt and price, stock lot and count, and package image SHA-256",
		len(recoveryRehearsalTables))
}

func seedBackupStockRefinement(t *testing.T, store *Store) (RefineStockMeal, RefinedStockMeal) {
	t.Helper()
	ctx := t.Context()
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	product, lot, original := seedStockMealRefinement(t, &inventoryFixture{store: store}, "Йогурт для восстановления")
	count, created, err := store.CreateStockCount(ctx, inventoryOwner, CreateStockCount{
		Name: product.Name, QuantityMilli: new(int64(3000)), QuantityUnit: "piece", CountedAt: time.Now(),
	})
	if err != nil || !created {
		t.Fatalf("seed count for stock refinement: %+v, err=%v", count, err)
	}
	input := RefineStockMeal{
		Revision: original.Revision, ProductID: product.ID, CountID: &count.ID, CountPosition: "after",
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
	}
	result, err := store.RefineStockMeal(ctx, inventoryOwner, "backup-timed-refinement", original.ID, input)
	if err != nil || result.StockDebit.Status != "completed" {
		t.Fatalf("seed stock refinement: %+v, err=%v", result, err)
	}
	return input, result
}

func verifyBackupRestoreRollback(t *testing.T, ctx context.Context, cluster backupTestCluster, target *pgxpool.Pool, restoreArgs []string) {
	t.Helper()
	const sentinel = "preexisting-restore-guard"
	// The archive creates this index in post-data, after loading its tables and rows.
	if _, err := target.Exec(ctx, `
		CREATE TABLE public.backup_restore_guard (marker text NOT NULL);
		CREATE INDEX meals_by_account_and_date ON public.backup_restore_guard (marker);
		INSERT INTO public.backup_restore_guard VALUES ('preexisting-restore-guard');
	`); err != nil {
		t.Fatal(err)
	}
	before := snapshotBackupRestoreGuard(t, ctx, target)
	if !reflect.DeepEqual(before.relations, []string{"backup_restore_guard:r", "meals_by_account_and_date:i"}) ||
		!reflect.DeepEqual(before.rows, []string{sentinel}) {
		t.Fatalf("unexpected initial restore guard: %+v", before)
	}

	output, err := cluster.commandOutput(ctx, "pg_restore", restoreArgs...)
	var exitErr *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exitErr) || exitErr.ExitCode() <= 0 ||
		!strings.Contains(output, `relation "meals_by_account_and_date" already exists`) ||
		!strings.Contains(output, "Command was: CREATE INDEX meals_by_account_and_date ON public.meals ") {
		t.Fatalf("pg_restore did not fail at the expected post-data index conflict: %v\n%s", err, output)
	}
	if after := snapshotBackupRestoreGuard(t, ctx, target); !reflect.DeepEqual(after, before) {
		t.Fatalf("failed pg_restore changed the target catalog or guard\nbefore: %+v\nafter:  %+v", before, after)
	}
	// Dropping the rehearsal table also drops its own conflicting index.
	if _, err := target.Exec(ctx, "DROP TABLE public.backup_restore_guard"); err != nil {
		t.Fatal(err)
	}
	t.Log("failed pg_restore rolled back all archive objects and preserved the guard and its index")
}

type backupRestoreGuard struct {
	relations []string
	rows      []string
	index     string
}

func snapshotBackupRestoreGuard(t *testing.T, ctx context.Context, target *pgxpool.Pool) backupRestoreGuard {
	t.Helper()
	var guard backupRestoreGuard
	err := target.QueryRow(ctx, `
		SELECT ARRAY(
			SELECT c.relname || ':' || c.relkind::text
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public'
			ORDER BY c.relname, c.relkind
		), ARRAY(SELECT marker FROM public.backup_restore_guard ORDER BY marker),
		pg_catalog.pg_get_indexdef('public.meals_by_account_and_date'::regclass)
	`).Scan(&guard.relations, &guard.rows, &guard.index)
	if err != nil {
		t.Fatalf("read target catalog and restore guard: %v", err)
	}
	return guard
}

type backupTestCluster struct {
	dir    string
	socket string
	env    []string
}

func startBackupTestPostgres(t *testing.T, ctx context.Context) (backupTestCluster, *pgxpool.Pool) {
	t.Helper()
	for _, tool := range []string{"initdb", "postgres", "pg_dump", "pg_restore"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required on PATH for the backup rehearsal: %v", tool, err)
		}
	}
	// A private short path leaves room for PostgreSQL's socket basename on macOS.
	dir, err := os.MkdirTemp("/tmp", "lately-pg-")
	if err != nil {
		t.Fatal(err)
	}
	removeTemporaryFiles := true
	t.Cleanup(func() {
		if !removeTemporaryFiles {
			t.Logf("retained temporary PostgreSQL files at %s", dir)
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove temporary cluster: %v", err)
		}
	})
	cluster := backupTestCluster{
		dir:    dir,
		socket: filepath.Join(dir, "s"),
		env:    []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "PGPASSFILE=" + filepath.Join(dir, "empty-passfile")},
	}
	if err := os.Mkdir(cluster.socket, 0700); err != nil {
		t.Fatal(err)
	}
	// pgx also interprets libpq environment variables, including PGSERVICE and PGOPTIONS.
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}

	dataDir := filepath.Join(dir, "data")
	removeTemporaryFiles = false
	cluster.run(t, ctx, "initdb", "-D", dataDir, "--username="+backupTestUser,
		"--encoding=UTF8", "--locale=C", "--auth-local=trust", "--auth-host=reject")
	removeTemporaryFiles = true
	logPath := filepath.Join(dir, "postgres.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	command := exec.Command("postgres", "-D", dataDir, "-k", cluster.socket, "-p", backupTestPort,
		"-c", "listen_addresses=", "-c", "unix_socket_permissions=0700")
	command.Env = cluster.env
	command.Stdout, command.Stderr = logFile, logFile
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	removeTemporaryFiles = false
	exited := make(chan struct{})
	var serverErr error
	go func() {
		serverErr = command.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		waitForExit := func() bool {
			select {
			case <-exited:
				return true
			case <-time.After(10 * time.Second):
				return false
			}
		}
		if err := command.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("request fast shutdown of temporary PostgreSQL: %v", err)
		}
		if !waitForExit() {
			t.Error("temporary PostgreSQL needed immediate shutdown")
			// The supervisor signals every child and escalates internally after five seconds.
			if err := command.Process.Signal(syscall.SIGQUIT); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("request immediate shutdown of temporary PostgreSQL: %v", err)
			}
			if !waitForExit() {
				t.Errorf("could not confirm exit of temporary PostgreSQL (PID %d)", command.Process.Pid)
				return
			}
		}
		if serverErr != nil {
			output, _ := os.ReadFile(logPath)
			t.Errorf("temporary PostgreSQL exited with %v\n%s", serverErr, output)
			return
		}
		removeTemporaryFiles = true
	})

	admin := cluster.pool(t, ctx, "postgres")
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	for {
		err := admin.Ping(startup)
		if err == nil {
			return cluster, admin
		}
		select {
		case <-exited:
			output, _ := os.ReadFile(logPath)
			t.Fatalf("temporary PostgreSQL failed to start: %v\n%s", serverErr, output)
		case <-startup.Done():
			output, _ := os.ReadFile(logPath)
			t.Fatalf("temporary PostgreSQL was not ready: %v\n%s", err, output)
		case <-retry.C:
		}
	}
}

func (c backupTestCluster) pool(t *testing.T, ctx context.Context, database string) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(c.connectionSettings(database))
	if err != nil {
		t.Fatal(err)
	}
	socketAddress := filepath.Join(c.socket, ".s.PGSQL."+backupTestPort)
	dialer := net.Dialer{Timeout: 2 * time.Second}
	config.ConnConfig.Fallbacks = nil
	config.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "unix" || address != socketAddress {
			return nil, errors.New("backup rehearsal only connects to its private Unix socket")
		}
		return dialer.DialContext(ctx, network, address)
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func (c backupTestCluster) connectionSettings(database string) string {
	return fmt.Sprintf("host=%s port=%s user=%s dbname=%s sslmode=disable timezone=UTC passfile=%s connect_timeout=2",
		c.socket, backupTestPort, backupTestUser, database, filepath.Join(c.dir, "empty-passfile"))
}

func (c backupTestCluster) databaseArgs(database string) []string {
	return []string{"--host", c.socket, "--port", backupTestPort, "--username", backupTestUser,
		"--dbname", database, "--no-password"}
}

func (c backupTestCluster) run(t *testing.T, ctx context.Context, tool string, args ...string) string {
	t.Helper()
	output, err := c.commandOutput(ctx, tool, args...)
	if err != nil {
		t.Fatalf("%s: %v\n%s", tool, err, output)
	}
	return output
}

func (c backupTestCluster) commandOutput(ctx context.Context, tool string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, tool, args...)
	command.Env = c.env
	command.WaitDelay = 5 * time.Second
	if tool == "initdb" {
		// Its bootstrap subprocess may still hold the output pipe on cancellation.
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		command.Cancel = func() error {
			err := syscall.Kill(-command.Process.Pid, syscall.SIGTERM)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
	}
	output, err := command.CombinedOutput()
	return string(output), err
}

type backupTestFixture struct {
	product  Product
	reading  PackageReading
	receipt  Receipt
	lot      StockLot
	original Meal
	current  Meal
	count    StockCount
}

func seedBackupTestData(t *testing.T, ctx context.Context, pool *pgxpool.Pool, imageDigest string) backupTestFixture {
	t.Helper()
	store := NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureAccount(ctx, backupTestAccount); err != nil {
		t.Fatal(err)
	}
	identity := testPackageIdentity()
	const foodName = "Какао"
	product, err := store.CreateProductCard(ctx, backupTestAccount, CreateProduct{Name: foodName, Identity: &identity})
	if err != nil {
		t.Fatal(err)
	}
	readingInput := testPackageReading()
	readingInput.Panels[0].ImageSHA256 = imageDigest
	reading, err := store.RecordPackageReading(ctx, backupTestAccount, "backup-reading", product.ID, readingInput)
	if err != nil {
		t.Fatal(err)
	}
	receipt, created, err := store.CreateReceipt(ctx, backupTestAccount, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "101", FD: "202", FP: "303"},
		PurchasedAt:    time.Date(2025, 2, 2, 10, 0, 0, 0, time.UTC),
		StoreName:      "Тестовый магазин",
		Items: []ReceiptItem{{
			Name: foodName, QuantityMilli: 300_000, QuantityUnit: "g", Identity: &identity,
			LineTotalKopecks: new(int64(19900)),
		}},
	})
	if err != nil || !created || len(receipt.Items) != 1 || receipt.Items[0].ProductID == nil ||
		*receipt.Items[0].ProductID != product.ID {
		t.Fatalf("seed receipt and product link: %v", err)
	}
	lot, created, err := store.ReceiveStockLot(ctx, backupTestAccount, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1})
	if err != nil || !created {
		t.Fatalf("seed stock lot: %v", err)
	}
	lot, err = store.SetStockLotExpiry(ctx, backupTestAccount, lot.ID, SetStockLotExpiry{ExpiresOn: new("2026-12-31")})
	if err != nil || lot.ExpiresOn == nil || *lot.ExpiresOn != "2026-12-31" {
		t.Fatalf("seed stock lot expiry: %+v, %v", lot.ExpiresOn, err)
	}
	original, err := store.Create(ctx, backupTestAccount, "backup-meal", CreateMeal{
		Name: foodName, Date: backupTestDate, Grams: 120, ProteinMgPer100g: new(12000),
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 120_000, QuantityUnit: "g"},
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.Correct(ctx, backupTestAccount, "backup-correction", original.ID, CorrectPortion{Revision: 1, Grams: 100})
	if err != nil {
		t.Fatal(err)
	}
	var countedAt time.Time
	if err := pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&countedAt); err != nil {
		t.Fatal(err)
	}
	count, created, err := store.CreateStockCount(ctx, backupTestAccount, CreateStockCount{
		Name: foodName, QuantityMilli: new(int64(180_000)), QuantityUnit: "g", CountedAt: countedAt,
	})
	if err != nil || !created {
		t.Fatalf("seed physical count: %v", err)
	}
	// Correcting meal grams does not change the original confirmed stock debit.
	lot.RemainingQuantityMilli = 180_000
	return backupTestFixture{product: product, reading: reading, receipt: receipt, lot: lot, original: original, current: current, count: count}
}

func verifyRestoredBackup(t *testing.T, ctx context.Context, store *Store, fixture backupTestFixture, imageDigest string) (Meal, PackageReading) {
	t.Helper()
	meal, err := store.Meal(ctx, backupTestAccount, fixture.current.ID)
	if err != nil || !reflect.DeepEqual(meal, fixture.current) || meal.Revision != 2 || meal.Grams != 100 {
		t.Fatalf("restored current meal: %+v, err=%v", meal, err)
	}
	history, err := store.History(ctx, backupTestAccount, fixture.current.ID)
	if err != nil || !reflect.DeepEqual(history, []Meal{fixture.original, fixture.current}) {
		t.Fatalf("restored meal history: %+v, err=%v", history, err)
	}
	snapshot, err := store.Snapshot(ctx, backupTestAccount)
	if err != nil || snapshot.Cursor != 2 || !reflect.DeepEqual(snapshot.Meals, []Meal{fixture.current}) {
		t.Fatalf("restored sync snapshot: %+v, err=%v", snapshot, err)
	}
	changes, err := store.Changes(ctx, backupTestAccount, 0, 10)
	if err != nil || changes.Cursor != snapshot.Cursor || changes.HasMore || len(changes.Changes) != 2 {
		t.Fatalf("restored sync changes: %+v, err=%v", changes, err)
	}
	for index, event := range changes.Changes {
		want := history[index]
		if event.Cursor != int64(index+1) || event.Kind != syncUpsert || event.MealID != want.ID || !reflect.DeepEqual(event.Meal, &want) {
			t.Fatalf("restored sync change %+v does not match revision %d", event, want.Revision)
		}
	}
	receipt, err := store.Receipt(ctx, backupTestAccount, fixture.receipt.ID)
	if err != nil || !reflect.DeepEqual(receipt, fixture.receipt) {
		t.Fatalf("restored receipt: %+v, err=%v", receipt, err)
	}
	lot, err := store.StockLot(ctx, backupTestAccount, fixture.lot.ID)
	if err != nil || !reflect.DeepEqual(lot, fixture.lot) {
		t.Fatalf("restored lot: %+v, err=%v", lot, err)
	}
	count, err := store.LatestStockCount(ctx, backupTestAccount, fixture.count.Name, fixture.count.QuantityUnit)
	if err != nil || !reflect.DeepEqual(count, fixture.count) {
		t.Fatalf("restored stock count: %+v, err=%v", count, err)
	}
	reading, err := store.PackageReading(ctx, backupTestAccount, fixture.product.ID, fixture.reading.ID)
	if err != nil || !reflect.DeepEqual(reading, fixture.reading) || len(reading.Panels) == 0 ||
		reading.Panels[0].ImageSHA256 != imageDigest {
		t.Fatalf("restored package reading: %+v, err=%v", reading, err)
	}
	return meal, reading
}
