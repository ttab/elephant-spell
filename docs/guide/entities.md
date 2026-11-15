# Names of people, places and organisations

Spell knows the people, places and organisations in the repository. They are
managed in eidos2 and only mirrored here: there is nothing to edit about them
in this UI, and a wrong title, alias or description is fixed in eidos2. The
**Entity sync** page shows how far the mirroring has got.

When one of their names appears in a text, spell points it out with the
entities it could be, each with its description, so that the article can be
tagged with the right one. Such a mark is a question, "is this?", not an error,
and it is shown with the level `entity` rather than `error` or `suggestion`.

## Why is Stockholm underlined now?

Because Stockholm is a place in eidos2. Every name spell recognises is pointed
out, however well-known and however correctly spelled, so that the writer can
pick the entity it refers to. The mark does not mean anything is wrong with the
text.

A name that belongs to several entities, such as a common personal name, lists
them: the ones in the article's own language when there are any, otherwise
those in other languages, at most ten.

## Why is this name not flagged any more?

A name that hunspell does not know used to be reported as a misspelling. Once
the name belongs to a published entity, spell recognises it instead, so it is
no longer flagged as wrong; it is pointed out as a name. A misspelling of the
name, "Stokholm" for "Stockholm", is not a known name and is still flagged.

The same holds for a word that happens to be the name of an entity in exactly
that casing. If such a word should still be corrected, add it to the
[dictionary](dictionaries.md) as a common mistake at `error` level: an error
from the dictionary or a rule wins over an entity on the same text, and its
suggestions are shown together with the entity's.

## Casing is exact

A name is only recognised in the casing it is stored in: "Sten" is the person,
"sten" is not. A word at the start of a sentence is the flip side: "Sten är
tung" is recognised too. A name typed in lower case is not.

## When a change shows up

Spell picks up a name when it is published in eidos2, usually within seconds,
and drops it when it is unpublished or deleted. A change that has been saved but
not published is not seen here, so an edited description shows only once the
entity is published again.

A name of more than five words is stored, but it is never recognised as a whole
name: spell matches phrases of at most five words, the same limit as dictionary
words. Its words are checked one by one, and the entity is still recognised by
its other, shorter names.

## A new name is still flagged

Open the **Entity sync** page (it needs the `spell_write` scope). It shows:

- **Running on**: the replica doing the mirroring, and when it last said so. A
  few seconds ago means the sync is running.
- **Last event applied**: the newest change in eidos2 that spell has mirrored.
  On a quiet day this can be hours old while everything is current; a name
  published after that time and still missing is worth reporting.
- **Initial sync**: the first, complete pass over eidos2. Until it has
  completed, nothing published in eidos2 reaches spell.
- **Entities per language**: how many entities spell holds, and how many the
  server that showed the page has loaded.

If the page says the sync is off, or the last event or the lock renewal is
long ago, the mirroring has stopped and the people running the service need to
know.

The **Reload** buttons make every server rebuild its names from what spell
already holds. That fixes a server whose *Loaded here* count disagrees with
*Published*, but it reads nothing from eidos2, so it does not bring in a name
that spell has not mirrored. Pressing it does no harm, and it is not a way to
make a missing name appear.
