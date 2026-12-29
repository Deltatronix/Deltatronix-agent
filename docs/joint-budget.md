# The companion in the joint budget proof

`scripts/joint-budget.mjs` is this repository's driver for `T07.clients` of [Home #583](https://github.com/Deltatronix/Deltatronix-frontend-home/issues/583). Home's scenario imports it, runs it once, pauses the owner and runs it again. **It has never run against a Backend**, and it is no evidence by itself. It is test only and no release contains it.

| Export | Meaning |
| --- | --- |
| `operation` | `compute.job`, which an administrator can pause |
| `meteredAction({ api, owner, checkout })` | One paired chat job as `owner`. Returns `{ accepted, status, reason }` from the Backend's answer, and `jobId` when the job ran |

## What one call does

1. **Refuses** anything but an `api` on `http://127.0.0.1:<port>`, a person in their own workspace under `example.invalid`, and the checkout that holds the driver. The Backend must say `transport: "leases"`, because an older or legacy one runs paired jobs without a debit.
2. **Setup.** Builds the companion of this checkout offline, pairs it with a new code and starts `run --headless --no-update`. Then it waits until the Backend lists the device with its verified chat model.
3. **The metered job.** One `POST /compute/chat-jobs` for that device, never repeated. A refusal that names its `reason` is returned as it is. An accepted job is followed until `DONE`, which commits together with its settlement, so no debit comes later.
4. **Cleanup.** Cancels a job that is still open, stops the companion and the model server, and deletes the folder. A failed cleanup fails the call.

A refusal in step 1 or 2, an answer without a `reason`, a failed job and a second run all throw. None of them is returned as `accepted: false`, so a broken setup cannot pass for the pause.

A chat job needs no Docker, photo or stored file, and Backend never runs it twice. The model server is a stand-in on `127.0.0.1`. It belongs to the person, not to the platform, and answers with a value made for this call. The driver finds that value again in the job that Backend stored, so the job went through this companion.

If the reply to the job is lost, the driver has no job ID to cancel. It throws and stops the companion, and the Backend's sweep ends the job: within about 90 seconds if the device had taken it, otherwise within about four minutes.

## The debit

At Backend #1756 `340e7128` an accepted job has one `BudgetHold` for `compute.job` with one dispatch, `run-1`. `BudgetCharge` has one row for each meter and step, so one job writes **five rows**: `requests` and `computeMs` when the device claims it, then `requests`, `dbRows` and `dbBytes` when it settles. All of them have the job's ID as `resourceKey`.

Home #627 (`853b4a62`) only checks that the row count grew. To prove exactly one settled debit, it has to count the settled holds. The first call adds one, the paused call none:

```sql
SELECT count(*) FROM "BudgetHold"
WHERE operation='compute.job' AND status='success' AND "actorKey"='u:<userId>'
```

The driver cannot read the ledger. It proves the lease from the job: closed, one run, this device and this call's answer.

## Isolation

- Everything is in one `dtx-joint-agent-*` folder with mode 0700: build cache, binary, `HOME`, pairing token and settings. The pairing code goes through standard input.
- The build uses `GOPROXY=off` and `-mod=readonly`. The companion gets seven variables of its own and nothing from the operator. Its `PATH` is one empty folder, so it finds no Docker.
- Limits: 5 minutes for the build, 1 for each request and the pairing, 2 to connect, 5 for the job, and 10 seconds to stop before it is killed.
- If Home ends the process early, a running build or pairing and the companion are killed, and the folder is deleted. A compiler that `go build` started can outlive it briefly. `SIGKILL` of Home can leave everything behind.

Home's loopback guard covers Node, Python and the browser, **not a Go program**. The companion stays local because every address it gets is on `127.0.0.1` and self-update is off. As a second barrier its proxy is `127.0.0.1:9`, where nothing listens. Go skips a proxy for `127.0.0.1`, so only requests to other hosts fail, such as HTTPS to the production API or GitHub. The lease client sends plain HTTP without a proxy, so that is not covered, and no firewall enforces any of this.

The paired device stays in the run's own database, named after this computer, because `pair` has no option for another name. Its only token is deleted with the folder.

## Still missing for a run

| Where | What |
| --- | --- |
| Backend | One revision with #1756 (`340e7128`), #1680, #1682 and `scripts/joint-scenarios.cjs`. The host branch `5700ed0a` does not contain #1756 |
| Backend #1744 | A reviewed schema digest that includes `ComputeAdmission`, `ComputeDeviceSession` and the new columns of #1756, and a rule for a first email verification. Without the second, no scenario can register anybody |
| Backend #1744 with #1756 | `ComputeAgent` is a guarded model, but `DELETE /compute/agents/:id` records no decision. Removing a device sets the recovery gap, which holds every later protected write. The driver therefore never removes one |
| Home #627 | A count of settled holds instead of rows, as above |
| Home #627 | `T07.clients` has to require the leases before the start, for example `class ComputeLeases` in Backend's `src/compute/compute-leases.ts`. Today it only checks that each driver exists, so a Backend without #1756 is refused after the whole stack has started |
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

The first uses stand-ins for the Backend, Go and the companion. Three of its cases need a POSIX host. The second runs the same job and model answers, from `testdata/joint-model.json`, through the real leased connection of the companion. Neither is joint evidence. `go test ./...` in CI does not run the Node file.
