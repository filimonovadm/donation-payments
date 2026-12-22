package donation

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// testDBName is recreated on every run, away from the running stack's relay.
const testDBName = "donation_test"

// testDSN points at testDBName; empty means integration tests are skipped.
var testDSN string

func TestMain(m *testing.M) {
	// TEST_DATABASE_URL is any database on the server; the user must be
	// allowed to create databases.
	if serverDSN := os.Getenv("TEST_DATABASE_URL"); serverDSN != "" {
		dsn, err := createTestDB(context.Background(), serverDSN)
		if err != nil {
			fmt.Fprintln(os.Stderr, "create test database:", err)
			os.Exit(1)
		}
		testDSN = dsn
	}
	os.Exit(m.Run())
}

// createTestDB drops and recreates testDBName, applies migrations/*.sql in
// file order and returns a connection string for it.
func createTestDB(ctx context.Context, serverDSN string) (string, error) {
	conn, err := pgx.Connect(ctx, serverDSN)
	if err != nil {
		return "", fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(ctx)
	// WITH (FORCE) closes connections left by a crashed earlier run.
	if _, err := conn.Exec(ctx, `DROP DATABASE IF EXISTS `+testDBName+` WITH (FORCE)`); err != nil {
		return "", fmt.Errorf("drop: %w", err)
	}
	if _, err := conn.Exec(ctx, `CREATE DATABASE `+testDBName); err != nil {
		return "", fmt.Errorf("create: %w", err)
	}

	u, err := url.Parse(serverDSN)
	if err != nil {
		return "", fmt.Errorf("parse TEST_DATABASE_URL: %w", err)
	}
	u.Path = "/" + testDBName
	dsn := u.String()

	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return "", fmt.Errorf("connect to %s: %w", testDBName, err)
	}
	defer db.Close(ctx)
	files, err := filepath.Glob("../../migrations/*.sql") // Glob returns them sorted
	if err != nil || len(files) == 0 {
		return "", fmt.Errorf("no migrations found: %v", err)
	}
	for _, f := range files {
		sql, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		// Exec without arguments uses the simple protocol, which allows
		// several statements in one call.
		if _, err := db.Exec(ctx, string(sql)); err != nil {
			return "", fmt.Errorf("apply %s: %w", filepath.Base(f), err)
		}
	}
	return dsn, nil
}

// Integration tests run against a real Postgres.
// Without TEST_DATABASE_URL they are skipped.
func testStore(t *testing.T) *Postgres {
	t.Helper()
	if testDSN == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	s, err := NewPostgres(context.Background(), testDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func uniqueKey(t *testing.T) string {
	return fmt.Sprintf("%s-%d", t.Name(), os.Getpid())
}

func countRows(t *testing.T, s *Postgres, table, key string) int {
	t.Helper()
	var n int
	q := `SELECT count(*) FROM ` + table + ` WHERE idempotency_key = $1`
	if err := s.pool.QueryRow(context.Background(), q, key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPostgres_ReplayReturnsSameRow(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	n := Input{AmountMinor: 1000, Currency: "EUR", CampaignID: "c1"}

	a, created, err := s.Create(ctx, key, "h1", n)
	if err != nil || !created {
		t.Fatalf("first: created=%v err=%v", created, err)
	}
	b, created, err := s.Create(ctx, key, "h1", n)
	if err != nil || created {
		t.Fatalf("replay: created=%v err=%v", created, err)
	}
	if a.ID != b.ID {
		t.Fatalf("ids differ: %s vs %s", a.ID, b.ID)
	}
	if n := countRows(t, s, "outbox", key); n != 1 {
		t.Fatalf("want 1 outbox row after replay, got %d", n)
	}
}

func TestPostgres_KeyReuseWithDifferentHash(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	n := Input{AmountMinor: 1000, Currency: "EUR", CampaignID: "c1"}

	if _, _, err := s.Create(ctx, key, "h1", n); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Create(ctx, key, "h2", n); !errors.Is(err, ErrKeyReuse) {
		t.Fatalf("want ErrKeyReuse, got %v", err)
	}
}

// The key test: 50 concurrent requests with one key must create exactly
// one row and all return the same id.
func TestPostgres_ConcurrentSameKeyCreatesOneRow(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	n := Input{AmountMinor: 500, Currency: "USD", CampaignID: "c1"}

	const workers = 50
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ids     = map[string]int{}
		created int
		errs    []error
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, c, err := s.Create(ctx, key, "h", n)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			ids[d.ID]++
			if c {
				created++
			}
		}()
	}
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("errors: %v", errs)
	}
	if created != 1 {
		t.Fatalf("want exactly 1 created, got %d", created)
	}
	if len(ids) != 1 {
		t.Fatalf("want 1 distinct id, got %d: %v", len(ids), ids)
	}

	if n := countRows(t, s, "donations", key); n != 1 {
		t.Fatalf("want 1 row in DB, got %d", n)
	}
	if n := countRows(t, s, "outbox", key); n != 1 {
		t.Fatalf("want 1 outbox row, got %d", n)
	}
}

// A failed outbox insert must not leave a donation; a temporary constraint
// breaks it.
func TestPostgres_OutboxFailureRollsBackDonation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	n := Input{AmountMinor: 700, Currency: "EUR", CampaignID: "c1"}

	const constraint = "test_reject_key"
	addSQL := fmt.Sprintf(`ALTER TABLE outbox ADD CONSTRAINT %s CHECK (idempotency_key <> '%s') NOT VALID`, constraint, key)
	if _, err := s.pool.Exec(ctx, addSQL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.pool.Exec(context.Background(), `ALTER TABLE outbox DROP CONSTRAINT IF EXISTS `+constraint)
	})

	if _, _, err := s.Create(ctx, key, "h", n); err == nil {
		t.Fatal("want error from outbox insert, got nil")
	}
	if got := countRows(t, s, "donations", key); got != 0 {
		t.Fatalf("donation saved without outbox row: %d rows", got)
	}
}

func TestPostgres_GetInvalidIDIsNotFound(t *testing.T) {
	s := testStore(t)
	if _, err := s.Get(context.Background(), "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

// drainOutbox publishes every unpublished row (rows of other tests in this
// run included) and returns how many times each idempotency key was published.
func drainOutbox(t *testing.T, s *Postgres) map[string]int {
	t.Helper()
	seen := map[string]int{}
	// A bounded loop: if rows are never marked published, fail instead of hanging.
	for i := 0; i < 1000; i++ {
		n, err := s.PublishOutbox(context.Background(), 100, func(_ context.Context, it OutboxItem) error {
			seen[it.IdempotencyKey]++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return seen
		}
	}
	t.Fatal("outbox never drained: rows are not marked published")
	return nil
}

func isPublished(t *testing.T, s *Postgres, key string) bool {
	t.Helper()
	var ok bool
	q := `SELECT published_at IS NOT NULL FROM outbox WHERE idempotency_key = $1`
	if err := s.pool.QueryRow(context.Background(), q, key).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

// A published row is marked and not published again.
func TestPostgres_OutboxPublishedOnce(t *testing.T) {
	s := testStore(t)
	key := uniqueKey(t)
	if _, _, err := s.Create(context.Background(), key, "h1", Input{AmountMinor: 500, Currency: "EUR", CampaignID: "c1"}); err != nil {
		t.Fatal(err)
	}

	if got := drainOutbox(t, s)[key]; got != 1 {
		t.Fatalf("first drain: want key published once, got %d", got)
	}
	if !isPublished(t, s, key) {
		t.Fatal("row is not marked published")
	}
	if got := drainOutbox(t, s)[key]; got != 0 {
		t.Fatalf("second drain: want 0, got %d", got)
	}
}

// If publishing fails, the row stays in the outbox and is retried later.
func TestPostgres_OutboxPublishErrorKeepsRow(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	if _, _, err := s.Create(ctx, key, "h1", Input{AmountMinor: 700, Currency: "EUR", CampaignID: "c1"}); err != nil {
		t.Fatal(err)
	}

	queueDown := errors.New("queue is down")
	_, err := s.PublishOutbox(ctx, 1000, func(_ context.Context, it OutboxItem) error {
		if it.IdempotencyKey == key {
			return queueDown
		}
		return nil
	})
	if !errors.Is(err, queueDown) {
		t.Fatalf("want queueDown error, got %v", err)
	}
	if isPublished(t, s, key) {
		t.Fatal("row marked published although publish failed")
	}
	if got := drainOutbox(t, s)[key]; got != 1 {
		t.Fatalf("retry: want key published once, got %d", got)
	}
}

// While one relay holds a batch, a second relay must not take the same rows.
func TestPostgres_OutboxConcurrentRelaysSkipLockedRows(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	drainOutbox(t, s) // start from an empty outbox
	if _, _, err := s.Create(ctx, key, "h1", Input{AmountMinor: 900, Currency: "EUR", CampaignID: "c1"}); err != nil {
		t.Fatal(err)
	}

	inside := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := s.PublishOutbox(ctx, 100, func(context.Context, OutboxItem) error {
			close(inside) // first relay holds the row lock now
			<-release
			return nil
		})
		done <- err
	}()
	<-inside

	// The second relay runs while the first one still holds the lock.
	// Without SKIP LOCKED it would wait for the lock; the timeout turns
	// that wait into a test failure instead of a hang.
	ctx2, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	n, err := s.PublishOutbox(ctx2, 100, func(_ context.Context, it OutboxItem) error {
		t.Errorf("second relay got a locked row: %s", it.IdempotencyKey)
		return nil
	})

	// Let the first relay finish before any check: if the test failed while
	// it still held a connection, closing the pool in cleanup would hang.
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err != nil || n != 0 {
		t.Fatalf("second relay: n=%d err=%v", n, err)
	}
	if !isPublished(t, s, key) {
		t.Fatal("row is not marked published")
	}
}

// pendingSeq makes every newPending call a new donation, also within one test.
var pendingSeq atomic.Int64

func newPending(t *testing.T, s *Postgres) Donation {
	t.Helper()
	key := fmt.Sprintf("%s-%d", uniqueKey(t), pendingSeq.Add(1))
	d, _, err := s.Create(context.Background(), key, "h1", Input{AmountMinor: 100, Currency: "EUR", CampaignID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPostgres_SetStatusTransitions(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	type step struct {
		to          Status
		wantChanged bool
	}
	cases := []struct {
		name  string
		steps []step
		final Status
	}{
		{"pending to succeeded is final", []step{
			{StatusSucceeded, true}, {StatusFailed, false}, {StatusUnknown, false}, {StatusSucceeded, false},
		}, StatusSucceeded},
		{"pending to failed is final", []step{
			{StatusFailed, true}, {StatusSucceeded, false},
		}, StatusFailed},
		{"unknown is resolved later", []step{
			{StatusUnknown, true}, {StatusUnknown, false}, {StatusSucceeded, true}, {StatusFailed, false},
		}, StatusSucceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newPending(t, s)
			for i, st := range tc.steps {
				changed, err := s.SetStatus(ctx, d.ID, st.to)
				if err != nil {
					t.Fatal(err)
				}
				if changed != st.wantChanged {
					t.Fatalf("step %d (-> %s): changed=%v, want %v", i, st.to, changed, st.wantChanged)
				}
			}
			got, err := s.Get(ctx, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.final {
				t.Fatalf("final status %s, want %s", got.Status, tc.final)
			}
		})
	}
}

func TestPostgres_SetStatusRejectsPending(t *testing.T) {
	s := testStore(t)
	d := newPending(t, s)
	if _, err := s.SetStatus(context.Background(), d.ID, StatusPending); err == nil {
		t.Fatal("want error for a move to pending")
	}
}

// The worker and a webhook may set a result at the same moment.
// Exactly one of them must win.
func TestPostgres_SetStatusConcurrentWritersOneWins(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	d := newPending(t, s)

	const writers = 20
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			to := StatusSucceeded
			if i%2 == 1 {
				to = StatusFailed
			}
			changed, err := s.SetStatus(ctx, d.ID, to)
			if err != nil {
				t.Error(err)
				return
			}
			if changed {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("want exactly 1 writer to win, got %d", wins)
	}
}

// status_changed_at moves only when the status really changes.
func TestPostgres_SetStatusStampsChangeTime(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	d := newPending(t, s)
	changedAt := func() time.Time {
		t.Helper()
		var at time.Time
		if err := s.pool.QueryRow(ctx, `SELECT status_changed_at FROM donations WHERE id = $1`, d.ID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	// Pretend the donation was created an hour ago.
	if _, err := s.pool.Exec(ctx, `UPDATE donations SET status_changed_at = now() - interval '1 hour' WHERE id = $1`, d.ID); err != nil {
		t.Fatal(err)
	}
	old := changedAt()

	if _, err := s.SetStatus(ctx, d.ID, StatusUnknown); err != nil {
		t.Fatal(err)
	}
	unknownAt := changedAt()
	if !unknownAt.After(old.Add(59 * time.Minute)) {
		t.Fatalf("status_changed_at %v did not move to now after the change", unknownAt)
	}

	// A refused move (unknown -> unknown) must not touch it.
	if changed, err := s.SetStatus(ctx, d.ID, StatusUnknown); err != nil || changed {
		t.Fatalf("changed=%v err=%v, want a refused move", changed, err)
	}
	if got := changedAt(); !got.Equal(unknownAt) {
		t.Fatalf("refused move changed status_changed_at: %v -> %v", unknownAt, got)
	}
}

// age moves a donation's status change and its task's publish time back.
// published is "" to leave the task unpublished.
func age(t *testing.T, s *Postgres, id, statusChanged, published string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `UPDATE donations SET status_changed_at = now() - $2::interval WHERE id = $1`, id, statusChanged); err != nil {
		t.Fatal(err)
	}
	q := `UPDATE outbox SET published_at = NULL WHERE donation_id = $1`
	args := []any{id}
	if published != "" {
		q = `UPDATE outbox SET published_at = now() - $2::interval WHERE donation_id = $1`
		args = append(args, published)
	}
	if _, err := s.pool.Exec(ctx, q, args...); err != nil {
		t.Fatal(err)
	}
}

func TestPostgres_ListStuck(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	donationWith := func(status Status, statusChanged, published string) string {
		d := newPending(t, s)
		if status != StatusPending {
			if _, err := s.SetStatus(ctx, d.ID, status); err != nil {
				t.Fatal(err)
			}
		}
		age(t, s, d.ID, statusChanged, published)
		return d.ID
	}
	want := map[string]bool{
		donationWith(StatusUnknown, "10 minutes", "10 minutes"): true,  // unknown past the grace period
		donationWith(StatusUnknown, "1 minute", "1 minute"):     false, // unknown, provider may still be working
		donationWith(StatusPending, "2 hours", "2 hours"):       true,  // task sent long ago, still pending
		donationWith(StatusPending, "10 minutes", "10 minutes"): false, // task may still be retried
		donationWith(StatusPending, "2 hours", ""):              false, // task waits in the outbox
		donationWith(StatusSucceeded, "2 hours", "2 hours"):     false, // final
		donationWith(StatusFailed, "2 hours", "2 hours"):        false, // final
	}

	got, err := s.ListStuck(ctx, 5*time.Minute, time.Hour, 10000)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]Stuck{}
	for _, st := range got {
		listed[st.ID] = st
	}
	for id, wantListed := range want {
		st, ok := listed[id]
		if ok != wantListed {
			t.Errorf("donation %s: listed=%v, want %v", id, ok, wantListed)
		}
		if ok && st.IdempotencyKey == "" {
			t.Errorf("donation %s listed without its idempotency key", id)
		}
	}
}

func TestPostgres_RequeueOnlyOldTasksOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	old := newPending(t, s)
	age(t, s, old.ID, "2 hours", "2 hours")
	if ok, err := s.Requeue(ctx, old.ID, time.Hour); err != nil || !ok {
		t.Fatalf("old task: requeued=%v err=%v, want true", ok, err)
	}
	var unpublished bool
	if err := s.pool.QueryRow(ctx, `SELECT published_at IS NULL FROM outbox WHERE donation_id = $1`, old.ID).Scan(&unpublished); err != nil || !unpublished {
		t.Fatalf("task is not back in the outbox (err %v)", err)
	}
	// A second reconciler (or the next pass) must not requeue it again.
	if ok, _ := s.Requeue(ctx, old.ID, time.Hour); ok {
		t.Fatal("requeued twice")
	}

	fresh := newPending(t, s)
	age(t, s, fresh.ID, "10 minutes", "10 minutes")
	if ok, _ := s.Requeue(ctx, fresh.ID, time.Hour); ok {
		t.Fatal("requeued a task published 10 minutes ago")
	}
}

func newPendingWithKey(t *testing.T, s *Postgres) (Donation, string) {
	t.Helper()
	key := fmt.Sprintf("%s-%d", uniqueKey(t), pendingSeq.Add(1))
	d, _, err := s.Create(context.Background(), key, "h1", Input{AmountMinor: 100, Currency: "EUR", CampaignID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	return d, key
}

func event(id, key string, st Status) ProviderEvent {
	return ProviderEvent{ID: id, IdempotencyKey: key, Status: st, Payload: []byte(`{"event_id":"` + id + `"}`)}
}

func statusOf(t *testing.T, s *Postgres, id string) Status {
	t.Helper()
	d, err := s.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d.Status
}

func TestPostgres_ApplyEventOnceAndNeverOverFinal(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	d, key := newPendingWithKey(t, s)
	evID := "ev-" + key

	if dup, changed, err := s.ApplyEvent(ctx, event(evID, key, StatusSucceeded)); err != nil || dup || !changed {
		t.Fatalf("first event: dup=%v changed=%v err=%v", dup, changed, err)
	}
	if got := statusOf(t, s, d.ID); got != StatusSucceeded {
		t.Fatalf("status %q after event, want succeeded", got)
	}
	// The provider sends it again.
	if dup, _, err := s.ApplyEvent(ctx, event(evID, key, StatusSucceeded)); err != nil || !dup {
		t.Fatalf("repeated event: dup=%v err=%v, want dup", dup, err)
	}
	if n := countRows(t, s, "provider_events", key); n != 1 {
		t.Fatalf("want 1 stored event, got %d", n)
	}
	// Another event for the same charge must not overwrite a final status.
	if _, changed, err := s.ApplyEvent(ctx, event(evID+"-late", key, StatusFailed)); err != nil || changed {
		t.Fatalf("late event: changed=%v err=%v, want no change", changed, err)
	}
	if got := statusOf(t, s, d.ID); got != StatusSucceeded {
		t.Fatalf("final status overwritten: %q", got)
	}
}

// If the status change fails, the event must not stay stored: otherwise the
// provider's retry would be taken for a duplicate and never applied.
func TestPostgres_ApplyEventIsAtomic(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	d, key := newPendingWithKey(t, s)
	evID := "ev-" + key

	constraint := "test_block_" + fmt.Sprint(pendingSeq.Add(1))
	block := fmt.Sprintf(`ALTER TABLE donations ADD CONSTRAINT %s CHECK (idempotency_key <> '%s' OR status = 'pending') NOT VALID`, constraint, key)
	if _, err := s.pool.Exec(ctx, block); err != nil {
		t.Fatal(err)
	}
	unblock := func() {
		_, _ = s.pool.Exec(context.Background(), `ALTER TABLE donations DROP CONSTRAINT IF EXISTS `+constraint)
	}
	t.Cleanup(unblock)

	if _, _, err := s.ApplyEvent(ctx, event(evID, key, StatusSucceeded)); err == nil {
		t.Fatal("want an error while the status change is blocked")
	}
	if n := countRows(t, s, "provider_events", key); n != 0 {
		t.Fatalf("event stored although it was not applied (%d rows)", n)
	}

	unblock()
	if dup, _, err := s.ApplyEvent(ctx, event(evID, key, StatusSucceeded)); err != nil || dup {
		t.Fatalf("retried event: dup=%v err=%v, want applied", dup, err)
	}
	if got := statusOf(t, s, d.ID); got != StatusSucceeded {
		t.Fatalf("status %q after retry, want succeeded", got)
	}
}

func TestPostgres_ApplyEventConcurrentCopiesStoredOnce(t *testing.T) {
	s := testStore(t)
	// Bounded, so a broken ApplyEvent that starves the pool fails, not hangs.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, key := newPendingWithKey(t, s)
	evID := "ev-" + key

	const copies = 10
	var wg sync.WaitGroup
	var fresh atomic.Int32
	for range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dup, _, err := s.ApplyEvent(ctx, event(evID, key, StatusSucceeded))
			if err != nil {
				t.Error(err)
				return
			}
			if !dup {
				fresh.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := fresh.Load(); n != 1 {
		t.Fatalf("%d copies were applied, want exactly 1", n)
	}
}

func TestPostgres_OutboxBacklog(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	drainOutbox(t, s)
	newPending(t, s)
	newPending(t, s)
	if n, err := s.OutboxBacklog(ctx); err != nil || n != 2 {
		t.Fatalf("backlog %d (err %v), want 2", n, err)
	}
	drainOutbox(t, s)
	if n, err := s.OutboxBacklog(ctx); err != nil || n != 0 {
		t.Fatalf("backlog %d after publishing (err %v), want 0", n, err)
	}
}

func TestPostgres_Statuses(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	paid, open := newPending(t, s), newPending(t, s)
	if _, err := s.SetStatus(ctx, paid.ID, StatusSucceeded); err != nil {
		t.Fatal(err)
	}
	missing := "00000000-0000-0000-0000-000000000001"
	got, err := s.Statuses(ctx, []string{paid.ID, open.ID, missing})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[paid.ID] != StatusSucceeded || got[open.ID] != StatusPending {
		t.Fatalf("got %v; want %s succeeded, %s pending, nothing for the missing one", got, paid.ID, open.ID)
	}
}
