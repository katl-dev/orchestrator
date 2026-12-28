# Build 2 · Retry and resume

Use a queue with transfers admitted by Build 1. Add `fail ID`,
`retry ID LIMIT`, and `resume ID LIMIT`. Each is run in a new process over
the same data directory. A command on a missing ID prints `missing` and
exits 1. A command on an entry in an unsupported state prints `state` and
exits 1. Both leave the queue unchanged.

- `fail` changes a pending transfer to failed and prints `ok` with exit 0.
  Its destination, bytes and retry count are preserved. Repeating `fail`
  on a failed transfer returns the state error.
- `retry` accepts a failed transfer only. It checks that its size is at most
  the supplied current limit. On success, it prints `ok` with exit 0 and
  makes the transfer pending with one more retry. Repeating `retry` on the
  resulting pending transfer returns the state error.
- `resume` checks a pending transfer against the supplied current limit.
  It prints `ok` with exit 0 on success. Status, including the retry count,
  is unchanged. Repeating with the same inputs gives the same result.

On a limit rejection, `retry` and `resume` print `limit` and exit 1, with
status unchanged. Later invocations can succeed with a sufficient limit.
The size check is inclusive on submission, retry and restart.
