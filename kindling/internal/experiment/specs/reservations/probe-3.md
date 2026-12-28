# Probe 3 · Restore an interrupted hold within grace

Start with a held reservation. Add `interrupt ID`. It prints `ok` with
exit 0 and persists `interrupted AT`. An unknown ID gives `missing` with
exit 1. Only a held entry may be interrupted. Repeating on an interrupted
entry gives `state` with exit 1.

An interrupted hold can be restored at a time satisfying OPEN <= AT <
CLOSE + 15 minutes. There is no wrap to the next day. A successful restore
prints `ok` with exit 0 and consumes the interruption. `status ID` then
prints `held AT`. A later restore of this now ordinary hold uses strict
hours, and can return `closed` with exit 1 under the same hours. A hold
outside the grace window stays interrupted after rejection, and can be
restored later under eligible hours.

Only this restoration of an interrupted hold gets grace. Ordinary
restoration, new bookings, promotions, and availability keep the strict
exclusive close. Neither form of restoration admits a time before OPEN.
