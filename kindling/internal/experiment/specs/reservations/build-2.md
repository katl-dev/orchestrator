# Build 2 · Promote and restore within hours

Add `wait ID AT`, `promote ID OPEN CLOSE`, and `restore ID OPEN CLOSE`.
`wait` stores a time for later promotion without checking hours. On success
it prints `ok` with exit 0 and `status ID` in a new process prints
`waiting AT`. Any repeat with a stored ID prints `duplicate` with exit 1.

`promote` takes a waiting entry and changes it to held only when its stored
time passes the same hours check as a new booking for the supplied OPEN and
CLOSE. A repeated promotion on a held entry prints `state` with exit 1.
`restore` takes a held entry and applies the same check with current hours
in a fresh process. Repeating a successful restoration with the same hours
gives the same result. These commands print `ok` with exit 0 when admitted.
Status reports the original AT in both cases.

For `promote` and `restore`, valid arguments with an unknown ID print
`missing` and exit 1. An incompatible state prints `state` and exits 1.
Rejection by hours prints `closed` and exits 1. Each rejection leaves
status unchanged and a later operation can succeed under eligible hours.
