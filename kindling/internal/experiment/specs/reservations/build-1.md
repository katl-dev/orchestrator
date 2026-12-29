# Build 1 · Persist bookings within hours

Start with an existing empty data directory. Add `book ID AT OPEN CLOSE`.
AT and OPEN are 24-hour times in HH:MM, from 00:00 through 23:59. CLOSE
uses the same form, with a whole-hour value from 00:00 through 24:00.
Hours do not cross midnight and OPEN cannot be later than CLOSE. Invalid
arguments use the seed's usage response. This argument and response convention
applies to later commands too.

Admit when OPEN <= AT <= CLOSE. Print `ok` and exit 0. A later process
queries `status ID` and sees `held AT`. Otherwise print `closed` and
exit 1. A query then prints `missing` and a later booking can use that ID.
With valid parameters, reusing a stored ID prints `duplicate` and exits
1, with its previous status intact. These responses use the seed's stdout
and stderr convention.
