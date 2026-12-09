# AGENTS.md

This file provides guidance to AI coding agents working with code in this repository.

## Build and Run Commands

```bash
# Build the binary
go build -o sprue ./cmd/main.go

# Run the service
./sprue serve
./sprue serve -c config.yaml

# Run tests
go test ./...

# Run a specific test
go test ./pkg/service/... -run TestName -v

# Build Docker image
docker build -t sprue .
```

## Architecture Overview

Sprue is the upload coordination service for Storacha local development. It routes blob allocations to Piri storage nodes and tracks upload state in PostgreSQL.

### Core Components

**Dependency Injection (internal/fx/)**
- Uses uber-go/fx for dependency injection
- `AppModule` in `app.go` aggregates all modules: Config, Logger, Identity, Store, Clients, Service, Server
- Each module (e.g., `ConfigModule`, `ServerModule`) provides its dependencies via `fx.Provide` and hooks via `fx.Invoke`

**UCAN RPC Service (pkg/service/)**
- `Service` struct wraps a go-ucanto server that handles UCAN RPC requests
- Handlers in `pkg/service/handlers/` implement UCAN capabilities (e.g., `space/blob/add`, `upload/add`)
- Each handler follows the pattern: `With<Capability>Method(stores..., services..., logger) server.Option`
- Handlers receive their store and service dependencies directly as function parameters
- Handlers are registered via fx groups (`group:"ucan_options"`) and collected into the UCAN server

**Stores (pkg/store/)**
- Each domain has its own store interface in `pkg/store/<domain>/`
- Each store has two implementations: PostgreSQL (+ S3 for blob payloads) in `<domain>/postgres/` and in-memory in `<domain>/memory/`
- Store interfaces: `agent.Store`, `blob_registry.Store`, `consumer.Store`, `customer.Store`, `delegation.Store`, `metrics.Store`, `replica.Store`, `revocation.Store`, `space_diff.Store`, `storage_provider.Store`, `stripe.Store`, `subscription.Store`, `upload.Store`
- Backends are wired in `internal/fx/store/<backend>/provider.go` (postgres, memory)
- Backend selection is driven by `storage.type` in config (`memory` | `postgres`; default `postgres`). Per-backend settings live under `storage.postgres` and `storage.s3`.
- Postgres schema is managed by goose migrations in `internal/migrations/sql/`, embedded and applied on startup. Set `storage.postgres.skip_migrations: true` to disable.

**Task queues (pkg/taskqueue/)**
- Durable work runs on the libforge task runner (`libforge/taskrunner`), wired in `internal/fx/store/postgres/provider.go`. Read its README before writing a handler: writes go through the task, and handlers must be idempotent.
- `pkg/taskqueue` names the queues and their subjects. The runner creates each queue's tables at startup, after the goose migrations, and `skip_migrations` skips that too.
- The runner needs Postgres. The memory backend has none, so anything built on a queue is unavailable there.
- [`docs/task-queues.md`](docs/task-queues.md) lists every queue, its subject, and each action with its arguments, result and retries. Update it when a queue or an action changes.
- `pkg/stripetask` holds the tasks that store a stripe. They read and write the stripe tables themselves, through the task, so that a stripe's rows commit with the task that decided them.

**Services (pkg/)**
- `provisioning`: Manages space provisioning (consumers + subscriptions)
- `routing`: Selects storage providers for blob allocation and replication
- `piriclient`: Communicates with Piri storage nodes for blob allocation/acceptance
- `indexerclient`: Communicates with the indexing service

**Tracing (internal/tracing/)**
- OpenTelemetry: the Echo server-span middleware, the `SpanNamer` UCAN event listener that names a request's span for its commands, the `Handler` wrapper giving each invocation its own span, and the instrumented HTTP transport. `Setup` installs the OTLP exporter for `serve`.
- A new outbound HTTP client should use `tracing.NewHTTPClient()`, or wrap its own transport with `tracing.Transport`. Handlers registered through `createUCANServer` are wrapped already.

**External Clients (pkg/)**
- `piriclient`: Communicates with Piri storage nodes for blob allocation/acceptance
- `indexerclient`: Communicates with the indexing service

### HTTP Endpoints (internal/fx/server.go)

- `GET /` - Service info (DID, version)
- `GET /health` - Health check
- `GET /.well-known/did.json` - DID document for did:web resolution
- `POST /` - UCAN RPC endpoint
- `GET /receipt/:cid` - Receipt retrieval

### Configuration

Configuration via YAML file or environment variables with `SPRUE_` prefix:
- `SPRUE_STORAGE_TYPE` — selects the store backend (`memory`, `postgres`; default `postgres`)
- `SPRUE_SERVER_HOST`, `SPRUE_SERVER_PORT`
- `SPRUE_IDENTITY_KEY_FILE`, `SPRUE_IDENTITY_PRIVATE_KEY`, `SPRUE_IDENTITY_SERVICE_DID`
- `SPRUE_INDEXER_ENDPOINT`
- `SPRUE_STORAGE_POSTGRES_DSN`, `SPRUE_STORAGE_POSTGRES_MAX_CONNS`, `SPRUE_STORAGE_POSTGRES_SKIP_MIGRATIONS`
- `SPRUE_STORAGE_S3_*` for S3/MinIO settings
- Tracing uses the standard `OTEL_*` variables, not the `SPRUE_` prefix: `OTEL_EXPORTER_OTLP_ENDPOINT` turns it on (off when unset), `OTEL_TRACES_SAMPLER_ARG` sets the sampled fraction

### Key Dependencies

- **ucantone**: UCAN RPC framework for capability-based authorization
- **libforge**: Forge Network UCAN command definitions (blob, space, upload, etc.)
- **echo/v4**: HTTP server framework
- **aws-sdk-go-v2**: S3 client (blob payloads for the postgres backend)
- **jackc/pgx/v5**: PostgreSQL driver
- **pressly/goose/v3**: SQL schema migrations
- **viper/cobra**: Configuration and CLI

## Observability

When a change adds or alters behavior someone depends on, decide how on-call
would see it working and see it fail, and add what's useful in the same PR:
logs, complete trace spans, and an alert or dashboard panel in
fil-forge/infra-central. Skip it for changes nothing operational depends on.
When a feature's health is best read as a number, say so in the PR
description, naming the metric and [FIL-1144](https://linear.app/filecoin-foundation/issue/FIL-1144).
`docs/observability.md` says how to do each.
