# Spell service guide

The spell service combines the built-in hunspell dictionaries with a custom,
editor-managed layer. That layer has two kinds of item, each managed in its
own section of the admin UI:

- **[Dictionaries](dictionaries.md)** — words and phrases: corrections for
  misspellings and alternative spellings, inflected forms, and case handling.
- **[Rules](rules.md)** — patterns with placeholders that catch errors which
  can't be listed as fixed strings, such as number ranges, gaps between words,
  and context-dependent corrections.

## What is never flagged

Phone numbers (`0720-349665`, `+46 8 692 27 00`, `08/692 27 00`), email
addresses and web addresses (`https://…`, `www.tt.se`, `forms.gle/abc`,
`tt.se`) are left alone: neither hunspell, the dictionaries nor the rules see
them. A number range such as `12-15` or `08-12` is still a number range, so a
rule on `{digit}-{digit}` keeps working there, and a word that mixes letters
and digits, like `2o24`, is still checked.

Words and phrases you accept in the article editor are not flagged again in
that article, whatever their casing, but spell does not remember them. To keep
a word from being flagged anywhere, add it to the [dictionary](dictionaries.md).

## Names of people, places and organisations

Spell knows the people, places and organisations in the repository, which
are managed in eidos2 and only mirrored here: there is nothing to edit about
them in this UI. When one of their names appears in a text, spell points it
out with the entities it could be, so the article can be tagged with the right
one. That is why a well-known name such as Stockholm is marked even though it
is spelled correctly, and why a name hunspell does not know is no longer
flagged as a misspelling. Such a mark is a question, "is this?", not an error.

Spell picks up a name when it is published in eidos2, usually within seconds,
and drops it when it is unpublished or deleted. A change that has been saved
but not published is not seen here, so an edited description shows only once
the entity is published again.

A name is only recognised with the casing it is stored in: "Sten" is the
person, "sten" is not. The flip side is a word at the start of a sentence,
where "Sten är tung" is recognised too, and a name typed in lower case, which
is not.

## Moderation

Both words and rules carry a status, `accepted` or `pending`. Both are active in
the spellchecker regardless of status, but a correction based on a `pending`
item is flagged in the response so clients can mark it as unreviewed. The
**Moderation** queue lists pending words and rules together so the language desk
can work through them and accept or reject each one.
