# Glossary

## Drun task

A named step in `.drun/spec.drun`, run with `xdrun <task>`. The `ci` task is
the gate every change runs before it is committed.

## Strict build

`uv run zensical build --clean --strict`. The strict flag turns a broken link or
a page missing from the navigation into a build failure instead of a published
mistake.
