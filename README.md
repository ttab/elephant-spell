# Elephant spell

Spellcheck service combining [hunspell](https://hunspell.github.io/) with an editor-managed layer stored in PostgreSQL.

The editor-managed layer has two kinds of item. **Entries** are words and phrases with their common mistakes, alternate forms and context guards; **rules** are patterns with placeholders, for the errors a word list cannot express — number ranges, spacing, context-dependent corrections. Both are moderated by the quality desk before they are marked reviewed, and both are used for spellchecking either way.

Three services expose it — `Check`, `Dictionaries` and `Rules` — each served on both a [Twirp](https://github.com/twitchtv/twirp) and a [Connect](https://connectrpc.com/) mount, alongside a web UI where the dictionaries, the rules, the moderation queue, a spellcheck scratch pad and the entity sync's status live. Every replica holds the whole editor-managed layer in memory and follows a Postgres eventlog of its own, the local eventlog, to stay current. The persons, places and organisations published in the repository are mirrored into the same layer by an entity sync that follows the repository eventlog, and recognised in checked text.

## Documentation

| Document | What it settles |
|---|---|
| **`README.md`** (this document) | What the repository holds, how to build and run it, what every configuration flag does, and what is missing. |
| [`docs/architecture.md`](docs/architecture.md) | How the service is built: the process model, the write and read paths, the spellchecker, and the RPC surface. |
| [`docs/ops.md`](docs/ops.md) | Dependencies, deployment shape, bootstrap order, and the failure modes with the signal for each. |
| [`docs/observability.md`](docs/observability.md) | Every metric the service exports and what a change in it means. |
| [`CONTEXT.md`](CONTEXT.md) | What the words mean, and which of them mean something else in the platform. |
| [`docs/adr/`](docs/adr/) | Why a decision went the way it did, and what was reversed. |

`docs/guide/` is not part of that set: it is the quality desk's guide to writing entries and rules, embedded into the binary and served in the admin UI at `/docs/`.

Links between these are checked mechanically:

```bash
go run github.com/magefile/mage docs:links
```

## Repository layout

```
cmd/spell/          the service binary
cmd/spell-client/   the operator CLI
internal/           the application: RPC handlers, spellchecker, local eventlog consumer, entity sync, web UI
hunspell/           the cgo binding
dictionaries/       the embedded hunspell dictionaries, one .aff/.dic pair per language
postgres/           sqlc-generated queries; entry.go is hand-written
schema/             tern migrations
templates/          the web UI's html/template files
locales/            UI translations: en, sv, nb
assets/             the UI's static files
docs/               this documentation set, plus guide/ which is served to editors
magefiles/          the mage targets
```

## Building and running

### Prerequisites

- Go 1.27.1+
- `libhunspell-dev` (CGo dependency)
- PostgreSQL

### Build

```bash
go build ./...
```

### Database setup

```bash
mage sql:db       # create database and role
mage sql:migrate  # run tern migrations
```

### Run

```bash
go run ./cmd/spell run
```

### Test

```bash
go test ./...
```

### Lint

```bash
# CI uses golangci-lint v2.13; the config is .golangci.yml
golangci-lint run --timeout=4m
```

## Configuration

All flags can also be set via environment variables.

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `--addr` | `ADDR` | `:1080` | API server listen address |
| `--profile-addr` | `PROFILE_ADDR` | `:1081` | Debug/profiling server |
| `--tls-addr` | `TLS_ADDR`, `TLS_LISTEN_ADDR` | `:1443` | TLS server listen address |
| `--cert-file` | `TLS_CERT_PATH` | | TLS certificate file |
| `--key-file` | `TLS_KEY_PATH` | | TLS key file |
| `--db` | `CONN_STRING` | `postgres://elephant-spell:pass@localhost/elephant-spell` | Primary database connection (used for LISTEN/NOTIFY) |
| `--db-bouncer` | `BOUNCER_CONN_STRING` | | Optional PgBouncer connection for regular queries |
| `--db-max-conns` | `DB_MAX_CONNS` | `8` | Size of the pool queries run on: the bouncer pool when `BOUNCER_CONN_STRING` is set, otherwise the direct pool. With a bouncer the direct pool is fixed at 2. Zero or less leaves it to pgx |
| `--hunspell-handles` | `HUNSPELL_HANDLES` | `4` | Most hunspell handles per language, so how many checks run hunspell for one language at once. Each language loads one at startup and another whenever a check finds every handle busy; an extra handle costs 4–41 MiB depending on the language |
| `--max-expansions` | `MAX_EXPANSIONS` | `200` | Most strings an entry's common mistakes may expand to, all of its `{A\|B}` patterns together. Larger entries are refused on write and skipped on load |
| `--log-level` | `LOG_LEVEL` | `debug` | Log level |
| `--cors-host` | `CORS_HOSTS` | | CORS hosts (supports wildcards) |
| `--ping-interval` | `PING_INTERVAL` | `5m` | How often the subscriber sends itself a ping notification on the `LISTEN` connection |
| `--ping-grace` | `PING_GRACE` | `7m` | How long the subscriber waits for a ping before reconnecting the listener |
| `--oidc-config` | `OIDC_CONFIG` | | OIDC discovery URL the RPC tokens are validated against |
| `--jwt-audience` | `JWT_AUDIENCE` | | `aud` the RPC tokens must carry |
| `--jwt-scope-prefix` | `JWT_SCOPE_PREFIX` | | Prefix stripped from the start of each scope |
| `--client-id` | `CLIENT_ID` | | The **service account**, for reading the repository |
| `--client-secret` | `CLIENT_SECRET` | | The service account's secret |
| `--repository-endpoint` | `REPOSITORY_ENDPOINT` | | The repository the entity sync reads from. The entity sync is off when unset |
| `--no-entity-sync` | `NO_ENTITY_SYNC` | `false` | Leaves the entity sync off; everything else serves |

`--client-id` and `--client-secret` come from elephantine and are the service
account: the client the service uses for its own background reads of the
repository. They are required when the entity sync is on, that is when
`REPOSITORY_ENDPOINT` is set and `NO_ENTITY_SYNC` is not, and the account's
token is then requested with the scopes `eventlog_read` and `doc_read` only.
The account must also be in the `redaktionen` unit, or every entity read is
refused. The sync runs on one replica at a time, under the `entity-sync` job
lock; a replica starts and serves whether or not the repository is reachable.
See [the entity sync](docs/architecture.md#the-entity-sync).

### Web UI configuration

The web UI logs in with a browser client of its own, separate from the service
account. `--ui-oidc-provider` is the master switch: unset, the UI is not
served, none of the rest of this table applies, and no cookie key is needed.

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `--ui-oidc-provider` | `UI_OIDC_PROVIDER` | | OIDC provider URL. Enables the UI |
| `--ui-oidc-issuer` | `UI_OIDC_ISSUER` | | Set it to skip the issuer check, for a provider whose issuer differs from its discovery URL |
| `--ui-client-id` | `UI_CLIENT_ID` | | The UI's browser login client, required with the UI on |
| `--ui-client-secret` | `UI_CLIENT_SECRET` | | Its secret, required with the UI on |
| `--ui-callback-url` | `UI_CALLBACK_URL` | `http://localhost:1080/auth/callback` | Redirect URI registered for the UI client; must match the port in `--addr` |
| `--default-language` | `DEFAULT_LANGUAGE` | `sv-se` | Language to redirect to from the root page |
| `--insecure-cookies` | `INSECURE_COOKIES` | `false` | Drop `Secure` from the session cookies, for serving the UI over plain HTTP locally |
| | `COOKIE_KEY_1`, `COOKIE_KEY_2`, ... | | Cookie keyring, required with the UI on. See [Cookie keys](#cookie-keys) |

The UI's variables were `OIDC_PROVIDER`, `OIDC_ISSUER`, `CLIENT_ID`,
`CLIENT_SECRET` and `CALLBACK_URL` before v1.8.0. The service logs a warning
when the first three are still set, since nothing reads them;
`CLIENT_ID` and `CLIENT_SECRET` are still read, as the service account.

### Cookie keys

The web UI's session cookie is sealed with AES-256-GCM, and with the UI on the
service will not start without at least one currently usable key. Each key is its own
environment variable — `COOKIE_KEY_1`, `COOKIE_KEY_2` and so on — holding an
RFC 3339 timestamp and the standard base64 of 32 random bytes, separated by an
underscore:

```
COOKIE_KEY_1=2026-08-01T00:00:00Z_TWFuIGlzIGRpc3Rpbmd1aXNoZWQsIG5vdCBvbmx5IGJ5IA==
```

The key sealed with is the one whose timestamp is the latest of those that have
passed; every configured key still opens, which is what makes a rollover a
matter of adding the next variable ahead of its use-after date and removing the
old one once no session can be sealed under it. `howdah.GenerateCookieKey`
produces a secret, and howdah's README carries the rotation runbook.

## RPC services

### `elephant.spell.Check` -- spellcheck text

**`Text`** checks text for spelling errors and custom dictionary matches:

``` json
POST twirp/elephant.spell.Check/Text

{
  "language": "sv-se",
  "text": [
    "Nu går vi till kriminalvårdsanstalten.",
    "En riktig relikt!",
    "Hette han Mohammar Gadaffi?",
    "Ska man ressa till Vitryssland?"
  ]
}
```

Response (using both the built-in Swedish dictionary and custom entries, with
no entities mirrored; see below for those):

``` json
{
  "misspelled": [
    {
      "entries": [
        {
          "text": "kriminalvårdsanstalten",
          "level": "LEVEL_ERROR"
        }
      ]
    },
    {
      "entries": [
        {
          "text": "relikt",
          "level": "LEVEL_SUGGESTION"
        }
      ]
    },
    {
      "entries": [
        {
          "text": "Mohammar Gadaffi",
          "level": "LEVEL_ERROR"
        }
      ]
    },
    {
      "entries": [
        {
          "text": "Vitryssland",
          "level": "LEVEL_ERROR"
        },
        {
          "text": "ressa",
          "level": "LEVEL_ERROR"
        }
      ]
    }
  ]
}
```

**Entities are reported too.** A name of a person, place or organisation
known in the repository, found with its exact casing, comes back at
`LEVEL_ENTITY` with one suggestion per candidate entity, whether or not the
text would otherwise have been flagged:

``` json
POST twirp/elephant.spell.Check/Text

{
  "language": "sv-se",
  "text": ["Anna Andersson besökte Stockholm."]
}
```

``` json
{
  "misspelled": [
    {
      "entries": [
        {
          "text": "Anna Andersson",
          "level": "LEVEL_ENTITY",
          "spans": [{ "start": "0", "end": "14" }],
          "suggestions": [
            {
              "text": "Anna Andersson",
              "description": "längdskidåkare",
              "uuid": "1e0e7b0a-6a3f-4c55-9d43-2a51f2d4c1a0",
              "type": "core/person"
            },
            {
              "text": "Anna Andersson",
              "description": "regionråd (S), Region Skåne",
              "uuid": "7c9a3f61-0b2d-4e8e-a1d4-5f6b7c8d9e01",
              "type": "core/person"
            }
          ]
        },
        {
          "text": "Stockholm",
          "level": "LEVEL_ENTITY",
          "spans": [{ "start": "23", "end": "32" }],
          "suggestions": [
            {
              "text": "Stockholm",
              "description": "Sveriges huvudstad",
              "uuid": "3f2b8c1d-9e7a-4b6c-8d5e-0a1b2c3d4e5f",
              "type": "core/place"
            }
          ]
        }
      ]
    }
  ]
}
```

**A `LEVEL_ENTITY` entry is not an error**: it is correct text with a choice
attached, the "is this?" for tagging the article, and a client should not
render it as a red underline. The candidates are the entities in the request's
language when there are any, otherwise those in every language, ordered by
title and then uuid, at most ten; the suggestion text is the entity's title.
They come with the entry whether or not `suggestions` is set. Matching is
case-sensitive, so "sten" is not the person "Sten", and `custom_only` does not
suppress entities. An entity on the same text as a correction is merged into
it, at `LEVEL_ERROR` if the correction is an error and otherwise at
`LEVEL_ENTITY`. See
[entity recognition](docs/architecture.md#entity-recognition).

`accepted` lists words and phrases the user has already accepted in the
client, as entities or otherwise. None of them is reported, in any of the
request's texts, and each one also hides shorter corrections that overlap it
and keeps its words from hunspell:

``` json
POST twirp/elephant.spell.Check/Text

{
  "language": "sv-se",
  "text": ["Vi träffade Zlorp Blargson i Mexico City."],
  "accepted": ["zlorp blargson", "Mexico City"]
}
```

The list is matched case-insensitively against whole words, applies to every
text in the request, and is not stored: a word the desk wants remembered is a
custom dictionary entry. A request may list at most 1000 phrases of at most
512 bytes each; more is refused with `invalid_argument` on `accepted`. **A
phrase of more than five words is ignored**, since the phrase window cannot
match it as a unit, and its words are checked as usual; it is counted in
`spell_accepted_ignored_total`. It is ignored rather than refused because a
client cannot count words the way the segmenter does, and one long acceptance
would otherwise fail every check of the document.

`Suggestions` takes no `accepted` list. **A client must not ask for
suggestions on a span it has accepted**: spell cannot know that it was, and
will answer.

**`Suggestions`** returns replacement suggestions for a misspelled word:

``` json
POST twirp/elephant.spell.Check/Suggestions

{
  "text": "ressa",
  "language": "sv-se"
}
```

``` json
{
  "suggestions": [
    { "text": "resas" },
    { "text": "resa" },
    { "text": "dressa" },
    { "text": "pressa" }
  ]
}
```

Custom dictionary entries provide targeted suggestions with descriptions:

``` json
POST twirp/elephant.spell.Check/Suggestions

{
  "text": "kriminalvårdsanstalten",
  "language": "sv-se"
}
```

``` json
{
  "suggestions": [
    {
      "text": "fängelset",
      "description": "Skriv fängelse och inte kriminalvårdsanstalt."
    }
  ]
}
```

### `elephant.spell.Dictionaries` -- manage custom entries

**`SetEntry`** adds or updates a custom dictionary entry:

``` json
POST twirp/elephant.spell.Dictionaries/SetEntry

{
  "entry": {
    "language": "sv-se",
    "text": "Belarus",
    "status": "accepted",
    "description": "Vitryssland var det gamla namnet på Belarus",
    "common_mistakes": ["Vitryssland"]
  }
}
```

The custom dictionary can add previously unknown words and encourage the replacement of words that don't follow your language guidelines. Entries support:

- **`common_mistakes`**: words/phrases that should be flagged and replaced with this entry's text.
- **`forms`**: maps specific inflected mistakes to specific replacements (e.g. `"kriminalvårdsanstalten": "fängelset"`).
- **`level`**: `LEVEL_ERROR` (default) for corrections, `LEVEL_SUGGESTION` for softer recommendations. `LEVEL_ENTITY` is reserved for entity recognitions.
- **Pattern expansion**: `{A|B} {1|2}` in common mistakes expands to all combinations, useful for names with many variant spellings.

Example entries showing these features:

``` json
{
  "entries": [
    {
      "language": "sv-se",
      "text": "fängelse",
      "status": "accepted",
      "description": "Skriv fängelse och inte kriminalvårdsanstalt.",
      "common_mistakes": ["kriminalvårdsanstalt"],
      "level": "LEVEL_ERROR",
      "forms": {
        "kriminalvårdsanstalten": "fängelset",
        "kriminalvårdsanstalter": "fängelser"
      }
    },
    {
      "language": "sv-se",
      "text": "Muammar Gaddafi",
      "status": "accepted",
      "common_mistakes": [
        "{Mohammar|Mohammer|Muammar|Muhammar|Muhammer} {Gadaffi|Ghadaffi|Ghadafi|Kadhaffi|Kadhafi|Khadaffi}"
      ],
      "level": "LEVEL_ERROR"
    },
    {
      "language": "sv-se",
      "text": "relik",
      "status": "accepted",
      "description": "Relik har religiös betydelse. En kroppsdel eller ett föremål som vördas. Relikt är mer allmänt en kvarleva.",
      "common_mistakes": ["relikt"],
      "level": "LEVEL_SUGGESTION"
    }
  ]
}
```

## spell-client CLI

A command-line tool for managing custom dictionaries. Requires the `spell-client` environment to be configured with a `spell` endpoint and OIDC credentials (via `clitools`).

```bash
go build ./cmd/spell-client
```

### download

Download all entries for a language as newline-delimited JSON (one JSON object per line):

```bash
spell-client download --language sv-se > dict.ndjson
```

Each line is a protobuf-JSON serialised `CustomEntry`. Output goes to stdout so it can be piped or redirected.

### upload

Upload entries from a newline-delimited JSON file:

```bash
spell-client upload --file dict.ndjson
```

The language and all other fields are taken from each JSON object, so a single file can contain entries for multiple languages. Unknown fields are silently ignored, making it forward-compatible with newer entry schemas.

### upload-csv

Upload entries from a CSV file (columns: correct, mistakes, comment):

```bash
spell-client upload-csv --file entries.csv --language sv-se
```

### Global flags

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `--env` | `ENV` | `stage` | Environment (local/stage/prod) |

## Web UI

The service includes a web UI for managing custom dictionary entries, available at the API server address (default `:1080`). It is served only when `UI_OIDC_PROVIDER` is set (see [Web UI configuration](#web-ui-configuration)), and requires OIDC authentication and the `spell_write` scope for making changes.

The **Entity sync** page at `/entities/` shows how far the mirroring of entities from the repository has got, and has a button that makes every replica reload its entities from the `entity` table. Both need `spell_write`. Entities themselves are managed in eidos2 and cannot be edited here. See [the entity sync page](docs/architecture.md#the-entity-sync-page).

## Supported languages

The following hunspell dictionaries are bundled:

- British English (`en-gb`)
- Danish (`da`)
- Finnish (`fi`)
- Norwegian Bokmal (`nb`)
- Norwegian Nynorsk (`nn`)
- Swedish (`sv`)
- US English (`en-us`)

## Docker

The included `Dockerfile` builds a minimal Debian image with the hunspell runtime library. Exposed ports: `1080` (API), `1081` (profiling), `1443` (TLS).

```bash
docker build -t elephant-spell .
docker run -e CONN_STRING=postgres://... -e OIDC_CONFIG=... elephant-spell
```

## Pending work

**Few metrics of its own.** Beyond the pool statistics `main` wires up, the service's own collectors are the hunspell handle pools, the ignored accepted phrases, the entity index and the entity sync: everything else on `/metrics` comes from elephantine, the job lock, the FanOut recovery tracker and the Go runtime. Nothing counts spellchecks, nothing reports how many entries or rules a replica has loaded, and — the one that bites — **local eventlog lag is not exported**, so "is this replica serving the current dictionary?" cannot be answered from monitoring. [`docs/observability.md`](docs/observability.md#what-is-missing) has the full list and what stands in for it meanwhile.

**The Twirp mount is still carrying the traffic.** Both stacks are served, but nothing has moved onto Connect yet. `rpc_protocol_responses_total{protocol="twirp"}` going to zero for a method is what says its Twirp mount can be removed, and the `client_id` label names the callers that have to move first.

**Connect and Twirp spell JSON field names differently.** A Connect JSON response uses lowerCamelCase (`customOnly`) where Twirp uses the `.proto` spelling (`custom_only`). Generated clients are unaffected and requests are accepted either way; a caller that reads JSON by hand and changes only the path prefix gets a 200 and `undefined` for every multi-word field.

**No incident history.** The failure modes in [`docs/ops.md`](docs/ops.md#failure-modes) are read off the code rather than taken from a real incident, so they carry no measured numbers. The first one should be written in with them.
