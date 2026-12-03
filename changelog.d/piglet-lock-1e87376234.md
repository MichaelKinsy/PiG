### Added
- `pig piglet lock <name|path> [--cooldown <duration|0>]`: resolves remote `npm:` and `git:` packages and remote `extends.source` parents with a default 24h release-age cooldown, stores verified trees in the content-addressed cache (`~/.pig/cache/piglet-sources`), writes `<stem>.lock.json`, and prints a diff of changed inputs and capabilities.
- `--locked` on `pig piglet validate` and `pig piglet build --format binary`: requires the sibling lock file and re-verifies every cached source tree on lookup, supporting offline builds and failing closed on drift or tampering.
- `extends.source` accepts remote `npm:` and `git:` parent Piglets (a remote parent cannot itself declare `extends`).
