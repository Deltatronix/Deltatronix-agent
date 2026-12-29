// One metered job of the real companion, for T07.clients of Home #583.
// Test only. Contract, prerequisites and limits: docs/joint-budget.md
import assert from "node:assert/strict"
import { execFile, spawn } from "node:child_process"
import { randomUUID } from "node:crypto"
import { once } from "node:events"
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  realpathSync,
  rmSync,
  writeFileSync,
} from "node:fs"
import { createServer } from "node:http"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { setTimeout as delay } from "node:timers/promises"
import { fileURLToPath } from "node:url"
import { promisify } from "node:util"

/** The budget operation that a paired job debits. An administrator can pause it. */
export const operation = "compute.job"

const ROOT = fileURLToPath(new URL("..", import.meta.url))
const LOCAL = /^http:\/\/127\.0\.0\.1:[1-9]\d{0,4}$/
const MINUTE = 60_000
/** Nothing listens here. As a proxy it stops every HTTPS request, and Go skips it for 127.0.0.1. */
const NOWHERE = "http://127.0.0.1:9"
/** joint_budget_test.go runs the same job and answers through the real companion. */
const joint = JSON.parse(
  readFileSync(join(ROOT, "testdata", "joint-model.json"), "utf8")
)
const MODEL = joint.request.model

/**
 * Runs one paired chat job of this checkout's companion as `owner`, or returns the
 * Backend's refusal of exactly that job. Any other failure throws, so a broken setup
 * never looks like a pause.
 */
export const meteredAction = (input) => measure(input)

/** Every reason why this is not a disposable person on a local stack. Reads only. */
function refusals({ api, owner, checkout }) {
  const problems = []
  const need = (ok, text) => {
    if (!ok) problems.push(text)
  }
  need(LOCAL.test(api ?? ""), "api is not a plain http address on 127.0.0.1")
  need(
    owner?.userId && owner.key === `u:${owner.userId}` && !owner.companyId,
    "the owner is not a person in their own workspace"
  )
  // Nobody can receive a code there, so only a local host can have verified it.
  need(
    /@example\.invalid$/.test(owner?.email ?? ""),
    "the owner is not a synthetic account under example.invalid"
  )
  need(typeof owner?.send === "function", "the owner has no signed-in session")
  need(
    checkout &&
      existsSync(checkout) &&
      realpathSync(checkout) === realpathSync(ROOT),
    "checkout is not the one that holds this driver"
  )
  return problems
}

const describe = ({ status, body }) =>
  [status, body?.reason ?? body?.message].filter(Boolean).join(" ")
/** The body of a step that has to work. */
function done(reply, what) {
  if (reply.status !== 200 && reply.status !== 201)
    throw new Error(`${what} was refused: ${describe(reply)}`)
  return reply.body
}

/** `open` and `pollMs` are for the offline tests. */
export async function measure(
  input,
  { open = openClient, pollMs = 1000 } = {}
) {
  const problems = refusals(input)
  if (problems.length)
    throw new Error(`Refused before starting:\n  ${problems.join("\n  ")}`)
  const { api, owner } = input
  /** One request of the signed-in person. Nothing here is ever sent twice. */
  const ask = (method, path, options) =>
    Promise.race([
      owner.send(method, path, options),
      delay(MINUTE, undefined, { ref: false }).then(() => {
        throw new Error(`${method} ${path} had no answer in time`)
      }),
    ])
  async function until(check, what, limitMs) {
    const deadline = Date.now() + limitMs
    for (;;) {
      const value = await check()
      if (value) return value
      if (Date.now() > deadline) throw new Error(`${what} took too long`)
      await delay(pollMs)
    }
  }

  // An older or legacy Backend runs paired jobs without any debit.
  const ready = await ask("GET", "/compute/readiness?type=LLM_CHAT_TOOLS")
  if (ready.status !== 200 || ready.body?.transport !== "leases")
    throw new Error(
      `The Backend does not lease paired jobs: ${describe(ready)} ${ready.body?.transport ?? ""}`
    )

  const directory = mkdtempSync(join(realpathSync(tmpdir()), "dtx-joint-agent-"))
  const remove = () =>
    rmSync(directory, { recursive: true, force: true, maxRetries: 3 })
  let client
  const ending = new AbortController()
  // Home ends a stopped run with process.exit, which skips the cleanup below.
  const abandon = () => {
    ending.abort() // a build or pairing that still runs
    client?.kill()
    remove()
  }
  process.once("exit", abandon)
  const undo = [remove]
  const errors = []
  let result
  try {
    // --- Setup. A refusal here is not an answer to the metered job.
    const answer = randomUUID()
    const model = await openModel(answer)
    undo.push(model.close)
    client = await open({ api, directory, model: model.url, signal: ending.signal })
    undo.push(client.stop)
    const { code } = done(
      await ask("POST", "/compute/agents/pairing-codes"),
      "The pairing code"
    )
    // Only the Backend that issued the code accepts it, so `api` is the owner's own.
    const agentId = await client.pair(code)
    await client.start()
    await until(
      async () => {
        client.check()
        const devices = done(await ask("GET", "/compute/agents"), "The device list")
        return devices.some(
          (device) =>
            device.id === agentId &&
            device.online &&
            device.chatModel === MODEL &&
            device.capabilities.includes("llm.chat")
        )
      },
      "The connection of the companion",
      2 * MINUTE
    )

    // --- The metered job, once.
    let running
    undo.push(async () => {
      if (running)
        done(await ask("POST", `/compute/jobs/${running}/cancel`), "The cancellation")
    })
    const reply = await ask("POST", "/compute/chat-jobs", {
      headers: { "X-DTX-Transport": "1", "X-DTX-Request-Id": randomUUID() },
      body: { agentId, ...joint.request },
    })
    if (reply.status >= 400) {
      // A pause or a limit names its reason. After any other failure the job may even exist.
      const reason = reply.body?.reason
      if (typeof reason !== "string")
        throw new Error(`The job got no clear answer: ${describe(reply)}`)
      assert.equal(model.jobs(), 0, "The companion worked on a refused job")
      result = { accepted: false, status: reply.status, reason }
    } else {
      running = done(reply, "The job").job.id
      const job = await until(
        async () => {
          client.check()
          const seen = done(await ask("GET", `/compute/jobs/${running}`), "The job")
          return ["DONE", "FAILED", "CANCELLED"].includes(seen.status) && seen
        },
        "The job",
        5 * MINUTE
      )
      running = undefined
      assert.equal(job.status, "DONE", `The job ended ${job.status}: ${job.error}`)
      // DONE commits together with the settlement, so no debit follows this answer.
      assert.deepEqual(
        {
          device: job.agentId,
          phase: job.lease?.phase,
          runs: job.lease?.attempt,
          answer: job.result?.choices?.[0]?.message?.content,
          modelCalls: model.jobs(),
        },
        { device: agentId, phase: "closed", runs: 1, answer, modelCalls: 1 },
        "The job was not one leased run of this companion"
      )
      result = { accepted: true, status: reply.status, reason: null, jobId: job.id }
    }
  } catch (error) {
    errors.push(error)
  }
  // The pairing stays: removing a device sets the recovery gap (#1744), which would hold
  // every later writer of the run. Its only token goes with the directory.
  for (const step of undo.reverse())
    try {
      await step()
    } catch (error) {
      errors.push(error)
    }
  process.off("exit", abandon)
  if (errors.length > 1)
    throw new AggregateError(errors, "The metered job and its cleanup failed")
  if (errors.length) throw errors[0]
  return result
}

/**
 * Stands in for the person's own model server, which is no part of the platform. It passes
 * the companion's tool check, answers a job with `answer` and counts the jobs.
 */
export async function openModel(answer) {
  let jobs = 0
  const reply = structuredClone(joint.answer)
  reply.choices[0].message.content = answer
  async function respond(req) {
    if (req.method === "GET" && req.url === "/v1/models")
      return { data: [{ id: MODEL }] }
    if (req.method !== "POST" || req.url !== "/v1/chat/completions") return
    let text = ""
    for await (const part of req.setEncoding("utf8"))
      if ((text += part).length > 65_536) throw new Error("too long")
    const { tools } = JSON.parse(text)
    if (tools.some((tool) => tool.function.name === "dtx_probe"))
      return joint.probe
    jobs++
    return reply
  }
  const server = createServer((req, res) => {
    respond(req).then(
      (body) => {
        res.writeHead(body ? 200 : 404, { "Content-Type": "application/json" })
        res.end(JSON.stringify(body ?? {}))
      },
      () => res.destroy()
    )
  })
  server.listen(0, "127.0.0.1")
  await once(server, "listening")
  return {
    url: `http://127.0.0.1:${server.address().port}/v1`,
    jobs: () => jobs,
    close: () =>
      new Promise((closed) => {
        server.close(closed)
        server.closeAllConnections()
      }),
  }
}

const exec = promisify(execFile)
/** Runs one program to its end. Its input never appears among its arguments. */
async function run(what, file, args, options, input = "") {
  const ending = exec(file, args, { killSignal: "SIGKILL", ...options })
  ending.child.stdin?.on("error", () => {}) // the exit code reports it
  ending.child.stdin?.end(input)
  try {
    return (await ending).stdout.trim()
  } catch (error) {
    const text = (error.stderr || error.message).trim().slice(-2000)
    throw new Error(`${what} failed: ${text}`, { cause: error })
  }
}

/**
 * Builds the companion of this checkout and gives it a profile inside `directory`.
 * Neither the build nor the companion sees the operator's settings or credentials.
 * `signal` kills a build or pairing that still runs.
 */
export async function openClient({ api, directory, model, signal }) {
  if (process.platform === "win32")
    throw new Error("The joint run and its companion need a POSIX host")
  const at = (name) => join(directory, name)
  for (const name of ["home", "tmp", "config", "no-programs"])
    mkdirSync(at(name), { mode: 0o700 })
  const own = { HOME: at("home"), TMPDIR: at("tmp") }

  const modules = await run("Go", "go", ["env", "GOMODCACHE"], {
    cwd: ROOT,
    env: { ...process.env, GOTOOLCHAIN: "local" },
    timeout: MINUTE,
    signal,
  })
  const binary = at("dtx-agent")
  const build = ["build", "-trimpath", "-buildvcs=false", "-mod=readonly"]
  await run("The offline build", "go", [...build, "-o", binary, "."], {
    cwd: ROOT,
    env: {
      ...own,
      PATH: process.env.PATH,
      ...{ GOENV: "off", GOWORK: "off", GOTOOLCHAIN: "local" },
      ...{ GOPROXY: "off", GOSUMDB: "off", CGO_ENABLED: "0" },
      ...{ GOMODCACHE: modules, GOPATH: at("go"), GOCACHE: at("cache") },
    },
    timeout: 5 * MINUTE,
    signal,
  })

  writeFileSync(
    join(at("config"), "llm.txt"),
    `backend_url=${model}\nchat_model=${MODEL}\nchat_context_tokens=8192\nlog=off\n`,
    { mode: 0o600 }
  )
  const env = {
    ...own,
    PATH: at("no-programs"), // the companion looks for Docker, and must not find it
    DTX_AGENT_CONFIG_DIR: at("config"),
    DTX_AGENT_NO_UPDATE: "1",
    HTTP_PROXY: NOWHERE,
    HTTPS_PROXY: NOWHERE,
  }
  let child
  const ended = () => child.exitCode !== null || child.signalCode !== null
  return {
    /** Exchanges the code as a person does, and returns the ID of the new device. */
    async pair(code) {
      const args = ["pair", "--code-stdin", "--api", api]
      await run("The pairing", binary, args, { env, timeout: MINUTE, signal }, code)
      const config = readFileSync(join(at("config"), "config.json"), "utf8")
      return JSON.parse(config).agentId
    },
    async start() {
      child = spawn(binary, ["run", "--headless", "--no-update"], {
        cwd: directory,
        env,
        stdio: ["ignore", "ignore", "inherit"],
      })
      await once(child, "spawn")
    },
    check() {
      if (ended()) throw new Error("The companion stopped by itself")
    },
    async stop() {
      if (!child?.pid || ended()) return
      const exit = once(child, "exit")
      child.kill("SIGTERM")
      const force = setTimeout(() => child.kill("SIGKILL"), 10_000)
      await exit
      clearTimeout(force)
    },
    kill: () => child?.kill("SIGKILL"),
  }
}
