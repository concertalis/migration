# Scaffolding Migration

This repository was created as a minimal skeleton: README, LICENSE, AGENTS.md,
CHANGELOG.md, SECURITY.md, .gitignore, go.mod. The full project foundation is applied by
the first task of plan `migration-v1` (wave `foundation`, task `scaffold`).

## The Phillarmonic Go foundation

The scaffold composes Repertoire, common-stubs, Zensical, Zensical Shiki, Drun,
CI workflows and Graphify, and keeps the existing README, CHANGELOG, .gitignore
and go.mod. The foundation files were adapted from the sibling `persistence`
repository in this checkout.

## Adaptations for Concertalis

1. Migration ships as a library, not a CLI: there is no `cmd/` directory and no `install` or `package` drun task.
2. `.github/workflows/ci.yml` runs a Linux, macOS and Windows matrix pinned to the latest Go 1.27 patch; the CI job on macOS uses the organization runner choice.
3. The Concertalis rules in `AGENTS.md` stay above the Repertoire-managed Drun and Graphify blocks.
4. The Zensical site covers this component only, and no workflow builds or publishes documentation.
5. `docs/adr/` holds the ADRs. The first ADR is the public contract (`docs/adr/0001-public-contract.md`).
6. The application command helpers live in a separate `command` module, so the root module stays dependency-light.
7. Run `xdrun ci` and `graphify update .`, then commit the scaffold as one change.
8. Nothing is pushed, tagged or published without the maintainer's explicit approval.
