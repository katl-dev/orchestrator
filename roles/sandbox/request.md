## Builds and targeted gates

Use `request list` when the focused check cannot build the image or run the
VM tests your change needs. Use `request build` or `request gate <name> [selector...]`
to run the target's command on the current worktree. Read its evidence from
the folder the request prints. While a request is running, leave the worktree
as it is and call `request wait <n>` again with the number the request printed.
If `request list` shows that the runner lacks a capability you need, name
that capability in your result.
