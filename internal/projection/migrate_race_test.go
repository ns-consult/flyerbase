package projection

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

// Services that start together on a new database all migrate it, each from
// its own process, and none fails.
func TestMigrateTogether(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const services = 6
	for range 5 {
		first := testenv.Postgres(t)
		start := make(chan struct{})
		errs := make([]error, services)
		var wg sync.WaitGroup
		for i := range services {
			pool, err := pgxpool.NewWithConfig(ctx, first.Config())
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			if err := pool.Ping(ctx); err != nil {
				t.Fatal(err)
			}
			wg.Go(func() {
				<-start
				errs[i] = (&Store{Pool: pool}).Migrate(ctx)
			})
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("service %d: %v", i, err)
			}
		}
		if gens, err := (&Store{Pool: first}).Generations(ctx); err != nil || len(gens) != 1 || !gens[0].Live {
			t.Errorf("generations = %+v, %v; want one, live", gens, err)
		}
	}
}
