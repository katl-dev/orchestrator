# Build 1 · Persist transfer admission

Start with an existing empty data directory. Add
`submit ID DESTINATION BYTES LIMIT`. Each command receives the current limit
in bytes. Counts are decimal integers through 9223372036854775807. BYTES
must be positive and LIMIT can be zero. Invalid arguments use the seed's
usage response. This argument and response convention applies to later
commands too.

For a fresh ID, admit when BYTES is at most LIMIT, including equality.
Print `ok` and exit 0. A later process running `status ID` prints
`pending DESTINATION BYTES 0`. A second transfer to the same destination
is evaluated against its own size. If BYTES exceeds LIMIT, print `limit` and
exit 1. A subsequent `status ID` prints `missing`. Retrying submission with a
sufficient limit can then succeed.

Submitting an existing ID prints `duplicate` and exits 1 even if its payload
matches. Its original status remains visible. These command results and
status queries use the seed's stdout and stderr convention.
