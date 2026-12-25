package gateway

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
)

// EmbeddingSeedArgs is the periodic job that fills an empty workspace model.
type EmbeddingSeedArgs struct{}

func (EmbeddingSeedArgs) Kind() string { return "gateway_embedding_seed" }

type embeddingSeedWorker struct {
	river.WorkerDefaults[EmbeddingSeedArgs]
	owner *pgxpool.Pool
	route string
	log   *slog.Logger
}

// AddEmbeddingSeeder registers the one-time workspace embedding-model seed.
func AddEmbeddingSeeder(workers *river.Workers, owner *pgxpool.Pool, route string, log *slog.Logger) {
	river.AddWorker(workers, &embeddingSeedWorker{owner: owner, route: route, log: log})
}

func (w *embeddingSeedWorker) Work(ctx context.Context, _ *river.Job[EmbeddingSeedArgs]) error {
	_, err := postgres.SeedEmbeddingModel(ctx, w.owner, w.route, EmbedAdapter)
	return err
}

// EmbeddingSeedPeriodic tries at startup and then every minute until a route
// supplies a usable embedding account.
func EmbeddingSeedPeriodic() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(time.Minute),
		func() (river.JobArgs, *river.InsertOpts) { return EmbeddingSeedArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}
