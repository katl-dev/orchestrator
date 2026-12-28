# Transfer queue

From the seed tree, run `nix develop path:. -c go test .` for the smoke
test. Build the command with `nix develop path:. -c go build -o transfer .`,
then run `./transfer DIR status ID` to query the queue. `DIR` is an existing
data directory. Use the same directory for subsequent commands and run one
command at a time.

`status ID` exits 0 and prints `missing` for an unknown ID. For an existing
transfer it prints `STATE DESTINATION BYTES RETRIES`, with spaces between
fields. Status does not write.

All public responses are one newline-terminated line on stdout, with empty
stderr. A usage error exits 2 and prints `usage`. A storage error exits 2
with a diagnostic on stderr. IDs and destinations are nonempty tokens without
whitespace.
