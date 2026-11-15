# elephant-spell — operations

For somebody holding a pager or triaging a report that spellchecking is wrong. It assumes no knowledge of the code.

| Document | What it settles |
|---|---|
| [`../README.md`](../README.md) | What the repository holds, how to build and run it, and what every configuration flag does. |
| [`architecture.md`](architecture.md) | How the service is built, and why. |
| **`ops.md`** (this document) | Dependencies, deployment shape, bootstrap order, and the failure modes with the signal for each. |
| [`observability.md`](observability.md) | Every metric the service exports and what a change in it means. |
| [`../CONTEXT.md`](../CONTEXT.md) | What the words mean. |
| [`adr/`](adr/) | Why a decision went the way it did, and what was reversed. |

This document does not explain how the service is built — that is [`architecture.md`](architecture.md) — and it names metrics without defining them, which [`observability.md`](observability.md) does.

> **The failure-mode catalogue below is derived from the code, not from incidents.** No incident history has been written into this repository yet. Where a section says what a failure looks like, that is what the code implies it looks like; none of it is a reading taken during a real one. The numbers that would date and calibrate these claims are missing, and the first real incident should be written in here with them.

## What the service is

One process with two halves that fail independently in principle and not in practice.

- **The serving half**: three Twirp services and a web UI, answering out of in-memory tries.
- **The following half**: a `LISTEN` subscriber, an eventlog consumer and a pruner, keeping those tries in line with Postgres.

**All four tasks are `Required`, so the death of any one takes the process down.** There is deliberately no mode in which the service keeps answering spellchecks after it has stopped following the dictionary — a replica serving a silently frozen dictionary is worse than a replica that is gone, because nothing downstream can tell.

## Components

| Repository | What it is to us |
|---|---|
| `ttab/elephant-spell` | This service. |
| `ttab/elephant-platform` | Where it is deployed from, and where its configuration and secrets live. |
| `ttab/elephant-api` | The `elephant.spell.*` protobuf declarations its clients are generated from. |
| `ttab/howdah` | The web UI framework: OIDC login, session cookies, the page mux. |
| `ttab/elephantine` | The API server, auth, job locks and the LISTEN/NOTIFY plumbing. |

## Deployment shape

| | |
|---|---|
| Role | Stateless replicas, all identical. |
| Configuration | Environment, from elephant-platform. |
| Runs | The HTTP surface, plus the subscriber and eventlog consumer on every replica. |

**Every replica holds the entire custom dictionary in memory and follows the eventlog independently.** Replicas scale read throughput and nothing else: they do not shard the dictionary, and adding one adds a full copy of it to the cluster's memory footprint and one more eventlog consumer to the database.

Exactly one replica holds the `eventlog-prune` job lock at a time. That is the only asymmetry.

## Runtime dependencies

| Dependency | Needed for | What happens without it |
|---|---|---|
| PostgreSQL (direct, `CONN_STRING`) | `LISTEN/NOTIFY`, the eventlog, all reads and writes | The service will not start. Once running, a lost connection stops dictionary updates; the serving half keeps answering from memory until the process exits. |
| PgBouncer (`BOUNCER_CONN_STRING`) | General queries, optionally | Nothing — queries fall back to the direct pool. It is an optimisation, not a requirement. |
| OIDC provider | Token validation for RPCs (`OIDC_CONFIG`), and the web UI's login (`UI_OIDC_PROVIDER`) | **The service will not start.** The RPC token keys are fetched at startup, and so is the UI's provider discovery when the UI is on. |
| `COOKIE_KEY_*` | Sealing the UI's session cookie | With the UI on, **the service will not start.** howdah has no unsealed-cookie mode. With `UI_OIDC_PROVIDER` unset no key is needed. |
| Writable temp space | Unpacking a hunspell dictionary for each handle loaded, at startup and under load | The service will not start. Later, the language keeps the handles it has; see `spell_hunspell_handle_create_failures_total`. |

**Truly required: Postgres, the OIDC provider, and somewhere to write a temp directory; with the UI on, at least one cookie key as well.** Everything else degrades rather than blocks.

## Endpoints and ports

| Port | Default | What is on it |
|---|---|---|
| API | 1080 | The three Twirp services, the web UI, `/health/alive`. |
| Profiling | 1081 | `/metrics`, `/health/ready` and pprof. **Never expose this.** |
| TLS | 1443 | The same API surface, when `TLS_CERT_PATH` and `TLS_KEY_PATH` are set. |

## Data flows

### 1. A dictionary edit

```
  editor in the admin UI          or  a client calling SetEntry
        │                                      │
        └──────────────┬───────────────────────┘
                       ▼
              spell_write scope checked
                       │
                  ┌────▼──── one transaction ────────────┐
                  │ write entry/rule row                 │
                  │ LOCK TABLE eventlog EXCLUSIVE        │
                  │ INSERT eventlog → id                 │
                  │ pg_notify('eventlog', id)            │
                  └────┬─────────────────────────────────┘
                       ▼ COMMIT
                 every replica's subscriber wakes
                       ▼
                 drainEventlog: read past cursor,
                 re-read each row, update the tries
```

The operational weight is in the exclusive table lock: it serialises every dictionary write across the fleet, for the duration of the writing transaction. That is invisible at editorial write rates and would not be under a bulk load — a large import driven through `SetEntry` rather than through the importer would queue behind itself.

The notification carries an id that nobody reads as data. **Losing a notification costs up to one minute of staleness and never costs correctness**, because the consumer reads everything past its own cursor and the fallback poll runs every minute regardless.

### 2. A spellcheck

```
  caller → Check/Text → per-language *Spellcheck (read lock)
                              │
                              ├── phrase tries: sliding 5-word window
                              ├── mistake tries
                              ├── entity index: exact-cased names
                              ├── pattern rules (compiled RE2)
                              └── hunspell            ← skipped if custom_only
                              ▼
                        longest match wins,
                        context guards applied,
                        accepted phrases dropped,
                        entities merged by text
```

No database access is on this path. **A spellcheck is served entirely from memory**, which is why the serving half survives a database outage and why a replica's answers are only as current as its last successful drain.

### 3. Pruning

```
  the replica holding the eventlog-prune lock
        │  every 15 minutes
        ▼
  DELETE FROM eventlog WHERE created < now() - 1 hour
```

## Single-leader work

| Lock | Does | When nobody holds it |
|---|---|---|
| `eventlog-prune` | Deletes events older than an hour, every 15 minutes. | The eventlog grows without bound. Nothing breaks quickly — reads are cursor-based and indexed — but the table and its bloat grow until somebody notices. |

## Where state lives

| Store | Holds | Authoritative? |
|---|---|---|
| `entry`, `rule` tables | The custom dictionary and the pattern rules. | **Yes.** Everything else is derived. |
| `entity` table | The entities, mirrored from the repository. | Here, yes: replicas load from it. The repository owns the entities themselves. Nothing writes it yet. |
| `sync_state` table | Positions and cursors of background followers. | Nothing uses it yet. |
| `eventlog` table | The change feed, one hour deep. | No. A transport, not a record. |
| In-memory tries, per replica | The working copy that answers every check, and one entity index shared by all languages. | No. Rebuilt from `entry`, `rule` and `entity` on start. |
| Embedded hunspell dictionaries | The base language dictionaries. | Yes, and they ship in the binary — changing one is a release. |

**The eventlog is not a source of truth and nothing may be recovered from it.** It is pruned to an hour precisely because a restarting replica reloads full state and resumes from the newest id; the window only has to outlast lag on a running replica. This is a different thing from elephant-repository's eventlog, which is the platform's durable record — see [`../CONTEXT.md`](../CONTEXT.md).

## Bootstrap order

1. **Migrations, before the deploy.** `go run ./cmd/setup db migrate` in elephant-platform. The service never migrates itself, and a replica whose preload finds a table missing exits: `preload entities: list entities: …` is `schema/009_entity.sql` not having run.
2. **`COOKIE_KEY_1` in the environment**, when the UI is on. Without it the process exits at startup. If this is a first deploy of a version on howdah v0.5.0 or later, provision it *before* rolling, not after the first pod fails.
3. **Both clients must exist.** The UI's browser client (`UI_CLIENT_ID`, `spell-ui`) with `UI_CALLBACK_URL` registered as a redirect URI, and the service account (`CLIENT_ID`, `spell`); see [Security](#security). Provider discovery for the UI happens during startup, so a wrong `UI_OIDC_PROVIDER` is a startup failure rather than a login failure.
4. **Then the replicas.** Each preloads the full dictionary and only reports ready on `/health/ready` once it has; see [A replica does not become ready](#a-replica-does-not-become-ready).

Out of order, the common one is (2): a rollout where every pod crashloops on `no cookie keys configured, expected at least one COOKIE_KEY_* environment variable`.

## Failure modes

### Spellchecks come back missing recent entries

**What it looks like:** an editor adds a word, and it is still flagged — but only sometimes, or only for some users. Refreshing helps at random.

**The signal:** `pg_fanout_eventlog_poll_saved_streak` non-zero on some replicas and not others. If it is zero everywhere and the problem persists, look for `drain eventlog on notification` or `poll eventlog` at error level in the logs.

**What to do:** a non-zero streak that sawtooths is the recovery bouncing the subscriber and working; leave it, but find out why `LISTEN` is dying. A flat non-zero plateau means recovery is not clearing it — restart the affected replicas, then check whether `CONN_STRING` is pointed at PgBouncer, which breaks notifications permanently.

**Worth knowing:** because each replica follows the log independently, this is normally a *subset* of replicas. A load balancer spreading requests is what makes it look intermittent to one user.

### Nothing sees dictionary changes at all, on any replica

**The signal:** `pg_fanout_eventlog_poll_saved_total` climbing steadily on every replica since the deploy, with the streak non-zero across the board.

**What to do:** check `CONN_STRING`. `LISTEN` does not survive PgBouncer's transaction pooling, and a deployment that points the direct pool at the bouncer starts cleanly, serves reads, and converges only on the one-minute fallback poll. `BOUNCER_CONN_STRING` is the one that may point at the bouncer.

### The service crashloops on startup

**The signal:** pods restarting, no `/health/alive`, and one of these in the logs:

| Log line | Cause |
|---|---|
| `no cookie keys configured…` | `COOKIE_KEY_1` is missing. |
| `read cookie keyring: …` | A key is malformed — the format is `<RFC 3339>_<base64 of 32 bytes>`. |
| `create OIDC provider` | `UI_OIDC_PROVIDER` is wrong or the provider is unreachable. |
| `configure the web UI: …` | `UI_OIDC_PROVIDER` is set and `UI_CLIENT_ID`, `UI_CLIENT_SECRET` or `UI_CALLBACK_URL` is not. |
| `configure the entity sync: …` | `REPOSITORY_ENDPOINT` is not an http or https URL, or it is set without `CLIENT_ID` and `CLIENT_SECRET`. |
| `create database pools: create main pool: …` | The pool queries run on can't connect: `BOUNCER_CONN_STRING` is wrong or the bouncer is down when one is set, otherwise `CONN_STRING` is wrong or Postgres is down. |
| `create database pools: create pubsub pool: …` | Only with a bouncer: `CONN_STRING` is wrong or Postgres is down. |
| `create dictionary directory` | No writable temp space. |

### The eventlog is growing without bound

**The signal:** `sum(pg_job_lock_held{name="eventlog-prune"})` at 0, or `pg_job_lock_restarts_total` climbing.

**What to do:** a sum of 0 means no replica is holding the lock — usually because every replica is unhealthy for some other reason, so look there first. A climbing restart count means the prune itself is failing; the error is logged as `prune eventlog`.

### Requests that used to be refused with 403 are now refused with 401

**Not a failure.** elephantine v0.29.0 answers an unparseable or invalid token `unauthenticated` (401) where it previously answered `permission_denied` (403). `permission_denied` now means a caller we identified that lacks `spell_write`. Anything keyed on 403 — an ingress rule, a dashboard panel, a client's retry logic — needs updating, not the service.

### Spellchecks are slow under load

**The signal:** `rate(spell_hunspell_handle_waits_total[5m])` sustained for a language, with `spell_hunspell_handles` at `HUNSPELL_HANDLES` and `spell_hunspell_handles_in_use` sitting at the same value. `Check/Text` and `Check/Suggestions` latency rises with it; `spell_hunspell_handle_canceled_waits_total` rising means callers are giving up on the queue.

Every call into hunspell borrows one of the language's handles, and a check with suggestions holds one for tens of milliseconds per misspelled word. With every handle busy, further checks for that language queue.

**What to do:** if the replicas have idle CPU, raise `HUNSPELL_HANDLES`; each extra handle costs 4–41 MiB depending on the language (see [the hunspell handle pool](architecture.md#the-hunspell-handle-pool)), and only languages under load grow. If the CPU is saturated, more handles will not help: add replicas. Waits while the pool is still below its maximum are a pool that is growing and settle by themselves.

### A replica does not become ready

**The signal:** `/health/ready` on the profiling port answers 500 with `"custom_dictionary": {"ok": false}`, and `health_check_up{name="custom_dictionary"}` reads 0. A rollout stalls with the new pods running but not ready.

The `custom_dictionary` check is required: it passes once the `entry_updater` has preloaded every entry, rule and usable entity and caught up with the local eventlog, and until then the replica is kept out of service, so it never answers checks against a partial dictionary. The preload pages through the tables by key, a few hundred rows at a time, so it should take seconds; a failed preload or initial drain exits the process rather than leaving it unready.

**What to do:** a replica that stays unready while running is still reading the tables. Look at Postgres first (slow queries on `entry`, `rule` or `entity`, a saturated `DB_MAX_CONNS` pool), then the logs for `preload entries`, `preload rules`, `preload entities` or `initial eventlog drain` errors, which come with a restart.

## What to watch, in order

1. **`pg_fanout_eventlog_poll_saved_streak`** — the only signal that a replica's dictionary is going stale, and the failure most likely to be reported as "spellcheck is wrong" rather than as an outage.
2. **`rpc_responses_total{code="internal"}`** — the service failing on the request path. Everything else here is about freshness; this is about working at all.
3. **`sum(pg_job_lock_held{name="eventlog-prune"})`** — should be exactly 1. Zero is slow-burning and nothing else will tell you.
4. **`task_restarts_total`** and pod restarts together — every task is `Required`, so a divergence between the two is a crash that was not a clean task exit.
5. **`spell_hunspell_handle_waits_total`** — checks queueing for hunspell. See [Spellchecks are slow under load](#spellchecks-are-slow-under-load).
6. **`go_memstats_heap_inuse_bytes`** — a proxy for dictionary size, watched for step changes rather than levels, because nothing exports the dictionary size directly.

## Common operations

**Check whether a replica is current.** There is no metric for it. Exec into the pod's logs and look for the most recent `pruned eventlog` or drain error; otherwise compare a known-recent entry through `GetEntry` (which reads the database) against `Check/Text` (which reads memory). A disagreement is a stale replica.

**Roll a cookie key.** Add `COOKIE_KEY_2` with a use-after timestamp in the future, deploy, wait for the timestamp to pass, then remove the old key no sooner than the maximum session age after that. Both keys open while only the newest eligible one seals. The README's [Cookie keys](../README.md#cookie-keys) has the format.

**Force a full dictionary reload on a replica.** Restart it. There is no other mechanism — the preload only runs at startup.

**Run the migrations.** `go run ./cmd/setup db migrate` from elephant-platform, before the deploy.

**Count the moderation statuses before a migration that rewrites them.** `SELECT status, count(*) FROM entry GROUP BY 1`, and the same for `rule`. `schema/008_entry_status.sql` maps everything that is not `pending` to `accepted` and its rollback cannot put the old values back, so the count is the only record of what was there.

## Security

**Inbound.** Every RPC requires a valid token; there is no anonymous surface. `spell_write` gates every mutation of a dictionary entry or rule. Reads and spellchecks need only a valid token.

**Two clients, and they are not interchangeable.** The service account, `CLIENT_ID`/`CLIENT_SECRET` (`spell` in the realm; keycloak-configuration keeps its secret at `elephant/spell`), is for reads the service makes on its own behalf; nothing makes one yet, and the entity sync will use it to read the repository eventlog and the entity documents. Its scope list, `eventlog_read` and `doc_read`, is what bounds it: it never gets `doc_write`, since spell writes nothing back. It is in the `redaktionen` unit because the repository evaluates document ACLs against unit membership; without it every entity read is refused.

The web UI's browser client, `UI_CLIENT_ID`/`UI_CLIENT_SECRET` (`spell-ui`, secret at `elephant/spell-ui`), is used only for the login's authorization code flow, with `openid`, `profile`, `email` and `spell_write`. Before v1.8.0 `CLIENT_ID` held the browser client, and a deployment that still sets it that way gives the future sync the wrong account.

**The web UI** is optional: it is served only when `UI_OIDC_PROVIDER` is set, and a warning at startup names `OIDC_PROVIDER`, `OIDC_ISSUER` or `CALLBACK_URL` if they are still set from before the rename. It authenticates through OIDC and calls the service's own RPC implementations in-process, bridging the browser session into the `AuthInfo` the handlers check. The scope check is the same one the RPCs use, so the UI cannot write something an RPC caller could not.

**Cross-site writes to UI routes are refused** and UI pages cannot be framed; both come from howdah's `PageMux` and neither is configurable. A route that must accept a cross-origin post belongs on the bare mux instead.

**Outbound.** The service makes no upstream calls on behalf of a caller. The only outbound traffic is to the OIDC provider, for discovery at startup and for the token exchange during a login — both on its own behalf, neither influenced by a caller. `REPOSITORY_ENDPOINT` is validated but not called yet.

**Secrets:** `CLIENT_SECRET` (the service account), `UI_CLIENT_SECRET` (the UI's browser client), `COOKIE_KEY_*`, and the database connection strings. All come from the environment, via elephant-platform.

**Not a write path:** `Check/Text` and `Check/Suggestions` touch no table and hold no lock.

## Not in place yet

- **Few metrics of this service's own** — the hunspell handle pools, ignored accepted phrases and the entity index only; no eventlog lag, no dictionary size, no spellcheck counters. See [observability.md](observability.md#what-is-missing).
- **No incident history.** The catalogue above is read off the code. The first real incident should be written in with its numbers.
