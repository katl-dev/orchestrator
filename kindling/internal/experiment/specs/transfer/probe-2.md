# Probe 2 · Predict submission without writing

With any queue from Probe 1, add `dry-run ID DESTINATION BYTES LIMIT`.
It returns the same stdout and exit status that `submit` would return
against the current queue, including `duplicate` for an existing ID and
`limit` for a destination over its limit. It makes no write even when
submission would succeed. Repeating the same query against the same state
gives the same result.

For an admissible new ID, check `status ID` after the prediction. It still
prints `missing`, and an actual submission with the same inputs can
succeed. The query cannot consume destination capacity or change existing
status records.
