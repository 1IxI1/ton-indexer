package crud

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

type emptyEnrichmentRows struct{ pgx.Rows }

func (emptyEnrichmentRows) Next() bool { return false }
func (emptyEnrichmentRows) Err() error { return nil }
func (emptyEnrichmentRows) Close()     {}

type delayedEnrichment struct{ queries int }

func (db *delayedEnrichment) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	db.queries++
	select {
	case <-time.After(60 * time.Millisecond):
		return emptyEnrichmentRows{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestEnrichmentSharesRequestDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		settings := models.RequestSettings{Timeout: time.Second, Deadline: start.Add(100 * time.Millisecond)}
		addresses := []models.AccountAddress{"0:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}
		conn := &delayedEnrichment{}
		_, _, err := readEnrichment(conn, addresses, addresses, settings)
		if err == nil || err.Error() != context.DeadlineExceeded.Error() {
			t.Fatalf("second 60ms stage should exceed the 100ms budget: %v", err)
		}
		if elapsed := time.Since(start); elapsed != 100*time.Millisecond || conn.queries != 2 {
			t.Fatalf("elapsed %v, queries %d", elapsed, conn.queries)
		}
	})
}

func TestRequestContextUsesEarlierLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		settings := models.RequestSettings{Timeout: 60 * time.Millisecond, Deadline: start.Add(100 * time.Millisecond)}
		for _, want := range []time.Duration{60 * time.Millisecond, 100 * time.Millisecond} {
			ctx, cancel := requestContext(settings)
			<-ctx.Done()
			cancel()
			if elapsed := time.Since(start); elapsed != want {
				t.Fatalf("elapsed %v, want %v", elapsed, want)
			}
		}
		ctx, cancel := requestContext(models.RequestSettings{})
		defer cancel()
		if _, ok := ctx.Deadline(); ok {
			t.Fatal("unexpected deadline without either limit")
		}
	})
}

func TestSplitWaitRespectsRequestDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		split := newSplitProvider(nil, time.Second)
		split.refreshing <- struct{}{} // another request holds the initial load
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, err := split.Split(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting for split: %v", err)
		}
	})
}
