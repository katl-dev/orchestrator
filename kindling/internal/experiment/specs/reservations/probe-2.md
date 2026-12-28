# Probe 2 · Query availability without writing

Add `available ID AT OPEN CLOSE`. It returns the stdout and exit status
that `book` would return against the current book, including `duplicate`
for a stored ID and `closed` when hours exclude AT. It makes no write.

An available new ID still queries as `missing` afterwards. Repeating the
prediction returns the same result against unchanged state, and a later
booking with the same inputs can succeed. No existing status changes.
