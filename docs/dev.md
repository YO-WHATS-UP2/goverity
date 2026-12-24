# Developing Goverity

## Requirements

- Go (the version in `go.mod`)
- git
- Docker, for the local PostgreSQL

## Local database

Goverity uses its own PostgreSQL 16 container on port 5433, so it never
touches a system database:

```sh
docker run -d --name goverity-pg --restart unless-stopped \
  -e POSTGRES_USER=goverity -e POSTGRES_PASSWORD=goverity -e POSTGRES_DB=goverity \
  -p 127.0.0.1:5433:5432 -v goverity-pgdata:/var/lib/postgresql/data \
  postgres:16 -c shared_buffers=512MB -c max_wal_size=4GB -c work_mem=32MB

psql postgres://goverity:goverity@127.0.0.1:5433/goverity   # poke around
```

`goverityd` uses this database by default; set `GOVERITY_DB` or `-db` to use
another one.

## Tests

```sh
go test ./...                       # database tests skip themselves
export GOVERITY_TEST_DB=postgres://goverity:goverity@127.0.0.1:5433/goverity?sslmode=disable
go test -race ./...                 # everything; each test gets its own schema
```

CI runs the same with a PostgreSQL service container.

## Commands

```sh
go run ./cmd/goverity info golang.org/x/text@v0.21.0      # proxy .info with Origin
go run ./cmd/goverity check golang.org/x/text@v0.21.0     # source check (exit 0/3/4)

go run ./cmd/goverityd migrate
go run ./cmd/goverityd ingest -backfill -once   # load index.golang.org history in parallel
go run ./cmd/goverityd ingest                   # keep tailing (Ctrl-C stops cleanly)
go run ./cmd/goverityd stats
```

`goverity check` keeps git mirrors and checksum-database state in
`$XDG_CACHE_HOME/goverity` (`-cache` to change it).
