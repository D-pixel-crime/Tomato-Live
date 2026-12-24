# Tomato Live

Backend service for the Tomato Live engineering evaluation (Milestone 1: foundation, database, auth/roles, and evaluator actor-creation hook).

## Requirements

- Go (matching `go.mod`)
- PostgreSQL reachable via `DATABASE_URL`

## Configuration

Copy `.env.example` to `.env` if you do not already have one, and fill in real values:

- `PORT` (optional, default `8080`): HTTP listen port (`1`-`65535`).
- `DATABASE_URL` (required): `postgres://` or `postgresql://` connection string.
- `JWT_SECRET` (required): random secret at least 32 bytes long.
- `ENABLE_EVAL_HOOKS` (optional, default `false`): set to `true` to enable `POST /api/eval/actors`.
- `TEST_DATABASE_URL` (optional): connection string used by opt-in database integration tests.

The server reads configuration from process environment variables directly.

## Run Locally

```bash
set -a
source .env
set +a
go run ./cmd/server
```

SQL migrations in `migrations/` are embedded and applied automatically on startup using the `schema_migrations` table. No PostgreSQL UUID extensions are required because IDs are generated in Go.

## Routes

- `GET /health` — checks PostgreSQL connectivity.
- `POST /api/eval/actors` — enabled only when `ENABLE_EVAL_HOOKS=true`. Creates riders, restaurants, and customers, persists them to PostgreSQL, seeds rider coordinates near `near`, and returns issued JWT bearer tokens.

## Error Format

All errors return JSON:

```json
{"error":{"code":"...","message":"..."}}
```

## Tests

Unit tests:

```bash
go test ./...
```

Opt-in PostgreSQL integration tests (requires a disposable or test database):

```bash
TEST_DATABASE_URL="postgres://USER:PASSWORD@HOST:5432/DATABASE?sslmode=require" go test -v ./...
```
