# Doimus — Product Backlog

> Cross-functional priority list from PM, Marketing, UX/UI, and Technical reviews.
> Lives in the hub repo because it spans the whole fleet; each item names the repo
> it touches.
> Processed top-to-bottom. Ponytail audit applied before every commit.
>
> Only **open** items live here. What has shipped is recorded in each repo's
> `CHANGELOG.md`; what it replaced is in git history.

---

## P0: Critical (Next 1-2 Sprints)

- [ ] **`setConfig` for `doimus-onecta`** — the plugin reads its config at start but
      implements no `setConfig`, so config changes from the app are silently ignored.
      Every other plugin implements it. (`doimus-onecta`)

## P1: High (2-4 Sprints)

- [ ] **App Store launch** — iOS + Android distribution. (the mobile app)
- [ ] **Persist plugin logs** — `/metrics` shipped, but there is no `plugin_logs` table.
      The app's plugin log view is a live WebSocket buffer, so it is empty after a
      reload and the history is gone. (`doimus-core`, the mobile app)

## P2: Medium (1-2 Months)

- [ ] **Docs site** — Docusaurus/Mintlify with getting-started, API reference, tutorials.
      (new repo or the website)
- [ ] **Community launch** — Discord + Reddit presence. (external)

## P3: Backlog

- [ ] HomeKit/Siri support
- [ ] Plugin SDK npm package with TypeScript types — `doimus-skill` and `PLUGIN.md`
      cover authoring today, but there is no published package
- [ ] Geofencing support
- [ ] Matter/Thread support
- [ ] Video content (setup demo, plugin spotlights)
- [ ] Hardware kit / Pi partnerships
- [ ] Blue-green hub deployment — `make deploy` is a plain
      `docker compose pull && up -d` today

---

## Notes

- Run ponytail audit before every commit: `/ponytail-audit`
- Each plugin should implement `setConfig` or config changes are silently ignored —
  `doimus-onecta` is the one that does not
- Config schemas are standardised: **42 plugins, 2–11 fields each** (Hue 4, Tuya 3,
  Zigbee 11). The linter and the standard format shipped in 2026-09-08
- The sandbox gives each plugin its own PID and mount namespace. It does **not** set
  per-process `RLIMIT`s — `syscall.SysProcAttr` has no `Rlimits` field on Linux. The
  fleet is bounded by the container memory limit instead
- The app ships a single dark scheme; the light theme was dropped
- The brand is unified on **Doimus** — the brand book records "Domestic." and "d-home"
  as former names
