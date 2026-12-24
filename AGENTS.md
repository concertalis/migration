# AGENTS.md — Migration

Versioned database migrations with checksums, locking, dry-run planning and explicit destructive confirmation.

## Where things are

- Design authority: the ADRs in `docs/adr/`. The first is `docs/adr/0001-public-contract.md`.
- Plan: Omniclank project `concertalis-migration`, plan `migration-v1`.
- Foundation: `.drun/spec.drun` is the task list, `docs/` is the Zensical site and `docs/adr/` holds the ADRs. `SCAFFOLDING.md` records how the skeleton was made.

## Rules

- Allowed direct ecosystem dependencies: `persistence`. Optional adapters (none) live in separate modules. The root module imports only the standard library and `persistence`.
- Never import `github.com/concertalis/concertalis` (the distribution).
- Explicit constructor injection, no global service locator, no hidden I/O, standard library first.
- Runtime reflection only where justified and documented; prefer static analysis and generated code.
- Never present runtime behavior as statically proven.
- Go 1.27 minimum. Verify every API against the installed toolchain before relying on it.
- Local only: do not create a GitHub repository, add a remote or push. Never push, tag or publish without the maintainer's explicit approval.
- Public contracts consumed by other repos change only through an ADR in `docs/adr/`.
- Prefer the Backstage tools over native shell commands when they can do the work.

<!-- scaffold-go-project:agents:start -->
# Migration agent guide

Project-specific guidance for coding agents working in this repository. The
managed sections below this block are maintained by Repertoire; edit the guidance
here, not those blocks.

## Verify your work

- Run `xdrun ci` after finishing an implementation to confirm formatting, static
  analysis, linting, tests, build, security, and the docs build all pass.

## Navigate with the knowledge graph

- Prefer `graphify query` to explore the codebase instead of blindly grepping.
  The graph resolves symbols and relationships far faster than a text scan.
- After finishing an implementation, run `graphify update .` so the knowledge
  graph stays current for the next change.

## Architecture

- Prefer small, maintainable files over monolithic walls of code; large files are
  painful to evolve when fixing features later.
- Separate concerns by domain. Keep each package and file focused on one
  responsibility so `migration` stays easy to navigate and extend.
<!-- scaffold-go-project:agents:end -->

<!-- repertoire:drun:agents:drun-guidance:start -->
## drun

Load and follow the installed `drun` skill whenever drun, xdrun, or any `.drun`
path appears — `.drun/spec.drun`, `.drun/scripts/...`, an `xdrun` command, a
task in a drun spec — and whenever the request is phrased as adding, changing,
or running a repository task, whatever the task itself does. Load it before
editing automation or suggesting commands, not after. It covers how to add and
change tasks and how a task's step should run.

Drun is the language (files end in `.drun`); `xdrun` is the CLI that runs it.
Run tasks with `xdrun <task>`, never `drun <task>`.
<!-- repertoire:drun:agents:drun-guidance:end -->
<!-- repertoire:graphify:agents:agents-guidance:start -->
## graphify

This repository uses Graphify. For codebase questions, load and follow the installed `graphify` skill when `graphify-out/graph.json` exists. When the user invokes `/graphify`, load that skill first.
<!-- repertoire:graphify:agents:agents-guidance:end -->
