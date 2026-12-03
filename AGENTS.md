# Agent notes

Read CONTRIBUTING.md for project conventions, tooling and commit message
style.

Run `make fmt` before committing to ensure consistent formatting.
Run `make quickcheck` before committing to check for common issues.

## Unslop commit messages

Before committing, reread the message and fix these:

- Puffery and AI words. "enhance", "robust", "seamless", "leverage",
  "crucial", "comprehensive", "streamline", "ensure", "delve". Say what
  happened: "add", "fix", "remove", "use".
- Selling the change. "greatly improves", "significantly faster". Give the
  number or drop the adverb.
- Restating the diff. "Update rename.go and conflict.go" or a list of every
  touched function. Say why instead.
- Filler. "This commit", "In order to", "It is worth noting that". Start
  with the point.
- Padding the list. Don't force three bullets when there is one reason.
  Don't add "Also improved readability" for changes nobody asked about.
- Punctuation tells. No em dashes, no bold, no emoji, straight quotes only.
  Avoid colons mid-sentence, the one after the package prefix is the
  exception.
- Passive voice. "the import is removed" becomes "pruning removes the
  import".
- Hedging. "should probably help with" becomes what it does, or say plainly
  that it is untested.

Last check: if the sentence would fit unchanged in another project's log,
it says nothing about this one. Rewrite or cut it.

## Workflow

Commit each change as soon as it is implemented, builds and passes
`make quickcheck`, one commit per logical change.
