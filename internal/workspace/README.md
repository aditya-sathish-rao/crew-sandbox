# `internal/workspace`

The security boundary for what host directories a guest may see, and the only
place that policy lives.

A workspace must be inside an allowed root. The roots are configured with
`CREW_WORKSPACE_ROOTS`, a colon-separated list of directories; unset means the
defaults `~/projects`, `~/firstmate/projects` and `~/.treehouse`, and an empty
value allows none. Symlinks are resolved before the comparison, for the roots
as well as for the workspace, so a link cannot stand in for a directory outside
them.

A workspace is additionally refused if it is, contains, or is inside the home
directory, `~/.ssh`, `~/.aws`, Lima's instance store, or `/`. That check is
independent of the roots, so a root configured too widely still cannot expose
a credential store.

`Check` is the environment-backed entry point the CLI calls after resolving
symlinks. `CheckWith` is the same policy against explicit roots and forbidden
paths, which is what the tests drive; `Roots`, `ForbiddenWorkspaces` and
`Within` are the pieces it is built from.
