package crud

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

type validatorSelectCounter struct {
	count atomic.Int32
}

func (c *validatorSelectCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(strings.TrimSpace(data.SQL), "SELECT") {
		c.count.Add(1)
	}
	return ctx
}

func (*validatorSelectCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestValidatorCycleQueryCount(t *testing.T) {
	dsn, ok := os.LookupEnv("PGTON_TEST_DSN")
	if !ok {
		t.Skip("set PGTON_TEST_DSN to a disposable database with the 1.4 history schema")
	}
	ctx := context.Background()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	counter := &validatorSelectCounter{}
	config.ConnConfig.Tracer = counter
	config.AfterConnect = RegisterTONTypes
	config.MinConns, config.MaxConns = 0, 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var history bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.validator_cycles') IS NOT NULL").Scan(&history); err != nil {
		t.Fatal(err)
	}
	if !history {
		t.Skip("PGTON_TEST_DSN has no history schema")
	}
	// Shadow the history tables on the pool's only connection.
	_, err = pool.Exec(ctx, `
		CREATE TEMP TABLE validator_cycles (LIKE public.validator_cycles);
		CREATE TEMP TABLE validator_cycle_members (LIKE public.validator_cycle_members);
		CREATE TEMP TABLE validator_election_participants (LIKE public.validator_election_participants);
		CREATE TEMP TABLE validator_complaints (LIKE public.validator_complaints);
		INSERT INTO pg_temp.validator_cycles
			SELECT i,i,i+1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1 FROM generate_series(1,100) i;
		INSERT INTO pg_temp.validator_cycle_members
			SELECT i,0,repeat('AB',32)::tonhash,repeat('CD',32)::tonhash,1,1,1 FROM generate_series(1,100) i;`)
	if err != nil {
		t.Fatal(err)
	}
	db := DbClient{Pool: pool}
	settings := models.RequestSettings{MaxLimit: 1000, Timeout: 5 * time.Second}
	for _, tc := range []struct {
		limit, offset int32
		details       bool
		rows, selects int32
	}{
		{10, 0, true, 10, 3},
		{100, 0, true, 100, 3},
		{10, 0, false, 10, 1},
		{10, 100, true, 0, 1},
	} {
		counter.count.Store(0)
		req := models.ValidatorCyclesRequest{LimitParams: models.LimitParams{Limit: &tc.limit, Offset: &tc.offset}}
		cycles, err := db.QueryValidatorCycles(req, tc.details, models.UtimeParams{}, settings)
		if err != nil {
			t.Fatal(err)
		}
		if int32(len(cycles)) != tc.rows || counter.count.Load() != tc.selects {
			t.Fatalf("%+v: got %d cycles and %d SELECTs", tc, len(cycles), counter.count.Load())
		}
	}
}
