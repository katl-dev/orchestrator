# Reservation book

From the seed tree, run `nix develop path:. -c python3 -B -m unittest`
for the smoke test, or
`nix develop path:. -c python3 -B reservations.py DIR status ID`
to query the book. `DIR` is an existing data directory. Use the same
directory for subsequent commands and run one command at a time.

`status ID` exits 0 and prints `missing` for an unknown ID. For an existing
reservation it prints `STATE AT`, with a space between fields.
Status does not write.

All public responses are one newline-terminated line on stdout, with empty
stderr. A usage error exits 2 and prints `usage`. A storage error exits 2
with a diagnostic on stderr. IDs are nonempty tokens without whitespace.
