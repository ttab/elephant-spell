# Spell

The spellcheck service: hunspell's language dictionaries plus an editor-managed layer of corrections, phrases and pattern rules, and the repository's people, places and organisations mirrored as entities, served over RPC and edited through an admin UI.

This glossary binds prose — documents, issue titles, test names, commit messages. It does not bind shipped identifiers; where a table or RPC name disagrees with the term chosen here, that is recorded under [Known exceptions](#known-exceptions) rather than treated as a rename candidate.

## Upstream vocabulary

**elephant-repository is this service's one upstream**, and only through the entity sync. The sync follows the repository eventlog and reads entity documents with the service account, so [`elephant-repository`'s vocabulary](https://github.com/ttab/elephant-repository/blob/main/CONTEXT.md) applies to what it reads: document, version, status (the sync acts on `usable` alone), `delete_document` and the repository eventlog itself. Everything else here is this service's own: entries, rules, the local eventlog and the spellcheck terms below do not come from the repository, and the request path never calls it.

`howdah` owns the session and cookie-keyring vocabulary this service's configuration is written in; read [its README](https://github.com/ttab/howdah) when those words matter. `elephantine`, `eltest`, `mage` and `clitools` are framework and tooling dependencies and own no domain vocabulary.

**hunspell** owns affix file, dictionary file, stem and suggestion. This service uses those words in hunspell's sense and does not redefine them.

## Language

**Entry**:
One item in the custom dictionary: a word or phrase, its correction level, its common mistakes, its alternate forms and its guards. Keyed by `(language, entry)`.
_Avoid_: word, term, dictionary item

**Custom dictionary**:
Everything this service knows that hunspell does not: the editor-managed entries and rules, and the entities mirrored from the repository. It is the line `custom_only` draws, against the hunspell dictionaries that ship in the binary, which is why a custom-only check still reports entities. Say "the editor-managed dictionary" for the entries and rules alone, and always qualify which dictionary is meant when hunspell's is in play too.
_Avoid_: user dictionary, local dictionary

**Common mistake**:
A misspelling recorded on an entry so that it is flagged and corrected to the entry's text. Written with `{A|B}` expansion, which generates every combination; an entry's common mistakes may expand to at most `MAX_EXPANSIONS` strings together (`DefaultMaxExpansions`, 200).
_Avoid_: typo, misspelling (as a noun for the stored thing), error string

**Form**:
An alternate inflection of an entry that is also accepted.
_Avoid_: variant, inflection (in prose; the code says `Forms`)

**Guard**:
A context condition on an entry or rule — `before`, `after`, `not_before`, `not_after` — evaluated against the neighbouring word after the match has been located. A guard suppresses or requires a match; it never creates one.
_Avoid_: condition, context rule, filter

**Rule**:
A pattern rule: a pattern with `{digit}`, `{word}` and `{gap(N)}` placeholders, a replacement template, and optional guards. Keyed by a generated sequential id. Distinct from an entry, in its own table and its own RPC service.
_Avoid_: pattern entry, regex rule, token rule

**Pattern**:
The matching half of a rule. Compiles to an RE2 regex in which everything but a placeholder — whitespace included — is literal.
_Avoid_: expression, matcher

**Expansion**:
One of the strings a `{A|B}` common mistake generates. "Three expansions" means three generated strings, not three braces.
_Avoid_: permutation, combination, variant

**Correction level**:
Whether a match is reported as an error or as a suggestion, or, for an entity recognition, as `LEVEL_ENTITY`, which is not a correction at all but correct text that carries a choice. An entry or rule has only the first two; the API spells it `CorrectionLevel`, and the UI and the templates spell the values `error` and `suggestion`.
_Avoid_: severity, priority

**Status**:
An entry's or rule's moderation state — `pending` until the quality desk accepts it, `accepted` after, and nothing else: the column is the `entry_status` enum and a write with any other value is refused. **An entry is used for spellchecking regardless of status**; the status is surfaced on the correction so a client can flag one that came from an unreviewed entry.
_Avoid_: state, review state, approval

**Moderation**:
The quality desk's review of pending entries and rules, done in the admin UI's moderation queue. Accepting keeps an item; rejecting deletes it.
_Avoid_: approval workflow, review queue (for the activity; the queue is the UI)

**Local eventlog**:
This service's internal change feed: a Postgres table carrying `(language, entry, deleted, kind)` so each replica can bring its in-memory tries and entity index in line. Always qualified, because the repository eventlog is in play too — see [False friends](#false-friends).
_Avoid_: the eventlog (unqualified), change log, feed, journal

**Repository eventlog**:
elephant-repository's log of document events, which the entity sync follows. The durable source of truth for documents; nothing in this service writes to it.
_Avoid_: the eventlog (unqualified), platform eventlog

**Cursor**:
The highest local eventlog id a replica has applied. Held in memory only; never persisted, because a restart reloads full state instead. The initial sync's `after` is the repository listing's cursor, which is opaque and persisted, and is always called the listing cursor.
_Avoid_: offset, position, watermark

**Position**:
The id of the last repository eventlog event the entity sync has applied, stored in `sync_state` under `entity-eventlog` and committed with the rows it produced. Unlike a cursor it is persisted and shared: one replica follows, and whichever holds the lock next resumes from it.
_Avoid_: cursor, offset

**Drain**:
Reading and applying every event past the cursor until the log is exhausted. A drain is one operation however many batches it takes.
_Avoid_: poll, sync, catch-up (as a noun)

**Preload**:
The startup pass that loads every current entry, rule and usable entity from the database as the baseline the local eventlog is then replayed onto.
_Avoid_: bootstrap, initial load, warm-up

**Entity**:
A `core/person`, `core/place` or `core/organisation` document in the repository, reduced to what spellchecking needs: its uuid, its type, its language, its title, its names and a description. Stored in the `entity` table and mirrored from the repository, never edited here, so it is never an entry. Only a usable entity is loaded; an entity whose language has no dictionary is loaded too. The entity sync writes the rows.
_Avoid_: known entity, tag, concept

**Entity sync**:
The single-leader background job that mirrors the repository's entities into the `entity` table: the initial sync once, then the follower of the repository eventlog, which acts on `usable` status events and `delete_document` for the three entity types and fetches exactly the published version. Its changes reach every replica through the local eventlog. Distinct from a drain, which applies the local eventlog to a replica's memory.
_Avoid_: import, replication, entity drain

**Initial sync**:
The entity sync's one-off pass over the repository's document listing, which loads every usable entity before the follower starts and ends with one reload event per language. Its progress, the listing's own opaque cursor, is stored in `sync_state` under `entity-initial-sync`; it runs again only when an operator deletes that row. Distinct from a preload, which reads this service's own tables, and from an entity reload, which never reads the repository.
_Avoid_: bootstrap, backfill, resync

**Entity reload**:
Every replica rebuilding one language of its entity index from the `entity` table, on a `kind='entity'` local eventlog event whose entry is `*`. The initial sync ends with one per language, and the admin UI's Entity sync page sends them on demand with its **Reload** buttons. It reads nothing from the repository.
_Avoid_: resync (nothing is synced from the repository), refresh

**Entity name**:
One string an entity is known by: its title, or the title of one of its `core/alias` blocks. Matched with its exact casing only, so "Sten" is a name and "sten" is not. A name may belong to more than one entity, and a name with more words than a phrase is stored but never matched as a unit.
_Avoid_: alias (which is the block type), label

**Entity index**:
The one `*EntityIndex` a process holds, mapping every loaded entity name to the entities known by it, for all languages at once. Not per spellchecker; see [ADR-0004](docs/adr/0004-one-shared-entity-index.md).
_Avoid_: entity trie, entity cache

**Entity recognition**:
An entity name found in a checked text, reported at `LEVEL_ENTITY` whether or not the text would otherwise have been flagged, with the entity candidates as its suggestions. It claims its span from hunspell and from shorter corrections like a valid phrase.
_Avoid_: entity match (for the reported thing), entity error

**Entity candidate**:
One entity offered on an entity recognition, as a suggestion carrying its title, description, uuid and type: the entities in the check's language if any are known by the name, otherwise those in every language, at most ten.
_Avoid_: entity suggestion, match

**Spellchecker**:
The per-language `*Spellcheck`: one hunspell checker, with its pool of handles, four tries, and the compiled rules. One per supported language, per replica.
_Avoid_: checker (which is the hunspell binding), engine

**Phrase**:
A sequence of up to five words (`MaxPhraseWords`) matched as a unit by the sliding window. Numbers, and tokens mixing letters and digits such as "G7", count as words, so "Formel 1" and "covid-19" are two-word phrases. Every entry is a phrase as far as the tries are concerned, whether or not it contains a space, and an entry text, common mistake or form with more words than the window holds is refused on write.
_Avoid_: n-gram, token sequence

**Accepted phrase**:
A word or phrase a caller lists in `TextRequest.accepted` because the user has already accepted it in the client. It is not reported, hides shorter overlapping corrections and is kept from hunspell, for that one request only; it is matched case-insensitively, never stored, and ignored when it has more words than a phrase. Not to be confused with the `accepted` moderation status of an entry or rule.
_Avoid_: ignore list, allow list, whitelist

**Stack**:
Which RPC protocol a caller is speaking — Twirp or Connect. Both are served from the same implementation on different paths. Say "the Connect stack", not "the Connect API": the API is the same one.
_Avoid_: protocol, transport, mount (for the protocol; a mount is the registration)

## False friends

**Two eventlogs are in play, and they are not alike.** The repository eventlog is the durable source of truth the entity sync follows, from a position it persists. The local eventlog is a transport: it is pruned to one hour, nothing is ever recovered from it, and a restarting replica ignores it entirely and reloads from the `entry`, `rule` and `entity` tables. Say "repository eventlog" or "local eventlog"; a document that says "the eventlog" without saying whose has to be fixed.

**`status` is moderation state, not workflow status.** The platform's status is a named pointer to a document version. Here it is whether the quality desk has looked at an entry yet. The one place the platform's sense appears is the entity sync, which acts on an entity's `usable` status; say "usable status" there.

**`accepted` names two unrelated things.** An `accepted` entry or rule has passed moderation and is stored; an accepted phrase is a string a client sends with one `Text` request so that it is not reported, and nothing about it is stored. Say "accepted phrase" for the second.

**`CLIENT_ID` is the service account, not the web UI's login.** Until v1.8.0 it held the UI's browser client; it now holds the client the service uses for its own reads, and the browser client is `UI_CLIENT_ID`. Say "service account" and "UI client", never just "the client".

**`scope` is an OAuth2 scope in the ordinary sense** — `spell_write` — and carries none of the platform's document-permission machinery.

## Known exceptions

Shipped identifiers that disagree with the terms above, recorded rather than renamed:

| Identifier | Term | Why it stays |
|---|---|---|
| `eventlog` table and channel | Local eventlog | Renaming the channel would need every replica restarted in lockstep to avoid a window where publishers and subscribers disagree. |
| `entry` column on `eventlog` | Holds the *entry text* for word events, the **rule id as text** for rule events, and the **entity uuid**, or `*` to reload a language, for entity events | A consequence of one log serving several kinds of item; see [ADR-0002](docs/adr/0002-rules-keyed-by-id.md). |
| `ListEntriesRequest.query` | Was `prefix` until v1.5.0, when the search stopped being prefix-only | Already renamed once; the current name is correct. |
| `CustomEntry.case_sensitive` | Entry, case sensitivity | Field on the shipped protobuf message. |
