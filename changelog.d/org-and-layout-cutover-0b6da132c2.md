### Changed
- Cut over the Go module path, repository URLs, and container image references from `github.com/MichaelKinsy/PiG` to `github.com/Pi-in-Go/PiG`, and moved internal `handoffs/`, `plans/`, and `research/` directories under `docs/internal/`.

### Added
- `pig doctor [--fix] [DIR...]` to detect and migrate local Go extensions from `github.com/MichaelKinsy/PiG/extensions/sdk` to `github.com/Pi-in-Go/PiG/extensions/sdk`.
