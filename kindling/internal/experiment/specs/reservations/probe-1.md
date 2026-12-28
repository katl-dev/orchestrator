# Probe 1 · Close at a precise, exclusive instant

In `book`, `promote`, and `restore`, allow any HH:MM CLOSE through
24:00. Admission is OPEN <= AT < CLOSE. The new hours check applies to
entries already on disk. Earlier command responses and state rules carry
forward with this change in closing time.

For example, when the book opens at 09:00 and closes at 10:25, booking,
promotion, and restoration accept 10:24 and reject 10:25. To prepare the
restoration, book that time with a later close. After rejection the fresh
booking's ID is missing, the waiting entry is still waiting and the held
entry is still held. Repeating any of the rejections returns the same
result until the relevant inputs change.
