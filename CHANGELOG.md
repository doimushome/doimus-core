# Changelog

All notable changes to the Doimus hub are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.0.1] - 2026-10-23

### Changed

- The repository history was squashed into a single commit on 2026-10-21. The `v1.0.0` tag
  now points at that squashed baseline, so it also carries the smoke-script and Tor-removal
  work that had not been released yet.

### Added

- `make smoke` (`scripts/smoke-image.sh`) runs the built hub image the way a board runs it and asserts
  it actually serves: health endpoint, container uid 1000, Node sandbox runtime and `git`, data-dir
  permissions, a real PIN pairing round-trip, and auth enforcement. The `container` CI job now runs it
  against the image before publishing, so an image that builds but cannot start fails the pipeline
  instead of shipping as `latest` to flashed boards.

### Removed

- Remote access over Tor. The `.onion` hidden service, its `tor` sidecar and the
  `/api/v1/remote/*` endpoints are gone, along with the `tor:` config block. Remote access is
  being rebuilt as an operator-run, opt-in tunnel — nothing routes through Doimus
  infrastructure; until it ships, the hub is local-network only.

### Fixed

- A locally developed plugin no longer resolves its dependencies against the host's
  `node_modules`. The dev stack bind-mounts the workspace into the container, and Node
  resolves a plugin's `require` from the real path of the file that asks — so an `npm
  install` or a repo recreate on the host took the running plugin down with it (measured on
  a live hub: the camera plugin crash-looped for three hours with "Cannot find module
  'mqtt'", and the camera channel was down the whole time). A local plugin's directory is
  now owned by the container: the source is symlinked to the host so an edit is still live,
  the dependency tree is installed here, and the sandbox runs plugins with
  `--preserve-symlinks` so the resolution stays inside that directory.

## [1.0.0] - 2026-09-28

First tagged release.

### Added

- Local-first hub: Go backend with SQLite storage, JWT access tokens with single-use rotating
  refresh tokens, and PIN pairing.
- Per-plugin Node sandbox with PID/mount namespaces and resource limits.
- Automation engine: time and device-state triggers, AND/OR groups, device-type and metadata
  targeting, and execution logs.
- Plugin ecosystem support: config schema validation, health checks, two-phase updates and git
  rollback.
- Energy monitoring (daily/monthly kWh with an optional tariff), device timeline and history.
- Push notifications through the hosted relay, with an alert catalog, per-device mutes and
  edge-triggered rules.
- Weather and sun-position services exposed as virtual devices.
- Raspberry Pi and Orange Pi disk images built in CI, alongside the GHCR hub image.
- Catalog-drift CI guard comparing the embedded plugin catalog with the registry.

### Notes

- The version is injected at build time as `MAJOR.MINOR.PATCH+build.<short-sha>`.

[1.0.1]: https://github.com/doimushome/doimus-core/releases/tag/v1.0.1
[1.0.0]: https://github.com/doimushome/doimus-core/releases/tag/v1.0.0
