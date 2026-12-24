# Week 3: loading index.golang.org into PostgreSQL

Measured on 2026-12-23/24 on a laptop (8 cores, 7 GB RAM, WSL2), with
PostgreSQL 16 in Docker (`shared_buffers=512MB`, `max_wal_size=4GB`).

## Result

| | |
|---|---|
| Module versions | 67,870,495 |
| Modules | 3,138,343 (21.6 versions each on average; the largest has 78,799) |
| Index range | 2019-04-10 → 2026-12-24 (then tailing live) |
| Database size | 14 GB |
| Loading time | about 6½ hours of loading, spread over 12 runs in two days |
| Sustained load rate | about 3,300 versions/s with 6 shards; 2,900/s averaged over every run, stalls included |

Versions per year (by the time the proxy first saw them):

| Year | Versions |
|---|---|
| 2019 (from April) | 539,801 |
| 2020 | 1,485,806 |
| 2021 | 4,750,731 |
| 2022 | 5,092,068 |
| 2023 | 5,848,872 |
| 2024 | 10,839,446 |
| 2025 | 14,650,779 |
| 2026 | 24,662,992 |

The feed more than doubles every two years. 40.5% of all versions are
pseudo-versions (untagged commits).

## Where the bytes go

| Relation | Size |
|---|---|
| `module_versions` (table) | 5,299 MB — 81.9 bytes per row |
| `module_versions_module_id_version_key` (unique) | 5,140 MB |
| `module_versions_index_ts` | 1,911 MB |
| `module_versions_pkey` | 1,454 MB |
| `modules` (table) | 250 MB |
| `modules_path_key` (unique) | 227 MB |
| `modules_pkey` | 67 MB |

Indexes: 8.5 GB. Table data: 5.3 GB.

The indexes are bigger than the table. `module_versions` carries three:
the primary key on `id`, the `UNIQUE (module_id, version)` that makes
ingestion idempotent, and `index_ts` for "what arrived since X?". The
unique index stores every version string a second time. Week 5 should
check whether the surrogate `id` earns its 8 bytes per row plus an index,
or whether `(module_id, version)` can be the primary key.

## How fast, and why

1. **One tailer: about 800 versions/s.** Each index page depends on the
   previous page's last timestamp, so fetching is strictly sequential.
   An uncached history page takes 3–4 s on the server (0.4 s once
   cached), so the database was idle most of the time. The full index
   would have taken more than half a day.
2. **Shards: about 3,300 versions/s.** `Backfill` splits history into
   independent tailers, each with its own cursor, six at a time. Pages are
   now fetched in parallel; the bottleneck is still index latency, not
   PostgreSQL. Whole months were too coarse: at the end one busy month
   kept one worker going for an hour while five sat idle, and everything
   since the 1st went through the single sequential tailer. Shards now
   start on the 1st, 8th, 15th and 22nd (`index.golang.org@2021-06-08`)
   and the backfill runs up to the start of today.
3. **Loading is cheap.** Each batch (10 pages, up to 20,000 entries) is
   `COPY`ed into a temporary table and merged with two set-based
   `INSERT … SELECT … ON CONFLICT DO NOTHING` statements, with the cursor
   update in the same transaction. A batch is idempotent, so a crash at
   any point loses nothing and repeats nothing.

## What broke at scale (and stayed fixed)

Every failure stopped the run; none lost data, because each batch is
stored together with its cursor and a restart resumes every shard.

| Failure | Cause | Fix |
|---|---|---|
| `context deadline exceeded` after 6 attempts | index.golang.org had a slow spell; one shard ran out of retries and cancelled all six | 10 retries, backoff capped at 30 s |
| `unexpected end of JSON input` | a connection dropped mid-line; `bufio.Scanner` returns the partial last line as a normal token | treat a bad line as retryable |
| `context deadline exceeded` again, over 10+ minutes | a long outage outlasted any fixed retry count | the daemon retries until stopped and logs each retry |
| every shard timing out at once while `curl` worked | all requests share one HTTP/2 connection; its network path died silently (5 KB stuck in the send queue, seen with `ss -tnp`) | HTTP/2 health pings: 15 s of silence, 10 s to answer, then redial |
| `429 Too Many Requests` near the end | six workers were more than index.golang.org wanted that day | finished with 2 workers; honouring `Retry-After` is a follow-up |
| the machine stopped | WSL keeps its Linux disk as a file on Windows C:, which filled up (98%) although Linux showed 868 GB free | none needed for data (Postgres replayed its WAL); the disk needs a bigger home before week 5 |
| `deadlock detected (40P01)` | shards inserted overlapping new module paths; on large tables Postgres groups with a hash, so lock order differed per transaction | `ORDER BY path` in the insert, and rerun a deadlocked batch |

The database was also killed outright twice (a forced `docker stop`
after 10 s, and the disk filling up). Both times PostgreSQL replayed its
write-ahead log on start and every committed batch was there.

The deadlock never appeared in tests: on small tables the planner sorts,
and sorted inserts can't deadlock. The PostgreSQL log (`docker logs
goverity-pg`) named the statement on both sides.

## Follow-ups

- Honour `Retry-After` on 429/503, and start with fewer workers.
- Give the proxy client the same HTTP/2 health pings.
- Week 5: decide whether `module_versions` needs its surrogate `id`
  (1.45 GB of primary key) and measure what dropping it saves.
- Move the WSL disk off C: before `mod_requires` and git mirrors arrive.

## Reproduce

```sh
go run ./cmd/goverityd ingest -backfill -once   # history in parallel, then catch up
go run ./cmd/goverityd stats
```
