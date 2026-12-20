You may open one development world at a time.

- `world open [--nodes N] [--setup TEXT]` builds the worktree including uncommitted edits, boots the world and prints its positions and their allowed tools. The default is one node. It refuses immediately with status 2 if the slots are unavailable or a world is already open.
- `world <position> <tool> [args...]` runs an allowed tool at the selected position and prints its output and status. Standard input can carry a file.
- `world close` tears down the world and prints the status. Open again to rebuild from the worktree.

The world closes when the turn ends. Nothing observed in it is journey evidence. A call the harness cuts off runs on, and its result is in `/world/<n>.json`, with the corresponding stream files alongside it.
