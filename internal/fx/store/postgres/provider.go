// Package postgres wires the Postgres-backed store implementations into the
// application via uber-go/fx.
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/exaring/otelpgx"
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/sprue/internal/config"
	"github.com/fil-forge/sprue/internal/migrations"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/fil-forge/sprue/pkg/store/agent"
	pgagent "github.com/fil-forge/sprue/pkg/store/agent/postgres"
	blobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry"
	pgblobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry/postgres"
	"github.com/fil-forge/sprue/pkg/store/consumer"
	pgconsumer "github.com/fil-forge/sprue/pkg/store/consumer/postgres"
	"github.com/fil-forge/sprue/pkg/store/customer"
	pgcustomer "github.com/fil-forge/sprue/pkg/store/customer/postgres"
	"github.com/fil-forge/sprue/pkg/store/delegation"
	pgdelegation "github.com/fil-forge/sprue/pkg/store/delegation/postgres"
	"github.com/fil-forge/sprue/pkg/store/metrics"
	pgmetrics "github.com/fil-forge/sprue/pkg/store/metrics/postgres"
	"github.com/fil-forge/sprue/pkg/store/replica"
	pgreplica "github.com/fil-forge/sprue/pkg/store/replica/postgres"
	"github.com/fil-forge/sprue/pkg/store/revocation"
	pgrevocation "github.com/fil-forge/sprue/pkg/store/revocation/postgres"
	routingpolicy "github.com/fil-forge/sprue/pkg/store/routing_policy"
	pgroutingpolicy "github.com/fil-forge/sprue/pkg/store/routing_policy/postgres"
	spacediff "github.com/fil-forge/sprue/pkg/store/space_diff"
	pgspacediff "github.com/fil-forge/sprue/pkg/store/space_diff/postgres"
	storageprovider "github.com/fil-forge/sprue/pkg/store/storage_provider"
	pgstorageprovider "github.com/fil-forge/sprue/pkg/store/storage_provider/postgres"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	pgstripe "github.com/fil-forge/sprue/pkg/store/stripe/postgres"
	"github.com/fil-forge/sprue/pkg/store/subscription"
	pgsubscription "github.com/fil-forge/sprue/pkg/store/subscription/postgres"
	"github.com/fil-forge/sprue/pkg/store/upload"
	pgupload "github.com/fil-forge/sprue/pkg/store/upload/postgres"
	uploaddiff "github.com/fil-forge/sprue/pkg/store/upload_diff"
	pguploaddiff "github.com/fil-forge/sprue/pkg/store/upload_diff/postgres"

	"go.opentelemetry.io/contrib/instrumentation/github.com/aws/aws-sdk-go-v2/otelaws"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

var Module = fx.Module("postgres-store",
	fx.Provide(
		NewPostgresPool,
		NewMigratedPool,
		// S3 client is needed for the stores (agent, delegation) that persist
		// blob payloads outside of the database.
		NewS3Client,

		fx.Annotate(NewAgentStore, fx.As(new(agent.Store))),
		fx.Annotate(NewBlobRegistryStore, fx.As(new(blobregistry.Store))),
		fx.Annotate(NewConsumerStore, fx.As(new(consumer.Store))),
		fx.Annotate(NewCustomerStore, fx.As(new(customer.Store))),
		fx.Annotate(NewDelegationStore, fx.As(new(delegation.Store))),
		fx.Annotate(NewSpaceMetricsStore, fx.As(fx.Self()), fx.As(new(metrics.SpaceStore))),
		fx.Annotate(NewAdminMetricsStore, fx.As(fx.Self()), fx.As(new(metrics.Store))),
		fx.Annotate(NewReplicaStore, fx.As(new(replica.Store))),
		fx.Annotate(NewRevocationStore, fx.As(new(revocation.Store))),
		fx.Annotate(NewRoutingPolicyStore, fx.As(new(routingpolicy.Store))),
		fx.Annotate(NewSpaceDiffStore, fx.As(fx.Self()), fx.As(new(spacediff.Store))),
		fx.Annotate(NewUploadDiffStore, fx.As(fx.Self()), fx.As(new(uploaddiff.Store))),
		fx.Annotate(NewStorageProviderStore, fx.As(new(storageprovider.Store))),
		fx.Annotate(NewStripeStore, fx.As(new(stripe.Store))),
		fx.Annotate(stripetask.New, fx.As(new(stripetask.PutRecorder)), fx.As(new(stripetask.Allocator)), fx.As(new(stripetask.Remover))),
		fx.Annotate(NewSubscriptionStore, fx.As(new(subscription.Store))),
		fx.Annotate(NewUploadStore, fx.As(new(upload.Store))),
		NewTaskRunner,
	),
	// The workers run whether or not anything else asks for the runner: a
	// task left by an earlier process is finished by this one.
	fx.Invoke(func(*taskrunner.Runner) {}),
)

// MigratedPool is a *pgxpool.Pool whose schema is guaranteed to be at the head
// revision of internal/migrations by the time any OnStart hook that depends on
// it runs. Store constructors depend on *MigratedPool rather than
// *pgxpool.Pool so the fx dependency graph orders NewMigratedPool's migration
// hook before every store's Initialize hook.
type MigratedPool struct {
	*pgxpool.Pool
}

// NewPostgresPool creates a pgx connection pool and registers a lifecycle hook
// to close it at shutdown.
func NewPostgresPool(cfg config.PostgresConfig, lc fx.Lifecycle, logger *zap.Logger) (*pgxpool.Pool, error) {
	if cfg.DSN == "" {
		return nil, errors.New("postgres.dsn is required when store_backend is \"postgres\"")
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("parsing postgres DSN: %w", err)
	}
	if cfg.MaxConns > 0 {
		poolCfg.MaxConns = cfg.MaxConns
	}
	if cfg.MinConns > 0 {
		poolCfg.MinConns = cfg.MinConns
	}
	// Every query is a span on the caller's trace.
	poolCfg.ConnConfig.Tracer = otelpgx.NewTracer()

	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		return nil, fmt.Errorf("creating pgx pool: %w", err)
	}

	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			if err := pool.Ping(ctx); err != nil {
				return fmt.Errorf("pinging postgres: %w", err)
			}
			logger.Info("connected to postgres", zap.Int32("max_conns", poolCfg.MaxConns))
			return nil
		},
		OnStop: func(ctx context.Context) error {
			pool.Close()
			return nil
		},
	})

	return pool, nil
}

// NewS3Client creates the S3 client used by the stores that persist blob
// payloads outside of the database (agent messages, delegation archives).
func NewS3Client(cfg config.S3Config, logger *zap.Logger) (*s3.Client, error) {
	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(cfg.Region),
	}

	if cfg.Endpoint != "" {
		if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
			return nil, fmt.Errorf("storage.s3.access_key_id and storage.s3.secret_access_key are required when storage.s3.endpoint is set")
		}
		opts = append(opts, awsconfig.WithBaseEndpoint(cfg.Endpoint))
		opts = append(opts, awsconfig.WithCredentialsProvider(credentials.StaticCredentialsProvider{
			Value: aws.Credentials{
				AccessKeyID:     cfg.AccessKeyID,
				SecretAccessKey: cfg.SecretAccessKey,
			},
		}))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}

	// Every S3 call is a span on the caller's trace.
	otelaws.AppendMiddlewares(&awsCfg.APIOptions)

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.UsePathStyle
	})
	logger.Info("initialized S3 client",
		zap.String("endpoint", cfg.Endpoint),
		zap.String("region", cfg.Region),
		zap.Bool("use_path_style", cfg.UsePathStyle),
	)
	return client, nil
}

// NewMigratedPool registers an OnStart hook that runs goose migrations against
// pool, and returns a *MigratedPool wrapper. Because every store constructor
// depends on *MigratedPool, fx resolves this provider (and appends its OnStart
// hook) before any store's Initialize hook is registered — and OnStart hooks
// fire in registration order — so all stores see a fully migrated schema.
// Migrations are skipped when storage.postgres.skip_migrations is true.
func NewMigratedPool(lc fx.Lifecycle, cfg config.PostgresConfig, pool *pgxpool.Pool, logger *zap.Logger) *MigratedPool {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			if cfg.SkipMigrations {
				logger.Info("skipping postgres migrations (storage.postgres.skip_migrations=true)")
				return nil
			}
			logger.Info("running postgres migrations")
			return migrations.Up(ctx, pool, logger)
		},
	})
	return &MigratedPool{Pool: pool}
}

// taskSchema is the Postgres schema the task queues' tables live in, beside
// the rest of the upload service's.
const taskSchema = "public"

// NewTaskRunner builds the runner of the upload service's durable task
// queues over the migrated pool. Handlers register with it as they are
// constructed, which is before any OnStart hook runs. Its hook creates the
// queues' tables after the goose migrations, unless migrations are skipped,
// and starts the workers; OnStop waits for the tasks in hand.
func NewTaskRunner(lc fx.Lifecycle, cfg config.PostgresConfig, mdb *MigratedPool, logger *zap.Logger) (*taskrunner.Runner, error) {
	runner, err := taskrunner.New(mdb.Pool, taskrunner.Options{
		Schema: taskSchema,
		Queues: taskqueue.Queues(taskqueue.Workers{
			Stripe:         cfg.TaskWorkers.Stripe,
			SpaceStripe:    cfg.TaskWorkers.SpaceStripe,
			SpaceNodePiece: cfg.TaskWorkers.SpaceNodePiece,
		}),
		Logger: logger.Named("tasks"),
	})
	if err != nil {
		return nil, fmt.Errorf("creating task runner: %w", err)
	}
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			if !cfg.SkipMigrations {
				if err := runner.Migrate(ctx); err != nil {
					return fmt.Errorf("migrating task queues: %w", err)
				}
			}
			if err := runner.Start(ctx); err != nil {
				return fmt.Errorf("starting task runner: %w", err)
			}
			return nil
		},
		OnStop: func(ctx context.Context) error {
			return runner.Stop(ctx)
		},
	})
	return runner, nil
}

func NewAgentStore(lc fx.Lifecycle, mdb *MigratedPool, s3Cfg config.S3Config, s3Client *s3.Client) agent.Store {
	store := pgagent.New(mdb.Pool, s3Client, s3Cfg.AgentMessageBucket)
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			return store.Initialize(ctx)
		},
		OnStop: func(ctx context.Context) error {
			return store.Shutdown(ctx)
		},
	})
	return store
}

func NewBlobRegistryStore(mdb *MigratedPool) blobregistry.Store {
	return pgblobregistry.New(mdb.Pool)
}

func NewConsumerStore(mdb *MigratedPool) consumer.Store {
	return pgconsumer.New(mdb.Pool)
}

func NewCustomerStore(mdb *MigratedPool) customer.Store {
	return pgcustomer.New(mdb.Pool)
}

func NewDelegationStore(lc fx.Lifecycle, mdb *MigratedPool, s3Cfg config.S3Config, s3Client *s3.Client) delegation.Store {
	store := pgdelegation.New(mdb.Pool, s3Client, s3Cfg.DelegationBucket)
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			return store.Initialize(ctx)
		},
	})
	return store
}

func NewSpaceMetricsStore(mdb *MigratedPool) *pgmetrics.SpaceStore {
	return pgmetrics.NewSpaceStore(mdb.Pool)
}

func NewAdminMetricsStore(mdb *MigratedPool) *pgmetrics.Store {
	return pgmetrics.New(mdb.Pool)
}

func NewStripeStore(mdb *MigratedPool) stripe.Store {
	return pgstripe.New(mdb.Pool)
}

func NewReplicaStore(mdb *MigratedPool) replica.Store {
	return pgreplica.New(mdb.Pool)
}

func NewRevocationStore(mdb *MigratedPool) revocation.Store {
	return pgrevocation.New(mdb.Pool)
}

func NewRoutingPolicyStore(mdb *MigratedPool) routingpolicy.Store {
	return pgroutingpolicy.New(mdb.Pool)
}

func NewSpaceDiffStore(mdb *MigratedPool) *pgspacediff.Store {
	return pgspacediff.New(mdb.Pool)
}

func NewUploadDiffStore(mdb *MigratedPool) *pguploaddiff.Store {
	return pguploaddiff.New(mdb.Pool)
}

func NewStorageProviderStore(mdb *MigratedPool) storageprovider.Store {
	return pgstorageprovider.New(mdb.Pool)
}

func NewSubscriptionStore(mdb *MigratedPool) subscription.Store {
	return pgsubscription.New(mdb.Pool)
}

func NewUploadStore(mdb *MigratedPool) upload.Store {
	return pgupload.New(mdb.Pool)
}
