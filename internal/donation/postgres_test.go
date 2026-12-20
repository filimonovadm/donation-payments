package donation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
)

// Интеграционные тесты идут против настоящего Postgres.
// Без TEST_DATABASE_URL они пропускаются.
func testStore(t *testing.T) *Postgres {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	s, err := NewPostgres(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func uniqueKey(t *testing.T) string {
	return fmt.Sprintf("%s-%d", t.Name(), os.Getpid())
}

func TestPostgres_ReplayReturnsSameRow(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	n := NewDonation{AmountMinor: 1000, Currency: "EUR", CampaignID: "c1"}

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
}

func TestPostgres_KeyReuseWithDifferentHash(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	n := NewDonation{AmountMinor: 1000, Currency: "EUR", CampaignID: "c1"}

	if _, _, err := s.Create(ctx, key, "h1", n); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Create(ctx, key, "h2", n); !errors.Is(err, ErrKeyReuse) {
		t.Fatalf("want ErrKeyReuse, got %v", err)
	}
}

// Самый важный тест: 50 одновременных запросов с одним ключом
// должны создать ровно одну строку и вернуть один и тот же id.
func TestPostgres_ConcurrentSameKeyCreatesOneRow(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := uniqueKey(t)
	n := NewDonation{AmountMinor: 500, Currency: "USD", CampaignID: "c1"}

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

	var rows int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM donations WHERE idempotency_key = $1`, key).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("want 1 row in DB, got %d", rows)
	}
}

func TestPostgres_GetInvalidIDIsNotFound(t *testing.T) {
	s := testStore(t)
	if _, err := s.Get(context.Background(), "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}
