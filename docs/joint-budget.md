# The companion in the joint budget proof

`scripts/joint-budget.mjs` is this repository's driver for `T07.clients` of [Home #583](https://github.com/Deltatronix/Deltatronix-frontend-home/issues/583). Home's scenario imports it, runs it once, pauses the owner and runs it again. **It has never run against a Backend**, and it is no evidence by itself. It is test only and no release contains it.

| Export | Meaning |
| --- | --- |
| `operation` | `compute.job`, which an administrator can pause |
| `meteredAction({ api, owner, checkout })` | One paired chat job as `owner`. Returns `{ accepted, status, reason }` from the Backend's answer, and `jobId` when the job ran |

## What one call does

1. **Refuses** anything but an `api` on `http://127.0.0.1:<port>`, a person in their own workspace under `example.invalid`, and the checkout that holds the driver. The Backend must say `transport: "leases"`, because an older or legacy one runs paired jobs without a debit.
2. **Setup.** Builds the companion of this checkout offline, pairs it with a new code and starts `run --headless --no-update`. Then it waits until the Backend lists the device with its verified chat model.
3. **The metered job.** One `POST /compute/chat-jobs` for that device, never repeated. A refusal is returned as it is. An accepted job is followed until `DONE`, which commits together with its settlement, so no debit comes later.
4. **Cleanup.** Cancels a job that is still open, stops the companion and the model server, and deletes the folder. A failed cleanup fails the call.

A refusal in step 1 or 2, a failed job and a second run all throw. None of them is returned as `accepted: false`, so a broken setup cannot pass for the pause.

A chat job needs no Docker, photo or stored file, and Backend never runs it twice. The model server is a stand-in on `127.0.0.1`. It belongs to the person, not to the platform, and answers with a value made for this call. The driver finds that value again in the job that Backend stored, so the job went through this companion.

## The debit

At Backend `f8b5cc6f` an accepted job has one `BudgetHold` for `compute.job` with one dispatch, `run-1`. `BudgetCharge` has one row for each meter and step, so one job writes **five rows**: `requests` and `computeMs` when the device claims it, then `requests`, `dbRows` and `dbBytes` when it settles. All of them have the job's ID as `resourceKey`.

Home #627 (`853b4a62`) only checks that the row count grew. To prove exactly one debit, it has to count the holds, or the distinct `resourceKey` values. Under the pause both must stay the same.

## Isolation

- Everything is in one `dtx-joint-agent-*` folder with mode 0700: build cache, binary, `HOME`, pairing token and settings. The pairing code goes through standard input.
- The build uses `GOPROXY=off` and `-mod=readonly`. The companion gets five variables of its own and nothing from the operator, so no proxy either. Its `PATH` is one empty folder, so it finds no Docker.
- Limits: 5 minutes for the build, 1 for each request and the pairing, 2 to connect, 5 for the job, and 10 seconds to stop before it is killed.
- If Home ends the process early, the companion is killed and the folder is deleted. `SIGKILL` of Home can leave both behind.

Home's loopback guard covers Node, Python and the browser, **not a Go program**. The companion stays local because every address it gets is on `127.0.0.1` and self-update is off. No firewall enforces that.

The paired device stays in the run's own database. Its only token is deleted with the folder.

## Still missing for a run

| Where | What |
| --- | --- |
| Backend | One revision with #1756 (`f8b5cc6f`), #1680, #1682 and `scripts/joint-scenarios.cjs`. The host branch `5700ed0a` does not contain #1756 |
| Backend #1744 | A reviewed schema digest that includes `ComputeAdmission`, `ComputeDeviceSession` and the new columns of #1756, and a rule for a first email verification. Without the second, no scenario can register anybody |
| Backend #1744 with #1756 | `ComputeAgent` is a guarded model, but `DELETE /compute/agents/:id` records no decision. Removing a device sets the recovery gap, which holds every later protected write. The driver therefore never removes one |
| Home #627 | A count of holds instead of rows, as above |
| Host | POSIX, Go 1.26 on `PATH`, and `go mod download` done in this checkout before the run |

The run's budget has to grant:

- `compute.job` in `enabled`, with pools for `requests`, `computeMs`, `memoryBytes`, `queueSlots`, `dbRows` and `dbBytes`. The scenario host's `fundable` rule already allows it.
- `holdSeconds` of at least 240. The host uses 600.
- For the application's login: read and write on `ComputeAgent`, `ComputePairingCode`, `ComputeJob`, `ComputeAdmission` and `ComputeDeviceSession`. The host grants all tables.

No provider, storage, Docker or mail grant is needed.

## Checks

```sh
node --test scripts/joint-budget.test.mjs
go test -run TestJointBudgetJobRunsOnTheLeasedCompanion .
```

The first uses stand-ins for the Backend, Go and the companion. Two of its cases need a POSIX host. The second runs the same job and model answers, from `testdata/joint-model.json`, through the real leased connection of the companion. Neither is joint evidence. `go test ./...` in CI does not run the Node file.
