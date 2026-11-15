# Architecture

How elephant-spell is built: the process model, how a custom dictionary change or a repository entity reaches the tries that answer a spellcheck, each subsystem, and the RPC surface. Start here to understand the system before changing it.

| Document | What it settles |
|---|---|
| [`../README.md`](../README.md) | What the repository holds, how to build and run it, and what every configuration flag does. |
| **`architecture.md`** (this document) | How the service is built, and why. |
| [`ops.md`](ops.md) | Dependencies, deployment shape, bootstrap order, and the failure modes with the signal for each. |
| [`observability.md`](observability.md) | Every metric the service exports and what a change in it means. |
| [`../CONTEXT.md`](../CONTEXT.md) | What the words mean. |
| [`adr/`](adr/) | Why a decision went the way it did, and what was reversed. |

This document does not cover operating the service — no runbooks, no failure signals, no deployment shape. That is [`ops.md`](ops.md).

## Process model

`cmd/spell run` builds one `internal.Application` and hands it to `Application.Run`, which starts five tasks under an `elephantine.ErrGroup`. **All five are registered with `grp.Required`, so the exit of any one of them brings the process down.** There is no degraded mode in which the service serves spellchecks but has stopped following the dictionary. `entity_sync` is the one task that can fail without exiting: it is supervised, and a failure backs off and retries while everything else serves (see [The entity sync](#the-entity-sync)). Without a repository client it returns `elephantine.ErrTaskDisabled`, which leaves the group as if it had never been registered.

| Task | What it does | Shutdown signal |
|---|---|---|
| `server` | HTTP: the three Twirp services, the web UI, and the profiling listener. | `CancelOnQuit` — drains in-flight requests. |
| `subscriber` | Owns the single `LISTEN` connection and its ping-based health check. | `CancelOnStop` |
| `entry_updater` | Preloads the dictionary and the entities, then follows the local eventlog. | `CancelOnStop` |
| `eventlog_pruner` | Deletes events past the retention window, under a job lock. | `CancelOnStop` |
| `entity_sync` | Under the `entity-sync` job lock, runs the initial sync once and then follows the repository eventlog, mirroring entities into the `entity` table. Off unless `REPOSITORY_ENDPOINT` is set. | `CancelOnStop` |

The two shutdown signals are not interchangeable. `server` stops on *quit*, which is the later of the two phases: it keeps serving while the background workers are already winding down, so a request in flight still finds a working spellchecker.

### Startup: one hunspell checker per language

`NewApplication` constructs one `hunspell.Checker` per language with `hunspell.NewCheckerFS`, straight from the embedded dictionaries. Hunspell only reads from the file system, so loading a handle writes the language's `.aff` and `.dic` to a fresh temp directory, calls `Hunspell_create`, which reads both files into its own memory, and removes the directory again. A missing file fails construction: `Hunspell_create` itself reports nothing and would return a handle that accepts no words, so the checker checks the files first.

Each checker loads one handle at startup and more later, under load (see [the hunspell handle pool](#the-hunspell-handle-pool)), so the service needs writable temp space whenever a handle is loaded, not only at startup. A dictionary cannot be swapped without a restart.

Language codes are derived from the filenames — `sv_SE.dic` becomes `sv-se` — so adding a language is a matter of dropping the pair into `dictionaries/` and nothing else.

### Two connection pools

`CONN_STRING` opens the direct pool. If `BOUNCER_CONN_STRING` is set and differs, a second pool is opened for general queries and the direct pool is left to the subscriber alone; otherwise both are the same pool.

| | Queries run on | Query pool size | Direct pool size | Registered as |
|---|---|---|---|---|
| No bouncer | the direct pool | `DB_MAX_CONNS` | (the same pool) | `main` |
| Bouncer | the bouncer pool | `DB_MAX_CONNS` | 2 | `main`, `pubsub` |

**`LISTEN` cannot go through PgBouncer in transaction pooling mode** — the connection that registered the listener is returned to the pool and the notifications go nowhere — which is the whole reason the split exists. A deployment that points `CONN_STRING` at a bouncer has a service that starts cleanly, serves reads, and silently never sees a dictionary change until the fallback poll picks it up a minute later.

**Both pools are sized explicitly**, because pgx's own default of `max(4, runtime.NumCPU())` reads the cpuset rather than the cgroup CPU quota — on Kubernetes that is the node's vCPU count, which makes the pool size a property of where the pod landed. `DB_MAX_CONNS` sizes the pool queries run on and defaults to `DefaultDBMaxConns`, 8. Spellchecking never touches the database, so that pool carries only the dictionary and rule management RPCs — whose writes serialise on the local eventlog's lock anyway — the entry updater, the pruner and its job lock, the entity sync and its job lock on the replica that holds it, and the subscriber's ping when there is no bouncer. The comment on the constant has the arithmetic. With a bouncer the direct pool is `ListenPoolMaxConns`, 2: the `LISTEN` session, which the subscriber hijacks out of the pool, and the ping.

Both are registered with `pg.NewPoolStatCollector`, the query pool as `pool="main"` and the direct pool as `pool="pubsub"` only when it is a separate pool; see [observability.md](observability.md#connection-pools).

## Data flow

### The write path

Every mutating RPC — `SetEntry`, `DeleteEntry`, `RenameEntry`, `SetEntryStatus`, and the `Rules` equivalents — follows the same shape inside one transaction:

```
  RPC handler
      │  requireWriteScope(ctx)              spell_write, or permission_denied
      ▼
  BEGIN
      │  write the entry or rule row         entry / rule table
      │
      │  recordChange():
      │    LOCK TABLE eventlog IN EXCLUSIVE MODE
      │    INSERT INTO eventlog(...) RETURNING id
      │    pg_notify('eventlog', id)
      ▼
  COMMIT                                     row, event and notification
                                             become visible together
```

**The row, the event that announces it, and the notification are written in one transaction, and the exclusive table lock is what makes the log readable.** A writer holds the lock until commit, so the next writer cannot draw its event id until this event is committed and visible. That keeps commit order equal to id order — without it a transaction that drew id 7 could commit after one that drew id 8, and a consumer that had advanced its cursor to 8 would never see 7.

The lock serialises dictionary writes across the whole fleet. That is affordable here because dictionary edits are a human at a keyboard in the admin UI, not a machine-rate write path; it would not be if entries were ever bulk-loaded through the RPC rather than through the importer.

**Entity events are always written in batches**, by `recordEntityChanges`, never through `recordChange`. An entity sync is a machine writing hundreds of rows at a time, so the batch writer takes the lock once per transaction, inserts every event in one statement, and publishes one notification for the batch. The entity sync is its writer; see [The entity sync](#the-entity-sync).

The published id is **only a wake-up**. The consumer ignores the payload and reads everything past its own cursor, so a lost or coalesced notification costs latency and never correctness.

### The read path: `entry_updater`

One goroutine per replica keeps that replica's in-memory tries in line with the database.

```
  ┌─ startup ────────────────────────────────────────────────┐
  │  1. cursor := GetLastEventID()                           │
  │  2. preloadEntries()   pages of 200 by key, all languages│
  │  3. preloadRules()     pages of 200 by id                │
  │  4. preloadEntities()  pages of 200 by uuid, usable only │
  │  5. drainEventlog(cursor)   catch up on startup writes   │
  │  6. loaded = true      /health/ready passes              │
  └──────────────────────────────────────────────────────────┘
                              │
                              ▼
  ┌─ steady state ───────────────────────────────────────────┐
  │  select:                                                 │
  │    <-events        NOTIFY arrived  → drain               │
  │    <-ticker.C      every 1 minute  → drain, then         │
  │                                      updates.Polled(n)   │
  └──────────────────────────────────────────────────────────┘
```

**The cursor is read *before* the preload, and that order is the correctness argument.** The preload then sees a database state at least as new as the cursor, so every event up to the cursor is already reflected in what was loaded and only later events need replaying. Reading the cursor after the preload would open a window in which a write lands between the two and is both missed by the preload and skipped by the cursor. Events that land between the two reads are simply replayed, which is harmless — see below.

The preload pages by key — entries after the last `(language, entry)` read, rules after the last id, entities after the last uuid — rather than by offset. With an offset, a row deleted from a page already read would shift the next unread row back onto that page, and no event would bring it back, since nothing about that row changed.

**The replica is not ready until step 6.** `Run` registers a required readiness check, `custom_dictionary`, on the API server's health server, and it fails until the preload of entries, rules and entities and the initial drain have completed, so a replica that is still loading is kept out of service rather than answering checks against a partial dictionary. The check only reads a flag the updater sets, so it competes with request handling for nothing and cannot fail because the replica is busy — the reason it can be required.

`drainEventlog` reads batches of 500 and keeps reading until a short batch tells it the log is exhausted, so a replica that has been unreachable catches up in one drain rather than one event per tick. The whole catch-up counts as a single `Polled` call regardless of backlog.

#### Replay is idempotent by construction

`applyEvent` never trusts the event's contents beyond its key. For a delete it removes the item; for an upsert it **re-reads the current row and applies that**, and if the row has since been deleted it removes the item instead. So applying events out of order, or applying the same event twice, converges on the current database state rather than on the state at the time the event was written.

This is what makes the preload/replay overlap safe, and it is why the local eventlog can carry only `(language, entry, deleted, kind)` and no payload.

An entry or rule event for a language this replica has no dictionary for is dropped silently. An entity event is not: it goes to [the entity index](#the-entity-index), whatever its language. A rule event goes to the language in the rule's row, not the one recorded on the event, and the rule is taken out of every other language's spellchecker; `SetRule` refuses an update whose language differs from the stored one, so the two only disagree in an event written by an older version.

#### Entity events

An entity event has `kind = 'entity'` and carries the entity uuid in the `entry` column, the way a rule event carries its id. It is applied like the other kinds: a delete removes the entity, and an upsert re-reads the row and loads it, or removes the entity when the row is gone or no longer usable. An event whose key is neither a uuid nor `*` is logged and skipped.

**The reserved key `*` reloads a language.** The replica reads every usable entity of the event's language from the `entity` table, builds a new trie from them and the other languages' entities, and swaps it in. A bulk load writes its rows with no event per row and ends with one reload event per language, so it does not put tens of thousands of events into a log that is pruned after an hour.

### The entity sync

**The one data flow that starts outside this service.** One replica, holding the `entity-sync` job lock, follows the repository eventlog and writes what it learns into the `entity` table; from there the local eventlog carries each change to every replica's entity index exactly as a dictionary edit reaches its tries. Nothing in the request path calls the repository, so a repository outage costs entity freshness and never a check.

```
  ┌─ one replica, under the entity-sync job lock ─────────────────┐
  │  repository eventlog ── koonkie.LogFollower                   │
  │        │  per batch: fetch the published versions first      │
  │        ▼                                                      │
  │  BEGIN                                                        │
  │    upsert / unpublish / delete entity rows                    │
  │    recordEntityChanges   one lock, one INSERT, one NOTIFY     │
  │    sync_state 'entity-eventlog' := follower position          │
  │  COMMIT                                                       │
  └───────────────────────────────┬───────────────────────────────┘
                                  ▼
            local eventlog (kind='entity') → every replica's
            entry_updater → applyEntityEvent → entity index
```

`koonkie.NewLogFollower` polls the tail, waiting ten seconds for new events. It always starts caught up, from a position the initial sync pinned to the tail, so the compacted log it would read first from an older position is never used. **It acts only on the three entity types, and only on publishes and deletes**:

| Repository event | What the sync does |
|---|---|
| `status` `usable`, version 1 or later | Fetches exactly that version and upserts the row with `usable` true. |
| `status` `usable`, version -1 | Sets `usable` false on the row, if there is one. |
| `delete_document` | Deletes the row. |
| anything else, `document` included | Nothing. |

**The sync mirrors what is published, so a `document` event is ignored.** A saved version is not something spell shows until the desk publishes it, and the publish is the `usable` status event, which names the version it points at. This is a deliberate departure from eidos2, which fetches the current version on a `document` event. An upsert also covers an entity with no row yet, so an entity first appears when it is first published.

A fetch refused with `permission_denied` is logged and skipped, and `not_found` is taken as a delete. Any other fetch error fails the batch. Every changed row gets one local eventlog event and nothing else does, so an unpublish or delete of an entity that has no row writes nothing.

**A batch is fetched first and written in one transaction.** The rows, their local eventlog events and the new position commit together, so no repository call is made while the transaction is open, and a failed batch leaves the stored position where it was: the next run redoes the batch, which is safe because every write replaces a whole row. The position is persisted, unlike a replica's [cursor](#the-read-path-entry_updater), because the sync cannot reload the repository on every restart.

The field extraction is `entityFromDocument`, and it is the one place a document becomes an entity: names from the title and the `core/alias` titles, trimmed and deduplicated in their own casing; the description from a person's `core/person` meta block `data.title`, then the short `core/definition`, then the long one, and for a place or organisation from the two definitions alone; and the language lowercased. A document with no title is logged and skipped.

**The follower never replays the repository eventlog's history.** Before it starts, the initial sync has pinned it to the tail and loaded everything published before that from the repository's document listing.

#### The initial sync

**Run once, inside the same job and under the same lock, before the follower starts**, while the `entity-initial-sync` row in `sync_state` does not say `done`. It pages `Documents.ListDocuments` with one selector per entity type, `{type, status: "usable"}`, in the order person, place, organisation. The repository works through the selectors in order and fills each page across their boundaries, so it is one loop. Pages are asked for at 100 documents and can come back shorter, because the repository also caps a page by the size of its documents; only an empty `next` ends the listing.

```
  initialEntitySync, under the entity-sync job lock
  ─────────────────────────────────────────────────
  start   BEGIN  sync_state 'entity-eventlog'      := repository eventlog tail
                 sync_state 'entity-initial-sync' := {listing, started: now()}
          COMMIT
  page    ListDocuments(after) ─▶ entityFromDocument
          BEGIN  upsert rows, updated := now()   (no local eventlog events)
                 sync_state 'entity-initial-sync'.after := next
          COMMIT
  last    BEGIN  upsert rows
                 delete rows with updated < started
                 recordEntityChanges: one '*' reload per language
                 sync_state 'entity-initial-sync' := {done: true}
          COMMIT
```

What the listing gives the sync, and why it is shaped this way:

- **The published version.** The default version mode returns the version the `usable` head points at, the same version the follower fetches, so spell never holds a draft. An entity whose head is an unpublish, or that has never been published, is not listed, so every row the sync writes is `usable`.
- **Whole documents.** The field extraction is `entityFromDocument`, the follower's.
- **A pinned start.** Starting a run stores the repository eventlog's current tail as the follower's position, in the same transaction as the new progress, so whatever is published while the listing is paged is picked up by the follower afterwards. An entity published during the listing may be written twice, which is harmless.
- **Progress per page.** The cursor is the listing's own opaque `next`, stored with the page's rows. A restart resumes from it and redoes at most one page; it does not pin the follower again.
- **Starting over.** A cursor is only valid for the request it came from. A stored cursor that belongs to another listing (the `listing` field records the selectors) starts the run from scratch, and so does one the repository refuses with `invalid_argument`, at most once per run.
- **A reload, not per-entity events.** Pages write their rows without local eventlog events. The last page's transaction records one `kind='entity'`, `entry='*'` event per language that has entities or lost some, and every replica rebuilds those languages from the table. See [entity events](#entity-events).
- **A sweep.** Every row a run writes is stamped with the database's clock, which is after the run's `started`. The rows still older than it once the listing is exhausted are entities the repository no longer lists as usable, deleted or unpublished while nothing was following, and the last transaction deletes them. On a first run there is nothing to sweep; on a re-run it is what repairs a table that drifted. The database's clock is used throughout so that no replica's clock is compared with another's.

A document the extraction refuses is logged and counted, not fatal. A listing call that fails any other way fails the run, which `joblock.Run` retries from the stored cursor.

**Only an operator re-runs it**, by deleting the `entity-initial-sync` row; see [ops.md](ops.md#re-running-the-initial-entity-sync). It is the heavy operation the admin UI's reload buttons deliberately do not offer.

#### Supervision

The job runs under `joblock.Run`, so a failing run is restarted with backoff and the lock is released while it waits, letting another replica take the sync over. A run counts as healthy after a minute (`entitySyncHealthyRuntime`), and a sync that keeps failing for half an hour (`entitySyncGiveUpAfter`) returns its error and ends the process. That is longer than eidos2's seven minutes because a repository outage fails every replica in turn: a budget shorter than the ten minutes Kubernetes needs to reset a container's restart backoff would put the whole fleet into `CrashLoopBackOff` over an outage that only costs freshness, while half an hour still escalates a sync that can never succeed. elephantine v0.32 replaced the failure count (`MaxConsecutiveFailures`) with this budget.

The service account's token is fetched lazily on the first repository call, with the scopes `eventlog_read` and `doc_read` and nothing else, and only when the sync is on. So neither an unreachable repository nor an unreachable token endpoint keeps a replica from starting and reporting ready; the sync fails and backs off instead.

### Recovery: when `LISTEN` is quietly dead

A TCP connection that is dead but not closed will accept a `LISTEN` and deliver nothing. Two mechanisms cover it, and they are independent:

- **The `Subscriber`'s own ping.** It notifies itself on a ping channel every `PING_INTERVAL` (default 5m) and reconnects if none arrives within `PING_GRACE` (default 7m).
- **The `FanOut` recovery tracker.** Every fallback-poll drain that *found work* without an intervening notification increments a streak; a notification resets it. Past the threshold the tracker calls `subscriber.Bounce` to rebuild the connection.

The second is the interesting one, because it catches the case the ping cannot: a connection healthy enough to carry the service's own pings but not the notifications it is subscribed to. The signal is `pg_fanout_eventlog_poll_saved_streak` — see [observability.md](observability.md#local-eventlog-fanout).

### `eventlog_pruner`

Runs under the `eventlog-prune` job lock so exactly one replica prunes, ticks every 15 minutes, and deletes events older than **one hour**.

An hour is short for an eventlog, and deliberately so. **Nothing recovers from the local eventlog across a restart** — a replica that comes back reloads full state from the `entry`, `rule` and `entity` tables and resumes from the latest id. The window therefore only has to exceed consumer lag on a *running* replica: the one-minute fallback poll plus listener reconnect and bounce recovery. It is not a retention policy in the elephant-repository sense and nothing downstream may treat it as one.

A failed prune is logged and not fatal; the lock is kept and the next tick retries.

## The spellchecker

One `*Spellcheck` per language, each holding a hunspell checker with its pool of handles, four tries, the loaded entries by text, a rule map and a count of the words the entries have added to hunspell, behind a single `sync.RWMutex`, and a pointer to the process's one [entity index](#the-entity-index). Checks take the read lock; local eventlog application takes the write lock.

### Four tries, not one

| Trie | Holds |
|---|---|
| `trie` | Case-sensitive phrases, keyed by exact text. |
| `mistakeTrie` | Case-sensitive common mistakes. |
| `ciTrie` | Case-insensitive phrases, keyed by case-folded text. |
| `ciMistakeTrie` | Case-insensitive common mistakes. |

Entries are case-insensitive by default: a lowercase common mistake is caught when the word appears capitalised at the start of a sentence, and the suggestion takes on the matched word's leading capital. An entry that sets `case_sensitive` is routed to the exact-case pair instead, which is what a proper noun needs.

**An entry lives in exactly one pair, chosen at insert time**, so a lookup consults both and the routing decision is never made on the hot path.

**A key holds every entry that claims it.** Two entries can share a common mistake, one entry's text can be another's form target, and two case-insensitive entries can differ only in case ("Polen" and "polen" are two rows, since the primary key is case-sensitive). A match reports the suggestions of all the entries on its key, deduplicated, with the level and status of the first entry at the most severe level. An entry is identified by its exact text, so updating or removing it takes out its own claims and leaves the other entries on a shared key alone.

### The hunspell handle pool

A hunspell handle is not safe for concurrent use, and a suggestion search on one takes 20–110 ms per misspelled word in Swedish, so a single handle per language would serialise every check that runs hunspell. **Each `hunspell.Checker` holds a pool of handles loaded from the same dictionary** and lends one to each `Spell`, `Suggest` or `Stem` call, which keeps it until the call is done, including freeing hunspell's result list.

The pool starts with one handle and grows to at most `HUNSPELL_HANDLES` (`hunspell.DefaultHandles`, 4). When a call finds every handle busy it starts loading one more in the background, if the pool has room, and waits for whichever handle comes free first; the wait ends with the caller's context. Loading continues while calls are still waiting. A pool never shrinks. **Growing on contention keeps the memory where the traffic is**: an extra handle costs as much as the first one (measured RSS: fi-fi 41 MiB, nb-no 20 MiB, nn-no 13 MiB, da-dk 12 MiB, sv-se 9 MiB, en-gb and en-us 4 MiB each), so a full pool for all seven languages would add about 310 MiB and three seconds of startup, where in practice only the languages under concurrent load grow.

**Custom words reach every handle at once.** `Add` and `Remove` take the checker's write lock, take every handle out of the pool, change each one, and put them all back, so a call sees either none of the handles changed or all of them, and never a handle that is half-way through an update. While that happens, checks for the language wait. Every update is also kept in an ordered log that a newly loaded handle replays before it is handed out. The log is not compacted, because hunspell's add and remove change a word's affix flags, so their combined effect depends on the order of the whole history; it is dropped once the pool has reached its maximum, since no handle will be loaded to replay it.

**Words are only removed from hunspell if an entry put them there.** An entry's text and form targets are added to hunspell so the hunspell pass accepts them. Each such word is reference-counted across entries, and on the first claim the spellchecker records whether hunspell already accepted it. A word is removed only when the last claim goes away and hunspell did not know it before, because hunspell's remove marks a word forbidden: removing a base dictionary word would make it and its inflections misspelled until restart.

### Phone numbers, email addresses and URLs are masked first

`Check` blanks out these before any pass runs. The segmenter would otherwise take them apart at `/`, `@` and `-` and hand hunspell the pieces (`forms`, `gle`, `ouiwJ6gJapE98Rru5`), and the `{digit}-{digit}` dash rule would fire inside a phone number. `ignoredSpans` finds them as whitespace-delimited tokens in the raw text, with wrapping punctuation trimmed, and `maskSpans` overwrites each one with spaces, one per byte, so the byte offsets every pass reports still address the source text and the reported spans are computed from the source.

The shapes are deliberately narrow, because a false positive here hides a real error:

| Ignored | Not ignored |
|---|---|
| `+46`, `0720-349665`, `08/692`, `010-123` — digits joined by `+ - / ( )`, starting with `+` or with a `0` trunk prefix of at least two digits and five digits in all | `0-2`, `08-12`, `1990-1995`, `2024-11-03`, a plain number |
| `name@example.com`, `mailto:info@tt.se` | `@ttnyheter` |
| `https://…`, `www.tt.se`, `forms.gle/abc`, `tt.se` | `t.ex.`, `p.g.a.`, `kl.14`, `Rom.Sedan` — a bare domain needs labels of two or more characters and a lowercase top-level domain |

A word that mixes letters and digits (`2o24`) is not a number and is still checked. This runs on the raw text rather than on tokens for the same reason the rules do; see [ADR-0001](adr/0001-patterns-compile-to-regex.md).

### Phrase matching

A sliding window of up to five words (`MaxPhraseWords`) runs over the text via `EachPhrase`, and each window is looked up in the tries. Letter tokens, number tokens and tokens that mix the two count as words, so an entry can start or end on a number ("Formel 1", "covid-19", "G-7"); only letter tokens go on to hunspell, so a number is never reported as misspelled.

`SetEntry` and `RenameEntry` refuse an entry text, an expanded common mistake, or either side of a form with more words than the window holds, with `InvalidArgument` naming the field, since such a phrase could never match. Words are counted by `PhraseWordCount`, the same way the window counts them. A stored row that is over the limit, written before the check existed, is skipped with a warning when it is loaded, by the preload and by the local eventlog alike, rather than failing the load.

An entry's common mistakes may expand to at most `MAX_EXPANSIONS` strings in total (`DefaultMaxExpansions`, 200), all of its `{A|B}` patterns together, because every expansion is a trie key held by every replica: a hundred bytes of `{a|b}` groups would otherwise expand to 2^20 strings. `Expand` multiplies the option counts before generating anything and returns an `*ExpansionLimitError` when the product is over its limit, so a pathological pattern costs nothing to refuse. `SetEntry` refuses an entry over the limit with `InvalidArgument` on `entry.common_mistakes`, naming the count and the limit; the entry form's preview and expansion list count without expanding and mark the line that takes the entry over the limit as an error. A stored row over the limit (written before the check, or under a higher limit) is skipped with the same "skip entry that cannot be matched" warning at load and from the local eventlog. `AddPhrase` also stops at the limit, and logs each common mistake it skips, whether for the limit or because it fails to parse. The leading-case variants a case-sensitive entry gets as implicit common mistakes do not count towards the limit, since the editor cannot see them, but there are at most 63 of each phrase (only phrases with up to six capitalised words get them), so an entry has at most 64 × (limit + 1) mistake keys.

The word segmenter buffers its whole input and returns nothing but an error for anything over 64 KiB, so `segmentTokens` feeds it the text in pieces of at most 32 KiB, cut after ASCII whitespace where the next character always starts a new token, and offsets every token back into the whole text. Both the trie pass and the hunspell pass read the text through it. The window carries over from one piece to the next, so a phrase that straddles a cut still matches. A run of more than 32 KiB with no place to cut is passed on as a single non-word token: it is not checked, and the text around it is. A segmenter error fails the check rather than producing an empty result. Longer matches win: `resolveLongest` sorts candidates by length and suppresses any that overlap a longer one it has kept, so "Mexico City" is not also reported as a match on "Mexico". It tracks the area the longer matches cover rather than comparing every pair, and the spans are converted to rune offsets in one pass over the text, so a check stays close to linear in the number of matches.

Context guards are evaluated after the trie has located a match — `before`, `after`, `not_before`, `not_after` against the neighbouring word — which is cheap precisely because it happens last. The neighbouring word is a run of letters and ASCII digits separated from the match by ASCII whitespace only, found by walking outwards from the match, so a guard looks at the few characters next to the match and not at the rest of the text.

`Check` stops with the context's error once the caller's context ends: between words in the hunspell pass, every 1024 phrases in the trie pass and between rules, and `Text` checks it between the texts of a request. A request the client has given up on no longer keeps hunspell busy.

Every valid phrase, every accepted phrase, every entity name and every reported mistake is then hidden from the hunspell pass by masking its byte span with `maskSpans`, so only that occurrence is skipped: a valid entry "hen" does not take the letters out of "hennes".

#### Accepted phrases

`TextRequest.accepted` lists phrases the user has accepted in the client. `Text` folds them into one `AcceptedPhrases` set per request, shared by every text in it, and `Check` honours the set at three points:

- **As a known-good span.** A window whose case-folded text is accepted becomes a silent candidate, exactly like a valid custom phrase, so `resolveLongest` drops every shorter correction overlapping it: accepting "Mexico City" stops the "Mexico" rule inside it.
- **On emission.** A kept correction whose case-folded text is accepted is not reported. This is needed as well as the span because `resolveLongest` keeps equal-length overlaps, so a rule on exactly "Mexico" survives an accepted "Mexico".
- **In the hunspell pass.** The accepted window is masked with the other handled spans, so its words never reach hunspell, while the same letters inside another word still do.

Accepted phrases are case-folded where entity names are not: an accepted phrase only ever removes a flag, so a casing requirement would buy nothing and would stop a sentence-initial acceptance carrying over to the same word mid-sentence. They use the same five-word window as everything else; there is no derived window. `NewAcceptedPhrases` drops a phrase with more words than `MaxPhraseWords` and `Text` counts it in `spell_accepted_ignored_total`, since a client cannot count words the way the segmenter does and refusing would fail every check of the document over one acceptance. The limits a client can check for itself, `MaxAcceptedPhrases` (1000) and `MaxAcceptedPhraseBytes` (512), are refused with `InvalidArgument` on `accepted`. `Suggestions` has no such list; a client must not ask for suggestions on a span it has accepted.

### The entity index

Entities are not held per spellchecker. The process holds one `*EntityIndex` on the `Application`, with the entities of every language in it, because a check falls back to entities in other languages and one copy is smaller than several; [ADR-0004](adr/0004-one-shared-entity-index.md) has the reasoning. An entity whose language has no dictionary in this build is loaded too, as a fallback for the other languages.

The index is a single exact-cased trie from entity name to every entity known by it, since several entities often share a name. There is no case folding and no case-insensitive pair as entries have: an entity name matches only with its stored casing. A name is registered with surrounding whitespace trimmed, and the title is always one of the names.

**Entity names use the same five-word window as everything else**; there is no window derived from the longest name. A name with more words than `MaxPhraseWords` is stored with its entity, but kept out of the trie because no window could match it. It is logged when it is loaded and counted in `spell_entity_names_too_long`, and the entity is still found by its shorter names, if it has any.

Checks take the index's read lock. Writers are serialised by a separate mutex and take the write lock only to change what readers see. A reload builds its new trie while checks go on reading the old one, and holds the write lock only for the swap, so memory holds both tries for the duration. The value under a name is never changed in place, so a lookup result stays valid after the lock is released. As with the entry tries, an emptied key is cleared with `Put(key, nil)`, because `Delete` panics on multi-byte keys in dghubble/trie v0.1.0.

#### Entity recognition

Every spellchecker holds a pointer to the shared index (`WithEntityIndex`), and `Check` looks each phrase window up in it next to the entry tries, so recognition costs one more trie probe per window and no extra pass. The index's read lock is taken once around the whole window pass, inside the spellchecker's own; the index's writers never take a spellchecker's lock, so the two cannot deadlock.

**Every entity name found in its exact casing is reported**, at `LEVEL_ENTITY`, whether or not the text would otherwise have been flagged: "Stockholm" is reported although hunspell knows it. The name is an entry candidate in `resolveLongest` like any other, so "Mexico City" suppresses the "Mexico" rule inside it and the person "Anna Andersson" suppresses the person "Anna", and its span is masked from hunspell like a valid phrase, so an unknown name is no longer one error per word. `custom_only` does not suppress entities: they are a custom result. An accepted phrase suppresses an entity like any other correction.

**Exact casing is what makes reporting every match safe.** "Sten" is the person and "sten" is not; "By" and "Bra" likewise. Nothing folds case: there is no case-insensitive trie and no leading-case variants, which for entities would register "sten", "by" and "bra" as names. What is left is a capitalised ordinary word at the start of a sentence, which is recognised, and a miscased name ("zlatan ibrahimović"), which is not.

The correction carries one suggestion per candidate: the entity's title verbatim as text, whatever name matched, with its description, uuid and raw type (`core/person`). **Candidates are the entities in the check's language if there are any, otherwise every entity known by the name**, ordered by title and then uuid, without promoting those that have a description, and capped at `MaxEntityCandidates` (10). They are attached whatever `TextRequest.suggestions` says, since they are what the correction is for, and they cost no hunspell call.

An entity and another correction on the same text are reported as one entry: the correction's suggestions first, then the candidates, at `LEVEL_ERROR` if either is an error and otherwise at `LEVEL_ENTITY`, so an entity wins over a `LEVEL_SUGGESTION` entry or rule. This is the one place where corrections on the same text are merged rather than the first one reported as it is; an entry and a rule on the same text with no entity are still reported as the first of them, with the union of their spans.

A stored correction level `Check` does not know is logged and reported as `LEVEL_ERROR` rather than as `LEVEL_UNSPECIFIED`.

### Pattern rules

Rules match token patterns the tries cannot express: number ranges, gaps between words, context-dependent corrections. A pattern compiles to a safe RE2 regex; `{digit}`, `{word}` and `{gap(N)}` are placeholders and **everything else, whitespace included, is matched literally and case-insensitively**. So `{digit}-{digit}` matches `12-15` and not `12 - 15`.

#### This replaced a token-based matcher

The first implementation segmented the text into tokens and matched against those, which meant whitespace was ignored inconsistently — `5kr` never split into `5` and `kr`. Making whitespace significant was the fix, and it is why the pattern syntax is brace-delimited rather than token-delimited. Do not reintroduce a matcher that runs the word segmenter before pattern matching; see [ADR-0001](adr/0001-patterns-compile-to-regex.md).

Rules are keyed by a generated sequential id, not by name. The name is a non-unique human-readable label that can be edited and duplicated; see [ADR-0002](adr/0002-rules-keyed-by-id.md) for what keying on the name cost.

## The web UI

Optional: it is mounted only when `UI_OIDC_PROVIDER` is set, and then logs in with its own browser client (`UI_CLIENT_ID`), never with the service account in `CLIENT_ID`. Without it the RPC surface serves alone. Built on [howdah](https://github.com/ttab/howdah): OIDC login, a `PageMux` for the UI routes, and the service's own RPC implementations called in-process rather than over the wire. `bridgeServiceAuth` turns the browser session into the `AuthInfo` the RPC handlers expect.

The sections are Dictionaries, Rules, Moderation, Spellcheck (a scratch pad for trying text against the current state), Entity sync and Documentation.

### The entity sync page

`EntitySyncUI` at `/entities/` shows the state of the [entity sync](#the-entity-sync) and holds the reload buttons; both routes need `spell_write`. **There is no entity browser and nothing to edit**: entities are managed in eidos2, and a page that changed them would be a second source of truth for something this service only mirrors.

The page is read from the database and from the index of the replica that serves it, never from the repository:

- the `entity-sync` job lock's holder and when it last renewed the lock, which says the sync is running;
- the follower's stored position, whether it is following the tail or still catching up on the compacted log, and the repository timestamp of the last event it applied, which the follower stores with its position as `last_event` so that the page can show the lag without asking the repository;
- the initial sync's state, and while it runs the number of rows written since it `started`;
- per language, the usable and unpublished rows in the `entity` table next to what this replica's index has loaded and how many of its names are too long to match.

Every age is measured against the database's clock. The page is mounted whenever the UI is, and says so when the entity sync is off: the entities already in the table are still matched and can still be reloaded.

**The reload buttons record reload events and nothing else.** For one language, or for every language that has rows or is loaded on the replica handling the request, a press records one `kind='entity'`, `entry='*'` event in the local eventlog through `recordEntityChanges`, and every replica rebuilds those languages from the table (see [entity events](#entity-events)). It never runs the [initial sync](#the-initial-sync) again: that reads the whole repository and belongs to an operator who has decided the table is wrong, not to someone guessing at a button.

**Two protections come from the `PageMux` and are not configurable**: a cross-site `POST`/`PUT`/`PATCH`/`DELETE` is refused with a 403, and every UI response carries `Content-Security-Policy: frame-ancestors 'none'`. Anything that must be posted to from another origin belongs on the bare `http.ServeMux` instead.

### Sessions are sealed, and that needs a key

howdah has no mode that writes an OAuth2 refresh token to the browser in the clear. The session cookie is sealed with AES-256-GCM under a keyring read from `COOKIE_KEY_*` at startup, and **with the UI on, the service refuses to start without at least one currently usable key**. See the README's [Cookie keys](../README.md#cookie-keys) for the format and the rollover.

### The guide is served out of `docs/guide/`

`docs/docs.go` embeds `guide/*.md` and `DocsUI` renders **every** markdown file it is handed into a page in the admin UI navigation. The embed is scoped to `guide/` for exactly that reason: `architecture.md` sitting next to `dictionaries.md` would be published to the quality desk. `docs/adr/` and `docs/agents/` are safe because the embed is not recursive, but a new top-level `docs/*.md` is only safe because it is not in the embed list.

## RPC surface and scopes

Three Twirp services, all mounted through `elephantine.APIServer` with `ServiceAuthRequired`, so **every RPC needs a valid token** and an anonymous caller is refused before the handler runs.

| Service | RPCs | Scope |
|---|---|---|
| `elephant.spell.Check` | `Text`, `Suggestions` | Any authenticated caller. |
| `elephant.spell.Dictionaries` | `SupportedLanguages` | Any authenticated caller. |
| | `GetEntry`, `ListEntries`, `ListDictionaries`, `SetEntry`, `SetEntryStatus`, `RenameEntry`, `DeleteEntry` | `spell_write` |
| `elephant.spell.Rules` | `GetRule`, `ListRules`, `SetRule`, `SetRuleStatus`, `DeleteRule` | `spell_write` |

`requireWriteScope` is the single gate for the second and third groups.

Every RPC lower-cases the language code it is given, so `SV-SE` and `sv-se` name the same dictionary for writes, reads and checks alike. A write (`SetEntry`, `SetEntryStatus`, `RenameEntry`, `DeleteEntry`, `SetRule`) refuses a language with no spellchecker with `InvalidArgument`. A rule keeps the language it was created in: `SetRule` refuses an update that names another one.

A moderation status is `pending` or `accepted`. `SetEntry`, `SetEntryStatus`, `SetRule` and `SetRuleStatus` refuse anything else with `InvalidArgument`, and `ListEntries` and `ListRules` refuse it as a `status` filter. The moderation queue counts and lists exactly the `pending` rows, so a misspelt status used to take an item out of the queue without a trace; the `entry_status` enum on both tables is the storage half of the same guarantee.

`ListEntries` and `ListRules` return pages of `page_size` rows, 100 when it is unset and at most `MaxPageSize` (500) — a larger size is capped, not refused. A negative `page` is refused with `InvalidArgument`.

### One implementation, two mounts

Each service is mounted twice: `RegisterAPI` puts it on `/twirp/elephant.spell.<Service>/` and `RegisterConnect` on `/elephant.spell.<Service>/`. Both are served by the same `*Application` — the generated `spellconnect.New<Service>ServiceHandler` adapts the plain `spell.<Service>` interface, so there is no second set of methods to keep in step.

**The handlers are written in the Connect error vocabulary and never name a protocol.** `rpc.RequiredArgument`, `rpc.NotFound`, `rpc.Internalf` and the rest produce `*connect.Error` values; the Connect mount renders them directly, and the Twirp mount's `rpc.TwirpInterceptor` — installed for you by `ServiceOptions.ServerOptions` — translates code, message and meta on the way out. A handler that reaches for a `twirp.*` error instead would answer a Connect caller with an uncoded `unknown`.

**The web UI is the exception, and it is why `rpcErrorToHTTP` reads Connect codes.** The UI calls the RPC implementations in process, so no mount and therefore no interceptor stands between them: it sees the `*connect.Error` itself.

`rpc_protocol_responses_total{protocol=...}` is what says when the Twirp mount can be retired; see [observability.md](observability.md#rpc-surface).

An unauthenticated or unparseable token is answered `unauthenticated` (401). `permission_denied` (403) is reserved for a caller we did identify and that lacks `spell_write`.

`custom_only` on `Text` and `Suggestions` skips the hunspell pass entirely, so a caller can surface the editorial rules without hunspell's own corrections mixed in.

## Schema

| Table | Holds |
|---|---|
| `entry` | Custom dictionary entries, keyed by `(language, entry)`. Forms, common mistakes and guards live in a jsonb `data` column. `level` is the `entry_level` enum and `status` the `entry_status` enum (`pending`, `accepted`). |
| `rule` | Pattern rules, keyed by a sequential id, with `language` indexed. `level` and `status` share the entry table's enums. |
| `eventlog` | The local eventlog. `(language, entry, deleted, kind)`; no payload. `kind` routes an event to the word store, the rule store or the entity index — rules used to live on the entry row, and [ADR-0003](adr/0003-rules-live-in-their-own-table.md) says what that cost. |
| `entity` | Entities mirrored from the repository, keyed by uuid, with `language` indexed. `names` is an array holding the title and the alias titles. Only `usable` rows are loaded; an unpublished entity keeps its row with `usable` false. |
| `sync_state` | Named jsonb state for background followers. `entity-eventlog` holds the entity sync's repository eventlog position, `{"position": N, "caught_up": bool, "last_event": time}`, the last being the repository timestamp of the last event applied; `entity-initial-sync` the initial sync's progress, `{"done": bool, "listing", "after", "started"}`. |
| `job_lock` | The `eventlog-prune` and `entity-sync` locks. |
| `schema_version` | tern's migration state. |

Queries are compiled by sqlc from `postgres/queries.sql`. `postgres/entry.go` is the hand-written exception, holding the `data` column's Go types.

**Migrations are never applied by the service.** `mage sql:migrate` locally, `go run ./cmd/setup db migrate` in elephant-platform.

## Pending work

**Few metrics of its own.** The service's own collectors are the hunspell handle pools (`spell_hunspell_*`), the ignored accepted phrases and the entity index (`spell_entities_loaded`, `spell_entity_names_too_long`), the entity sync (`spell_entity_sync_*`), beside the pool statistics and the repository client instrumentation `main` wires up: everything else on `/metrics` comes from elephantine, koonkie's follower position, the job lock, the FanOut recovery tracker and the Go runtime. There is no counter of spellchecks by language, no gauge of entries or rules loaded per replica, and no measure of local eventlog lag — so "is this replica's dictionary current?" is not answerable from monitoring, only from the logs. See [observability.md](observability.md#what-is-missing).

**Readiness covers startup only.** The `custom_dictionary` check keeps a replica out of service until its first preload and drain are done, but once set it stays set: a replica whose `entry_updater` later fails to drain keeps taking traffic with a stale dictionary.
