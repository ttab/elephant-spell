# Changelog

Everything from v1.0.0 forward is documented here; the releases before it are
in the git history only. Entries are derived from the release tags, and the
linked PRs hold the detail.

## [v1.8.0] - 2026-12-14

**Behaviour change (entities in `Text`):** a name of a person, place or
organisation known in the repository, found with its exact casing, is now
reported at the new `LEVEL_ENTITY` with one suggestion per candidate entity
(its title, description, `uuid` and `type`), whether or not the text would
otherwise have been flagged, under `custom_only` too. So "Stockholm" now gets
an entry, and an unknown name that used to arrive as `LEVEL_ERROR` per word
arrives as one `LEVEL_ENTITY` entry. A client must handle the new level and
must not render it as an error; there is no flag that restores the old
behaviour. It takes effect once the entity sync has mirrored the repository's
entities, which its initial sync does on its first run. See
[entity recognition](docs/architecture.md#entity-recognition).

**Behaviour change (scope prefix and key-bound tokens):** `JWT_SCOPE_PREFIX`
(`--jwt-scope-prefix`) is now stripped from the start of each scope only, where
it used to be stripped at any word boundary inside a scope, and scopes are
split on spaces only. A token carrying a `cnf` claim is refused, where it used
to be accepted as a bearer token; the identity provider's session tokens carry
none and are unaffected. Both come with elephantine v0.31; a deployment that
sets no scope prefix has nothing to do.

**Behaviour change (languages and paging in the dictionary and rule RPCs):**
the dictionary and rule RPCs now lower-case the language code, as `Text` and
`Suggestions` already did, and `SetEntryStatus`, `RenameEntry` and
`DeleteEntry` refuse a language with no spellchecker with `InvalidArgument`,
where they used to answer `NotFound` or do nothing. `SetRule` refuses an
update whose language differs from the rule's own with `InvalidArgument` on
`rule.language`. `ListEntries` and `ListRules` refuse a negative `page` with
`InvalidArgument` and cap `page_size` at 500. See
[RPC surface and scopes](docs/architecture.md#rpc-surface-and-scopes).

**Behaviour change (moderation status):** a status is `pending` or
`accepted`, and `SetEntry`, `SetEntryStatus`, `SetRule` and `SetRuleStatus`
refuse anything else with `InvalidArgument` on the status field, as
`ListEntries` and `ListRules` do for a `status` filter. Any string used to be
stored, and anything but `pending` silently left the moderation queue. The
README's examples said `approved`; the UI has always written `accepted`,
so a client matching `MisspelledEntry.status` against `approved` has to match
`accepted`. The migration below maps every stored status other than `pending`
to `accepted`.

**Behaviour change (five-word phrase limit):** `SetEntry` and `RenameEntry`
refuse an entry text, common mistake (after `{A|B}` expansion) or form with
more than five words with `InvalidArgument` naming the field (`entry.text`,
`entry.common_mistakes`, `entry.forms` or `new_text`). Such phrases used to be
stored and never matched. **Check before deploying**: a stored entry over the
limit is skipped with a "skip entry that cannot be matched" warning when it is
loaded; shorten it to bring it back. See
[phrase matching](docs/architecture.md#phrase-matching).

**Behaviour change (expansion limit):** an entry's common mistakes may expand
to at most 200 strings in total, all of its `{A|B}` patterns together, set by
`MAX_EXPANSIONS` (`--max-expansions`). `SetEntry` refuses a larger entry with
`InvalidArgument` on `entry.common_mistakes`, where any pattern used to be
expanded in full. **Check before deploying**: a stored entry over the limit
is skipped with the same warning when it is loaded, and stops matching until
it is split or `MAX_EXPANSIONS` is raised. See
[phrase matching](docs/architecture.md#phrase-matching).

**Breaking (clients and configuration):** `CLIENT_ID` and `CLIENT_SECRET`
now hold a new service account, `spell`, for the service's own reads of the
repository; the web UI's browser client moves to `UI_CLIENT_ID`,
`UI_CLIENT_SECRET`, `UI_OIDC_PROVIDER`, `UI_OIDC_ISSUER` and `UI_CALLBACK_URL`
(were `CLIENT_ID`, `CLIENT_SECRET`, `OIDC_PROVIDER`, `OIDC_ISSUER`,
`CALLBACK_URL`). With `UI_OIDC_PROVIDER` unset the UI is not served and no
`COOKIE_KEY_*` is needed. `REPOSITORY_ENDPOINT` is new and turns the entity
sync on; `NO_ENTITY_SYNC` keeps it off. Before the deploy: in
keycloak-configuration, rename the `spell` client to `spell-ui` and add the
`spell` service account (`eventlog_read`, `doc_read`, in `redaktionen`); in
Vault, write the new `elephant/spell-ui` secret, while `elephant/spell` becomes
the service account's, and give the deployment the service account as
`CLIENT_*` and the UI client as `UI_CLIENT_*`; then set `REPOSITORY_ENDPOINT`
and allow egress to the repository. Out of order, the UI silently stays off
and `CLIENT_ID` is the wrong account. See [Configuration](README.md#configuration)
and [Security](docs/ops.md#security).

**Behaviour change (entity sync):** with `REPOSITORY_ENDPOINT` set, one
replica at a time, under the new `entity-sync` job lock, follows the
repository eventlog and mirrors every published person, place and
organisation into the `entity` table. Its first run is an initial sync that
lists every published entity through `Documents.ListDocuments` before the
follower starts, so the repository must run elephant-repository v1.11.0 or
later, the first to serve it; until
the initial sync completes, nothing new is mirrored. An operator re-runs it by
deleting the `entity-initial-sync` row in `sync_state`, see
[re-running the initial entity sync](docs/ops.md#re-running-the-initial-entity-sync).
A failing sync backs off and retries while the replica keeps
serving, and ends the process after half an hour of failures. Alert on
`spell_entity_sync_events_total{outcome="denied"}`: a service account the
repository refuses makes the sync run cleanly and mirror nothing. See
[the entity sync](docs/architecture.md#the-entity-sync) and
[entity sync](docs/observability.md#entity-sync).

**Behaviour change (hunspell memory grows under load):** each language now
loads up to `HUNSPELL_HANDLES` (`--hunspell-handles`, default 4) hunspell
handles, so that checks run hunspell in parallel instead of one at a time. A
language starts with one and loads another whenever a check finds every
handle busy; each extra handle adds 4–41 MiB of resident memory outside the Go
heap. Review the memory limit before deploying, or set `HUNSPELL_HANDLES=1`
for the old behaviour. See
[the hunspell handle pool](docs/architecture.md#the-hunspell-handle-pool) and
[hunspell handle pools](docs/observability.md#hunspell-handle-pools) for the
new `spell_hunspell_*` metrics.

**Build (arm64 images):** the release image is now published for
`linux/arm64` as well as `linux/amd64`, under the same tag. The build stage
cross-compiles on the builder's platform, with the target's `libhunspell-dev`
from Debian multiarch and a gcc for the target, so the arm64 build does not
run under emulation.

**Migrations:**

- `schema/008_entry_status.sql` sets every `entry` and `rule` status other
  than `pending` to `accepted`, then turns both `status` columns into the new
  `entry_status` enum (`pending`, `accepted`), `NOT NULL` with default
  `pending`. Run it before the deploy: the new code writes and filters on the
  enum. No maintenance window; it rewrites both tables under a short lock. Its
  rollback returns the columns to `text` but cannot restore the values it
  mapped, so count them first:
  `SELECT status, count(*) FROM entry GROUP BY 1`, and the same for `rule`.
- `schema/009_entity.sql` creates the `entity` table, which mirrors the
  repository's entities, and the generic `sync_state` table. Run it before the
  deploy: a replica preloads the entity table at startup and exits without
  it. No maintenance window; both tables are new.

Changes:

- `Text` honours `TextRequest.accepted`: the words and phrases listed there
  are not reported in any of the request's texts, hide shorter overlapping
  corrections, and are kept from hunspell, matched case-insensitively. At most
  1000 phrases of 512 bytes are allowed; a phrase over five words is ignored
  and counted in `spell_accepted_ignored_total`. A client must not call
  `Suggestions` for a span it has accepted. See
  [accepted phrases](docs/architecture.md#accepted-phrases).
- Entries that share a key no longer overwrite each other: two entries with
  the same common mistake both suggest, an entry named after another entry's
  form target no longer wipes that entry, and entries that differ only in case
  are kept apart. Removing or updating one leaves the others intact.
- Entries, common mistakes and forms that start or end on a number, such as
  "Formel 1", "covid-19" or "G-7", now match, and a valid one no longer gets
  its letters reported by hunspell. Numbers are still never spellchecked.
- Entries, common mistakes and forms of up to five words now match, where the
  limit used to be three.
- A valid entry or common mistake no longer hides its letters inside other
  words from the hunspell pass: with an entry "hen", "hennes" used to be
  checked as "nes".
- Deleting or updating an entry for a word in the base dictionary no longer
  makes that word and its inflections misspelled until restart.
- Texts over 64 KB are now checked in full. A custom-only check of such a text
  used to return no corrections, and a full check failed with an internal
  error.
- `GetEntry` answers `NotFound` for a missing entry, and `RenameEntry`
  answers `AlreadyExists` when the target text is created at the same time,
  where both used to return an internal error. A `Suggestions` call whose
  client has gone away ends as cancelled rather than as an internal error.
- A dictionary entry's page in the UI is now at
  `/dictionaries/{language}/entries/{text}`, so entries whose text is `new`,
  `entries`, `_new`, `_validate` or `_expansions` can be opened and saved.
  Links to the old `/dictionaries/{language}/{text}` address redirect to the
  new one.
- The entry form offers the correction level only once the entry has a common
  mistake or a form, since the level applies to nothing else; an entry keeps
  the level it has stored. See
  [words with several senses](docs/guide/dictionaries.md#words-with-several-senses).
- The entry form's common-mistakes preview counts combinations without
  generating them, and marks the line that takes the entry over the
  expansion limit.
- The admin UI has a new **Entity sync** page at `/entities/`, for users with
  `spell_write`. It shows which replica runs the sync, its position, the age
  of the last event applied, the initial sync's progress and the entity
  counts per language, and its **Reload** buttons make every replica rebuild
  one language or all of them from the `entity` table. It edits no entity and
  never reads the repository. See
  [the entity sync page](docs/architecture.md#the-entity-sync-page).
- The UI's spellcheck page shows a recognised entity as `Entity` rather than
  as an error.
- In the UI, the moderation page refuses a negative page number instead of
  failing, and a rule's page answers 404 when the rule belongs to another
  language than the address names.
- A replica reports ready on `/health/ready` only once it has loaded the
  custom dictionary, rules and entities, through the new `custom_dictionary`
  check, so a new pod no longer answers checks without its custom entries
  during a rollout. See
  [A replica does not become ready](docs/ops.md#a-replica-does-not-become-ready).
- The service now refuses to start when a dictionary file is missing, where it
  used to start with a language that accepted no words.
- An entry or rule deleted while a replica starts no longer makes it skip
  loading another one until its next restart.
- A common mistake whose pattern fails to parse is now logged when the entry
  is loaded, where it used to be dropped silently.
- Concurrent spellchecks for one language now run hunspell in parallel: 24
  concurrent Swedish checks with suggestions went from 5.4 s to 2.0 s on four
  cores.
- Large texts with many matches are checked much faster: guards no longer
  scan the whole text before each hit, and the span bookkeeping is no longer
  quadratic. A 57 KB text with 800 guarded hits went from 2 s to 25 ms, and
  one with 8,000 matches from 730 ms to 45 ms.
- A spellcheck stops once the client has gone away or its deadline has
  passed, instead of running hunspell over the rest of the text.
- Dependency upgrades: elephantine to v0.32.0, elephant-api to v0.29.2, howdah
  to v0.5.3, pgx to v5.13.0, Connect to v1.21.1, koonkie v0.2.0 added for the
  entity sync, and the rest of the module graph to its latest versions.
- New metrics for the entity sync: `spell_entity_sync_events_total{type,event,outcome}`,
  `spell_entity_sync_event_timestamp_seconds`,
  `spell_entity_sync_poll_timestamp_seconds`,
  `spell_initial_entity_sync_entities_total{type,outcome}`, koonkie's
  `eventlog_follower_position{follower="entity_sync"}` and the repository
  client's `client_*{client="repository"}`. See
  [entity sync](docs/observability.md#entity-sync).
- New gauges `spell_entities_loaded{language}` and
  `spell_entity_names_too_long{language}` report the entities a replica has
  loaded and their names too long to match. See
  [entities](docs/observability.md#entities).
- The desk's guide has a new [Names](docs/guide/entities.md) page: why a name
  such as Stockholm is marked, why a name is no longer flagged, and what to
  look at when a new name still is.

## [v1.7.0] - 2026-11-03

**Behaviour change (the connection pools are sized explicitly):** the pool
queries run on is now sized by `DB_MAX_CONNS` (`--db-max-conns`), default 8,
where both pools used to take pgx's `max(4, NumCPU())` read from the node's
cpuset, so their size changed with the node a pod landed on. That pool is the
`BOUNCER_CONN_STRING` pool when one is set and the `CONN_STRING` pool
otherwise. With a bouncer the direct pool, which carries only the `LISTEN`
session, is fixed at 2. A `pool_max_conns` in a connection string is
overridden; setting `DB_MAX_CONNS=0` restores pgx's own sizing.

Changes:

- Phone numbers, email addresses and URLs are no longer spellchecked or
  matched by rules, so an event description full of contact details only has
  its real misspellings flagged. Number ranges (`12-15`) and words mixing
  letters and digits (`2o24`) are still checked. See
  [what is never flagged](docs/guide/index.md#what-is-never-flagged).
  (ELELOG-1387)
- Both connection pools are exported as `pgxpool_*` series, labelled
  `pool="main"` and — when `BOUNCER_CONN_STRING` makes it a separate pool —
  `pool="pubsub"`. See
  [connection pools](docs/observability.md#connection-pools).
- A database that can't be reached at startup is now reported as
  `create database pools: create main pool: …` or `… create pubsub pool: …`,
  where it used to be `connect to bouncer database: …` or `connect to pubsub
  database: …`. The
  [startup crashloop table](docs/ops.md#the-service-crashloops-on-startup)
  says which connection string each one points at.
- Dependency upgrades: elephantine to v0.30.2.

## [v1.6.0] - 2026-09-16

**New (the services are served on Connect as well as Twirp):** each of `Check`, `Dictionaries` and `Rules` is now mounted twice — on `/twirp/elephant.spell.<Service>/` as before, and on `/elephant.spell.<Service>/` for Connect and gRPC. Both are served by the same implementation, so behaviour, scopes and error codes are identical; nothing about the Twirp mount changes and no caller has to move. A Go client moves by swapping `spell.New<Service>ProtobufClient` for `spellconnect.New<Service>ServiceClient`, which satisfies the same interface. (ELE-1504)

**Behaviour change (Connect JSON spells field names differently):** a Connect JSON response uses lowerCamelCase (`customOnly`, `caseSensitive`) where a Twirp JSON response uses the spelling from the `.proto` (`custom_only`, `case_sensitive`). Requests are accepted either way and generated clients are unaffected. **A caller that reads JSON by hand with `fetch` or `curl` and changes only the path prefix gets a `200` and `undefined` for every multi-word field.** This is deliberate: the standard encoding is what every Connect runtime assumes, so the service does not install a `UseProtoNames` codec to make Connect look like Twirp.

**Breaking (the web UI needs a cookie keyring):** the session cookie is now
sealed with AES-256-GCM, and the service refuses to start without at least one
currently usable key. Provision `COOKIE_KEY_1` before the deploy, in the form
`<RFC 3339 use-after>_<base64 of 32 random bytes>` — `howdah.GenerateCookieKey`
produces a secret, and `COOKIE_KEY_2`, `COOKIE_KEY_3` and so on hold the keys
of a rollover in progress. Everyone with a session is logged out once on
upgrade, since the unencrypted cookies the old howdah wrote cannot be read.
Every cookie the UI sets now also carries `Secure` unconditionally, so a
deployment served over plain HTTP — local development, in practice — has to set
`INSECURE_COOKIES=true` or the browser will never send the session back. The
README's "Cookie keys" section carries the format and the rollover.

**Behaviour change (an unusable token is answered 401):** a request whose
`Authorization` header cannot be authenticated is now answered `unauthenticated`
(401) where it was `permission_denied` (403). `permission_denied` is left to
mean a caller we did identify and that lacks `spell_write`. Anything keyed on
403 for a bad token — an ingress rule, a dashboard panel, a client's retry
logic — reads 401 after the upgrade. The check also now runs as HTTP middleware
ahead of the handler, so an unauthenticated caller no longer gets a request body
unmarshalled on its behalf.

**Behaviour change (the web UI refuses cross-site writes and framing):** a
`POST`, `PUT`, `PATCH` or `DELETE` to a UI route is answered with a 403 error
page unless the browser says the request came from this application, and every
UI response carries `Content-Security-Policy: frame-ancestors 'none'`. Requests
carrying neither `Sec-Fetch-Site` nor `Origin` are not browser requests and are
let through, so the RPC services and health checks are unaffected. Anything
that embeds the spell UI in an iframe stops working.

**Build (the Go floor is 1.27.1):** the `go` directive moves from 1.26.4 to
1.27.1, and the Docker images move from Debian bookworm to trixie —
`golang:1.27.1-trixie` to build and `debian:trixie-slim` to run, which is
hunspell 1.7.2 in both. A build of this service needs a Go 1.27 toolchain and
`libhunspell-dev` from trixie.

Changes:

- The locale files gain `SessionUnavailable` and `CrossSiteRequestBlocked`,
  the two error messages howdah's new failure modes render. Both have English
  fallbacks, so a missing translation degrades rather than breaks.
- `--insecure-cookies` / `INSECURE_COOKIES` is new, and `--default-language`
  is now documented in the README's configuration table alongside it.
- Dependency upgrades: howdah to v0.5.0, elephantine to v0.29.1, elephant-api
  to v0.25.0, eltest to v0.5.0, mage to v0.13.1, pgx, prometheus, OpenTelemetry
  and the `golang.org/x` suite to their current releases.
- The eventlog prune job moves onto `elephantine/pg/joblock`, which is where
  the job lock now lives. The lock name, the interval and the retention window
  are unchanged, so there is nothing to reconfigure.
- The RPC handlers are written in the `elephantine/rpc` error vocabulary rather than constructing Twirp errors directly, which is what lets one implementation answer both stacks with the right code. The web UI reads those errors as the `*connect.Error` values they are, since it calls the implementations in process.
- The integration suite is parameterised over the two stacks with `TEST_RPC_STACK`, and CI runs it against both, so every existing test is also a Connect test.
- Repository: a `.golangci.yml` matching the rest of the fleet, where the
  linter previously ran on its defaults. Its findings are fixed rather than
  suppressed, bar two gosec false positives, the diagnostics cgo raises in its
  own generated wrappers and attributes back to the calling line, and misspell,
  which must not run on the tests of a spellchecker — its `--fix` rewrites the
  deliberate misspellings they are built from. Test
  files that reach into unexported identifiers are renamed to
  `*_internal_test.go`, which is what keeps them legitimately in the `internal`
  package.
- Repository: this changelog.

## [v1.5.0] - 2026-06-09

**Behaviour change (moderation status reaches Check responses):** a custom
entry's status is now surfaced on `Check` responses, so a client can tell a
correction that comes from a reviewed entry from one that is still pending.
Entries are used for spellchecking regardless of status, as before; what is new
is that a client can see which. (#95)

**Behaviour change (custom entries match case-insensitively):** a lowercase
common mistake is now caught when the word appears capitalised, and the
suggestion takes the matched word's leading capital. A proper noun opts back
into exact-case matching with the new per-entry case-sensitive flag. (#95)

**Behaviour change (dictionary search is free-text):** the dictionary filter
searches the entry text, its description and its common mistakes as a
substring, where it previously matched an entry-text prefix only. The request
field is renamed `prefix` to `query`. (#95)

**Migrations:** run all three before the deploy; none of them takes a lock
worth planning around or needs a maintenance window. (#94, #95)

- `005_eventlog.sql` — creates the eventlog table the fanout sync reads.
- `006_rules.sql` — creates the rule table and migrates the rules that were
  stored on entries into it.
- `007_entry_case_sensitive.sql` — adds the per-entry case-sensitivity flag.

Changes:

- A token rule engine matches patterns over the text rather than exact
  strings, for the errors a trie cannot express: number ranges, gaps between
  words, and context-dependent corrections. Patterns are `{digit}`, `{word}`
  and `{gap(N)}` placeholders with everything else — whitespace included —
  matched literally, compiled to a safe RE2 regex; captures are referenced in
  the replacement as `{1}`, `{2}` and so on. Context guards suppress or
  require a match based on the neighbouring word. The number-range en dash
  rule ships built in. Rules live in their own table keyed by a sequential id,
  are managed by a new `elephant.spell.Rules` service, and sync through the
  eventlog like words do. (#95)
- The web UI gains a per-language moderation queue listing pending words and
  rules together, a `/rules` section, and an entry form with structured
  incorrect→correct rows and a highlighting editor for the `{A|B}` expansion
  syntax with a live count and a full expansion list. (#95)
- Custom dictionary state now syncs through an eventlog with a fanout rather
  than a full reload per notification, so a replica applies the changes it
  missed instead of rebuilding. (#94)
- The web UI is usable on a phone.
- The documentation splits into `dictionaries.md` and `rules.md` behind an
  index, and every markdown file under `docs/` is now served. (#95)

## [v1.2.2] - 2026-05-22

Changes:

- `custom_only` on `Text` and `Suggestions` skips the hunspell pass entirely,
  so a caller can surface writing rules without hunspell's corrections mixed
  in. (#89)
- Dependency upgrades.

## [v1.2.1] - 2026-04-30

**Breaking (TLS configuration):** the certificate and key are read from
`TLS_CERT_PATH` and `TLS_KEY_PATH`, aligning the names with the rest of the
fleet. A deployment setting the old names serves without TLS after the
upgrade. (#85)

## [v1.2.0] - 2026-04-21

**New (a web UI for the custom dictionaries):** the service now serves a
howdah-based UI for browsing and editing custom entries, behind OIDC login with
`spell_write` for writes, in English, Swedish and Norwegian. It needs
`OIDC_PROVIDER`, `CLIENT_ID`, `CLIENT_SECRET` and `CALLBACK_URL`, all of them
required, and `--default-language` picks the language the root page redirects
to. (#80)

**Migrations:** (#80)

- `004_entry_updated.sql` — adds the `updated` and `updated_by` columns that
  record who last changed an entry. Run it before the deploy; it adds nullable
  columns and needs no maintenance window.

Changes:

- The entry status is a select of `pending` and `accepted` rather than free
  text, and the entry list filters and paginates server-side. (#80)
- Go moves to 1.26.2, and the Docker build actions to their current major
  versions. (#81)
- A CSV importer for bulk-loading entries. (#66)
- Worked around a bug in the trie library's delete, which left stale entries
  behind. (#67)

## [v1.1.0] - 2026-02-16

**Breaking (the spellcheck model):** `Check` returns a richer result and
suggestions are a request of their own rather than part of a spellcheck
response. Entries gain correction levels, alternate forms, and `{A|B}`
combinatoric expansion of common mistakes. A client reading the old response
shape has to move. (#51)

**New (TLS):** the service can serve TLS itself, on `TLS_ADDR` with a
certificate and key from the environment. (#55)

**Behaviour change (two database connections):** `LISTEN/NOTIFY` needs a direct
connection, so general queries can now go through PgBouncer on
`BOUNCER_CONN_STRING` while `CONN_STRING` stays direct. A deployment that sets
only `CONN_STRING` is unchanged. The listener also sends itself periodic pings
and reconnects with a full reload if one fails to arrive within the grace
period, which is what catches a connection that TCP keepalive does not.
`PING_INTERVAL` and `PING_GRACE` tune it. An entry update that cannot be
applied is now fatal, so the process restarts rather than serving quietly stale
state. (#65)

**Migrations:** run both before the deploy; neither needs a maintenance
window. (#51, #65)

- `002_forms.sql` — adds the alternate-forms storage the richer entry model
  uses.
- `003_job_lock.sql` — creates the job lock table the ping sender takes its
  advisory lock in.

## [v1.0.1] - 2025-06-18

Changes:

- Dependency upgrades.

## [v1.0.0] - 2025-05-10

The first release. A spellcheck service combining hunspell with a custom
dictionary in PostgreSQL, exposing `elephant.spell.Check` for checking text and
`elephant.spell.Dictionaries` for managing custom entries, with bundled
dictionaries for Swedish, British and American English, Danish, Finnish,
Norwegian Bokmål and Nynorsk.
