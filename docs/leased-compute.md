# Leased jobs in the companion

How `dtx-agent` takes and runs jobs once a Deltatronix installation is strict (Home #581). The shared contract is `docs/compute-leases.md` in Backend #1756, read at `f8b5cc6f`. This page records what the companion sends, checks and refuses. Strict mode is off everywhere, so today every connection still uses the older protocol.

| File | What it owns |
| --- | --- |
| `leased.go` | Session, lease, last frame and receipt |
| `leased_work.go` | Assignment checks, inputs, Shape runtime, export |
| `photo.go` | Photo limits, for both protocols |
| `native_job.go` | The Shape run, shared by both protocols |

## Which protocol

Every upgrade of `/compute/ws` carries `X-DTX-Transport: 1` and no `Origin`. This only says that the companion can take leases. The **first frame** decides:

| First frame | The companion |
| --- | --- |
| `config` with a valid `session` | Uses leases, and notes `"leased": true` in `config.json` |
| `config` with a `session` it cannot read | Closes the connection and backs off |
| Anything else, for a pairing that never had a session | Uses the older protocol, unchanged |
| Anything else, for a pairing that had one | Closes the connection and backs off. It never falls back, also after a restart |

If `config.json` cannot be written, the companion refuses the session, because a restart could fall back. For a read-only container add `"leased": true` to the mounted file.

A pairing belongs to no login. Signing out ends the jobs of that login with `job.cancel`. The device stays paired and connected and takes the next job. Local work asks about no plan and never starts a cloud call.

## Frames

```jsonc
// Backend
{ "type": "config", "visionModels": ["…"], "session": { "id": "<uuid>", "expiresIn": 75000 },
  "limits": { "resultFrameBytes": 286720, "renewEvery": 10000 } }
{ "type": "session", "expiresIn": 75000 }
{ "type": "job.assign", "jobId": "…", "jobType": "LLM_VISION|LLM_CHAT_TOOLS|SHAPE_NATIVE",
  "leaseId": "<uuid>", "attempt": 1, "expiresIn": 30000, "runFor": 210000, "payload": { … } }
{ "type": "job.lease", "jobId": "…", "leaseId": "…", "expiresIn": 30000 }
{ "type": "job.cancel", "jobId": "…", "leaseId": "…", "reason": "LOGIN_ENDED" }
{ "type": "job.receipt", "jobId": "…", "leaseId": "…", "status": "stored|refused|retry", "reason": "…", "retryIn": 5000 }

// companion
{ "type": "capabilities", "version": "0.2.2", "capabilities": ["llm.vision", "llm.chat", "shape.native.v1"],
  "chat": { "model": "…", "contextTokens": 8192, "bytesPerToken": 3 }, "leases": [{ "jobId": "…", "leaseId": "…" }] }
{ "type": "job.accept", "jobId": "…", "leaseId": "…" }
{ "type": "job.renew", "jobId": "…", "leaseId": "…" }
{ "type": "job.result", "jobId": "…", "leaseId": "…", "ok": true, "result": { … } }
{ "type": "job.result", "jobId": "…", "leaseId": "…", "ok": false, "error": "CODE: fixed text", "retry": true }
```

- `leases` is in the first `capabilities` frame of a connection only. It is `[]` when nothing survived.
- `job.renew` never carries `progress`, so none can be stale.
- Assembly, occupancy and PCB fit capabilities are not advertised on a leased connection. Pack registration, polling and foam jobs do not start, and `pack-http-fixture` refuses a leased pairing.
- A job frame without a valid lease ID, or for another lease, changes nothing.

## Life of a job

1. The assignment is checked before it is accepted. A second lease ID never runs twice, for one hour across reconnects. A chat or Shape job also never runs under a second lease. A photo may have two runs.
2. After `job.accept` the companion waits for `job.lease`. Nothing is downloaded and no model runs before that. An unanswered accept is sent again.
3. It renews at `renewEvery` until the receipt, not only until the result.
4. The last frame is kept byte for byte. It is sent again after `retry` or a new connection, and dropped after `stored` or `refused`.
5. All times count from the arrival of the frame. The end of the lease, the session or `runFor` stops the model or container, and **nothing is sent for that run**.

One device holds one job. When Backend assigns another one, the earlier lease is gone, so its run is stopped first. The new job waits at most 10 seconds for that and otherwise answers `COMPUTE_DEVICE_BUSY` with `retry: true`. Every later job gets that answer too until the old run has really stopped. The same answer is given while an update restarts the agent. Nothing else sets `retry`.

**Short disconnect.** The run goes on. The next connection first repeats what the last one had verified, together with the lease, and does not probe a model before that. Downloads and exports wait until Backend has confirmed the lease on the new session. An update does not restart the agent meanwhile.

**Cancel.** The run stops and cleans up, then one `ok: false` frame follows. A cancellation for a lease that is not here is answered the same way, which frees the device.

| Close | Reaction |
| --- | --- |
| 4401, pairing that had a session | Stop the job and the connect loop. Ask to pair again. `config.json` stays |
| 4401, any other pairing | Back off. An older Backend also sends it after a passing fault |
| 4409 | Stop the job, connect again |
| 1008, 1011, 4403, 4426 | Keep the job until its lease ends, connect again |
| Lost connection | Keep the job until its lease ends, connect again after about one second |
| No `session` frame before `expiresIn` ran out | Stop the job, close, connect again after about one second |

A close with a code from this table does not reset the backoff.

## Bytes

Inputs, runtime and exports use the routes under `/compute/leases/<leaseId>/` of the **configured API**, with the pairing token and `X-DTX-Device-Session`. Redirects and `Content-Encoding` are refused. An environment proxy may tunnel HTTPS and never sees plain HTTP. Requests to the model server use no proxy at all.

| | Leased | Older protocol |
| --- | --- | --- |
| Photo | 7 MiB, 8192 px edge, 32 MP | 25 MiB, 16384 px edge, 64 MP |
| Image for the model | 96 MiB | 96 MiB |
| Assignment frame | 1 MiB, JSON depth 32, no duplicate or unknown member | 1 MiB |
| Chat payload | 64 KiB, 64 messages, 20 tools | unchanged |
| Model time | 180 s, or `runFor` if shorter | 180 s |
| Shape document | `size` after gzip, at most 4 MiB | at most 4 MiB |
| Shape assets | 256, 32 MiB each, 64 MiB with the document | unchanged |
| Result frame | `resultFrameBytes`, at most 280 KiB. Shape result 200 kB | 256 KiB |

- The type, digest and pixel size of a photo are checked from its header, before it is decoded. A WebP frame larger than its canvas counts with its real size. Photos stay in memory. A leased photo must be PNG, JPEG or WebP.
- A refused request is final, except 429 and 5xx, which allow one more try. A broken network allows three. A new session during the request also allows one more.
- The Shape archive is kept in `shape-runtime/<sha256>.tgz` in the configuration folder, one at a time. Signature and digests are checked on every use.
- An export is declared, sent in chunks and completed. A lost reply repeats the declaration and goes on from `received`. The completion is repeated with the same body until it is `stored` or `refused`. The `job.result` after that has the same bytes, because Backend compares them including the member order.

## Error codes

`error` is shown to a person, so an error without a code becomes `COMPUTE_FAILED`. Besides the existing `VISION_…` and `CHAT_…` codes there are `COMPUTE_INVALID_ASSIGNMENT`, `COMPUTE_DUPLICATE_JOB`, `COMPUTE_DEVICE_BUSY`, `COMPUTE_CANCELLED`, `COMPUTE_RUN_LIMIT`, `COMPUTE_RESULT_LIMIT`, `COMPUTE_INPUT_UNAVAILABLE`, `COMPUTE_OUTPUT_FAILED`, `SHAPE_INVALID_REQUEST`, `SHAPE_UNAVAILABLE`, `SHAPE_RUNTIME_UNAVAILABLE`, `SHAPE_RUN_FAILED`, `SHAPE_CLEANUP_FAILED`, `VISION_IMAGE_INVALID` and `VISION_IMAGE_LIMIT`.

## Open before anyone enables this

- **Backend #1756:** everything under "What stays held", "Joining other drafts" and "Before anyone enables this" in its contract. In particular the paid browser `/llm` relay (#1748), the recheck of the person who made a pairing code (#1731, #1748), funding of `compute.job`, and the original photo in the public bucket (#1738, #1742).
- **Reconnect during an export:** at `f8b5cc6f` a chunk or completion that is still running stays bound to the old session. When the lease moves to the new connection, Backend refuses that request and fails the job. The companion then reports the failure and cannot save the export.
- **Older Backend:** it cannot tell a removed pairing from a fault. A pairing that never had a session therefore keeps retrying after 4401, at most once a minute.
- **Browser clients:** Home, PCB and Shape must send the transport and request ID headers.
- **Not proven:** this companion against a real Backend, two replicas, a real local model or Docker run under a lease, and a laptop that sleeps during a job.
