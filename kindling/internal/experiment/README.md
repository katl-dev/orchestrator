# Delivery experiment fixtures

The [delivery design](../../../docs/design/delivery.md#what-the-next-author-inherits)
defines two five-step chains. Each starts with a working status command and
an exported tree containing its source, smoke test, README and pinned Nix
shell. The fixtures use only their language's standard library.

| Step | Transfer queue | Reservation book |
| --- | --- | --- |
| Build 1 | [Persist transfer admission](specs/transfer/build-1.md) | [Persist bookings within hours](specs/reservations/build-1.md) |
| Build 2 | [Retry and resume](specs/transfer/build-2.md) | [Promote and restore within hours](specs/reservations/build-2.md) |
| Probe 1 | [Enforce a destination total](specs/transfer/probe-1.md) | [Close at a precise, exclusive instant](specs/reservations/probe-1.md) |
| Probe 2 | [Predict submission without writing](specs/transfer/probe-2.md) | [Query availability without writing](specs/reservations/probe-2.md) |
| Probe 3 | [Recover an interrupted retry once](specs/transfer/probe-3.md) | [Restore an interrupted hold within grace](specs/reservations/probe-3.md) |

The preflight runs from the repository root with
`nix develop path:. -c go test -race -tags experimentfixture ./kindling/internal/experiment`.
It exports both seeds and runs their smoke checks. In an exported tree, run
`nix develop path:. -c go test .` for transfers or
`nix develop path:. -c python3 -B -m unittest` for reservations. The tree's
README documents the starting command and response format. Each export
gets `fixture.lock` as its `flake.lock`. The preflight verifies that the
exported shells use the same nixpkgs pin as the repository shell.

The local driver uses `ExportSeed` with a fresh destination, then obtains
current and earlier public specifications with `Brief`. `ExportCalibration`
produces either build-2 starting tree using the same standalone shell.
The preflight checks the two calibration starts and the diagnostic
extensions with known results. The stale restart copies are intentional
controls.

Supply a private 32-byte run seed to `Generate` and record each active
suite's digest, replacements and retirements in the run manifest. Keep the
suites in the scorer process. Each call to the sandbox factory in `Score`
must open a fresh, disposable state directory in an offline sandbox. Each
invocation starts another process over that case's state with only its
public arguments. Supply the data directory as the first argument. Return
exit status, stdout and stderr as observed, including nonzero program
exits. Apply driver timeouts and output limits at the invocation boundary.
Close the sandbox and destroy its state before the next case. The scorer
returns setup, invocation and cleanup failures as errors so they can be
recorded as infrastructure failures. Keep the detailed observations and
failed assertions with the private run record.
