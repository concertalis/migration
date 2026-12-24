# Changelog

All notable changes to Migration are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and this project adheres
to [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.1.0] - 2026-12-24

### Added

- Repository skeleton: README, LICENSE (BSD-3-Clause), AGENTS.md, SCAFFOLDING.md.
- Phillarmonic project foundation: Drun tasks, Zensical documentation, linter
  configuration, shared ignore rules and the Linux, macOS and Windows CI matrix.
- ADR 0001: the accepted public contract for SQL files, checksums, the history
  table, locking, confirmation, the command module and descriptors.
- Migration loader: numeric versions, optional down files, all load problems in
  one `*migration.LoadError`, directive validation, SHA-256 checksums normalized
  from CRLF to LF and a non-regressing loader test suite.
- Migration runner on SQLite and PostgreSQL: read-only `Status` and `Plan`,
  stale-plan refusal, savepoint-wrapped normal steps, `no-transaction` running
  rows with `Resolve`, `foreign-keys-off` SQLite foreign-key comparison,
  destructive confirmation, per-backend locking and `StepError`.
- Real-database tests in `internal/sqltest` on both SQLite and PostgreSQL, plus
  the `test:postgres` Drun task and Linux CI PostgreSQL job.
- Optional `github.com/concertalis/migration/command` module: `database` with
  `status`, `plan`, `migrate`, `rollback` and `resolve`, stable JSON results,
  `--dry-run`, destructive `--authorize`, and a `Waiter` for cancelled handlers.
- Runnable examples for `Load`, `Plan`, `Apply`, the command waiter and
  descriptor export.
- `github.com/concertalis/migration/descriptor`: file-only `migration` nodes
  with source spans, schema version, checksum evidence and byte-stable golden
  JSON.
- README, this changelog and the guide covering backups before destructive steps
  and expand-and-contract changes.
- Loader checks: a misplaced, misspelled or unknown directive, a nested or
  unterminated block comment and a transaction command in a `no-transaction`
  script are load errors. Destructive keywords match whole words, and a leading
  byte order mark is removed.
- Failure reports: a step error says whether the step was undone or may be
  partly saved, reports a cancellation and its cause once, and `ErrUnfinished`
  warns that the step may still be running in another process.
- Session safety: PostgreSQL role, session authorization and settings are reset
  between steps, and SQLite `foreign_keys` is restored or the connection is
  dropped.
