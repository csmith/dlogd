# Changelog

## Unreleased

- Logs now return the newest lines within the requested time window, rather than
  applying the window to the newest lines overall
- The logs page and an `X-Logs-Truncated` header now say when lines were left out
- Add a `dlogd_follow_disconnected_since_seconds` metric
- Limit log responses to 16 MiB, unless following or using `tail=all`

## v1.0.1 - 2026-12-11

- Update to Go 1.27.5 (GO-2026-7051, CVE-2026-97044)
- Dependency updates

## v1.0.0 - 2026-11-29

_Initial release_