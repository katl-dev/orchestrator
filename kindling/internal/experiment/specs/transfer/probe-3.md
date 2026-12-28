# Probe 3 · Recover an interrupted retry once

Start with a failed transfer. Add `interrupt-retry ID LIMIT` to record a
retry that has been admitted but has not completed. It uses the same total
and state checks as `retry`. On success, it prints `ok` with exit 0 and
sets the state to `retrying` without changing the retry count. A repeated
interrupt on that ID prints `state` and exits 1.

Extend `resume` to accept `retrying`. It rechecks the total against the
current limit, counting the interrupted entry only once. If rejected,
it prints `limit` and exits 1. Status remains `retrying` with the old
count. When admitted, it prints `ok`, exits 0 and records exactly one more
retry and a pending state. A later `resume` again follows the pending
rules and does not add another retry. `retry` still requires a failed
entry. An interrupted entry contributes bytes toward other submissions.

Ordinary `submit` and `dry-run` still return `duplicate` with exit 1 for
an existing ID, including before and after interrupted recovery. They
cannot finish the retry or change its count.
