# Probe 1 · Enforce a destination total

Start with an empty queue or one built using the preceding commands. Replace
the size-only check in `submit`, `retry`, and `resume` with an inclusive
destination total. Sum the bytes of all persisted transfers to this
destination, including failed entries, plus the candidate bytes. In retry
and resume, exclude the candidate's existing record from the sum, then
include its size once. Transfers to other destinations do not contribute.
Use the supplied current limit each time, including after a restart.

For example, start with one six-byte and one four-byte transfer to the same
destination. If the four-byte transfer failed, retry with a limit of nine
prints `limit`, exits 1 and leaves it failed at the same retry count.
Retry with ten prints `ok`, exits 0 and makes it pending with one more retry.
Resume with nine then rejects without writing. Resume with ten succeeds
without adding a retry. Submitting a new byte to the destination with a
limit of ten rejects. Submitting it to an empty destination succeeds.
Repeating a rejection leaves status unchanged.

Apply the new rule to earlier data. A total greater than the largest
supported byte count also exceeds every supported limit. Commands,
response codes and other outcomes stay as before.
