// Offline checks of joint-budget.mjs. The Backend, Go and the companion are stand-ins here,
// so nothing in this file is evidence for T07. Run: node --test scripts/joint-budget.test.mjs
import assert from "node:assert/strict"
import {
  chmodSync,
  existsSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
} from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { setTimeout as delay } from "node:timers/promises"
import { fileURLToPath } from "node:url"
import {
  measure,
  meteredAction,
  openClient,
  openModel,
  operation,
} from "./joint-budget.mjs"

const ROOT = fileURLToPath(new URL("..", import.meta.url))
const API = "http://127.0.0.1:4010"
const joint = JSON.parse(
  readFileSync(join(ROOT, "testdata/joint-model.json"), "utf8")
)
const reply = (body, status = 200) => ({ status, body })
const pause = () => reply({ reason: "BUDGET_PAUSED", message: "Paused." }, 503)

const READY = "GET /compute/readiness?type=LLM_CHAT_TOOLS"
const CODE = "POST /compute/agents/pairing-codes"
const CHAT = "POST /compute/chat-jobs"
const JOB = "GET /compute/jobs/job-1"
const CANCEL = "POST /compute/jobs/job-1/cancel"

/** What the companion does with a job: it asks the model server once. */
async function complete(model, body = joint.request) {
  const answer = await fetch(`${model}/chat/completions`, {
    method: "POST",
    body: JSON.stringify(body),
  })
  return answer.json()
}

/** A scripted Backend and companion. `changes` replaces single answers. */
function stage(changes = {}, client = {}) {
  const log = []
  const seen = {}
  let polls = 0
  const routes = {
    [READY]: () => reply({ transport: "leases" }),
    [CODE]: () => reply({ code: "ABCD2345" }, 201),
    "GET /compute/agents": () =>
      reply([
        {
          id: "device-1",
          online: log.includes("start"),
          capabilities: ["llm.chat"],
          chatModel: joint.request.model,
        },
      ]),
    [CHAT]: () => reply({ job: { id: "job-1" } }, 201),
    [JOB]: async () =>
      ++polls === 1
        ? reply({ id: "job-1", status: "RUNNING" })
        : reply({
            id: "job-1",
            status: "DONE",
            agentId: "device-1",
            lease: { phase: "closed", attempt: 1 },
            result: await complete(seen.model),
          }),
    [CANCEL]: () => reply({ id: "job-1", status: "CANCELLED" }),
    ...changes,
  }
  const owner = {
    ...{ userId: "user-1", key: "u:user-1", workspace: "mine" },
    email: "joint_t07_1@example.invalid",
    async send(method, path, options) {
      const name = `${method} ${path}`
      log.push(name)
      if (name === CHAT) seen.sent = options
      assert.ok(routes[name], `unexpected request ${name}`)
      return routes[name](seen)
    },
  }
  async function open({ api, directory, model, signal }) {
    assert.equal(api, API)
    Object.assign(seen, { directory, model, signal })
    log.push("open")
    return {
      async pair(code) {
        assert.equal(code, "ABCD2345")
        log.push("pair")
        return "device-1"
      },
      start: async () => void log.push("start"),
      check() {},
      stop: async () => void log.push("stop"),
      kill() {},
      ...client,
    }
  }
  const act = (more = {}) =>
    measure({ api: API, owner, checkout: ROOT, ...more }, { open, pollMs: 1 })
  return { act, log, owner, seen }
}
const count = (log, name) => log.filter((entry) => entry === name).length

test("names the operation a paired job debits", () => {
  assert.equal(operation, "compute.job")
})

test("returns the Backend's answer after one finished job", async () => {
  const { act, log, seen } = stage()
  assert.deepEqual(await act(), {
    ...{ accepted: true, status: 201, reason: null, jobId: "job-1" },
  })
  assert.equal(count(log, CHAT), 1)
  assert.equal(count(log, CANCEL), 0)
  assert.equal(log.at(-1), "stop")
  assert.deepEqual(seen.sent.body, { agentId: "device-1", ...joint.request })
  assert.equal(seen.sent.headers["X-DTX-Transport"], "1")
  assert.match(
    seen.sent.headers["X-DTX-Request-Id"],
    /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/
  )
  assert.equal(existsSync(seen.directory), false)
  await assert.rejects(complete(seen.model), "the model server still answers")
  // Removing a device would leave a recovery gap for the clients that follow.
  assert.ok(!log.some((entry) => entry.startsWith("DELETE")))
})

test("returns a refusal of the job as it is, without a second try", async () => {
  const { act, log, seen } = stage({ [CHAT]: pause })
  assert.deepEqual(await act(), {
    ...{ accepted: false, status: 503, reason: "BUDGET_PAUSED" },
  })
  assert.equal(count(log, CHAT), 1)
  assert.equal(count(log, JOB), 0)
  assert.equal(log.at(-1), "stop")
  assert.equal(existsSync(seen.directory), false)
})

test("a refused setup is never reported as the paused job", async () => {
  for (const step of [READY, CODE, "GET /compute/agents"]) {
    const { act, log } = stage({ [step]: pause })
    await assert.rejects(act(), /BUDGET_PAUSED/, step)
    assert.equal(count(log, CHAT), 0, step)
  }
})

test("an answer without a reason is no refusal, and nothing is sent again", async () => {
  const lost = () => {
    throw new Error("socket hang up")
  }
  for (const [answer, problem] of [
    [() => reply({ message: "Internal server error" }, 500), /no clear answer: 500/],
    [() => reply(undefined, 502), /no clear answer: 502/],
    [lost, /socket hang up/],
  ]) {
    const { act, log, seen } = stage({ [CHAT]: answer })
    await assert.rejects(act(), problem)
    assert.equal(count(log, CHAT), 1)
    assert.equal(log.at(-1), "stop")
    assert.equal(existsSync(seen.directory), false)
  }
})

test("a run that Home ends also stops an unfinished setup", async () => {
  const killed = []
  const { act, seen } = stage(
    {},
    {
      async pair() {
        process.listeners("exit").at(-1)() // what process.exit runs
        assert.equal(seen.signal.aborted, true)
        assert.equal(existsSync(seen.directory), false)
        throw new Error("ended")
      },
      kill: () => killed.push("companion"),
    }
  )
  await assert.rejects(act(), /^Error: ended$/)
  assert.deepEqual(killed, ["companion"])
})

test("reports work that happened in spite of a refusal", async () => {
  const { act } = stage({
    [CHAT]: async ({ model }) => {
      await complete(model)
      return pause()
    },
  })
  await assert.rejects(act(), /worked on a refused job/)
})

test("refuses everything but a synthetic person on a local stack", async () => {
  const { act, log, owner } = stage()
  const cases = [
    [{ api: "https://api.deltatronix.io" }, /127\.0\.0\.1/],
    [{ api: "http://127.0.0.1:4010@example.com" }, /127\.0\.0\.1/],
    [{ api: "http://localhost:4010" }, /127\.0\.0\.1/],
    [{ owner: { ...owner, email: "person@example.com" } }, /example\.invalid/],
    [{ owner: { ...owner, companyId: "c1", key: "c:c1" } }, /own workspace/],
    [{ owner: { ...owner, send: undefined } }, /no signed-in session/],
    [{ checkout: tmpdir() }, /holds this driver/],
    [{ checkout: undefined }, /holds this driver/],
  ]
  for (const [change, reason] of cases) await assert.rejects(act(change), reason)
  await assert.rejects(meteredAction({}), /Refused before starting/)
  assert.deepEqual(log, [], "a refused run already did something")
})

test("refuses a Backend that runs paired jobs without a debit", async () => {
  for (const answer of [
    reply({ transport: "legacy" }),
    reply({ message: "Not Found" }, 404),
  ]) {
    const { act, log } = stage({ [READY]: () => answer })
    await assert.rejects(act(), /does not lease paired jobs/)
    assert.deepEqual(log, [READY])
  }
})

test("a job that failed or ran twice is no evidence", async () => {
  const ended = (change) => ({
    [JOB]: async ({ model }) =>
      reply({
        ...{ id: "job-1", status: "DONE", agentId: "device-1" },
        lease: { phase: "closed", attempt: 1 },
        result: await complete(model),
        ...change,
      }),
  })
  const failed = { status: "FAILED", error: "COMPUTE_RUN_LIMIT" }
  await assert.rejects(stage(ended(failed)).act(), /COMPUTE_RUN_LIMIT/)
  for (const change of [
    { lease: { phase: "closed", attempt: 2 } },
    { lease: undefined },
    { agentId: "device-2" },
    { result: joint.answer },
  ])
    await assert.rejects(stage(ended(change)).act(), /not one leased run/)
})

test("cancels a job it cannot follow, then stops the companion", async () => {
  const { act, log, seen } = stage({ [JOB]: () => reply({}, 500) })
  await assert.rejects(act(), /The job was refused: 500/)
  assert.deepEqual(log.slice(-2), [CANCEL, "stop"])
  assert.equal(existsSync(seen.directory), false)
})

test("a companion that stopped by itself ends the run", async () => {
  const check = () => {
    throw new Error("The companion stopped by itself")
  }
  const { act, log } = stage({}, { check })
  await assert.rejects(act(), /stopped by itself/)
  assert.equal(count(log, CHAT), 0)
})

test("a failed cleanup fails a finished job, and the rest is still released", async () => {
  const stop = async () => {
    throw new Error("still running")
  }
  const { act, seen } = stage({}, { stop })
  await assert.rejects(act(), /still running/)
  assert.equal(existsSync(seen.directory), false)
  await assert.rejects(complete(seen.model))
})

test("the model stand-in passes the tool check and counts only jobs", async () => {
  const model = await openModel("one-answer")
  try {
    assert.match(model.url, /^http:\/\/127\.0\.0\.1:\d+\/v1$/)
    const models = await (await fetch(`${model.url}/models`)).json()
    assert.deepEqual(models, { data: [{ id: joint.request.model }] })
    const probe = { tools: [{ function: { name: "dtx_probe" } }] }
    assert.deepEqual(await complete(model.url, probe), joint.probe)
    assert.equal(model.jobs(), 0)
    const { choices } = await complete(model.url)
    assert.equal(choices[0].message.content, "one-answer")
    assert.equal(model.jobs(), 1)
    // Without this path the companion does not take it for Ollama.
    const version = await fetch(new URL("/api/version", model.url))
    assert.equal(version.status, 404)
  } finally {
    await model.close()
  }
})

const posix = { skip: process.platform === "win32" && "needs a POSIX host" }

test("the companion gets its own profile and nothing of the operator", posix, async () => {
  const directory = mkdtempSync(join(tmpdir(), "dtx-joint-agent-test-"))
  const at = (name) => join(directory, name)
  const read = (name) => JSON.parse(readFileSync(at(name), "utf8"))
  const program = (body) => `#!${process.execPath}
const fs = require("node:fs")
const [command, ...args] = process.argv.slice(2)
const { __CF_USER_TEXT_ENCODING, ...env } = process.env
const record = (name, more) => {
  const file = ${JSON.stringify(directory)} + "/" + name
  fs.writeFileSync(file + ".part", JSON.stringify({ args, env, ...more }))
  fs.renameSync(file + ".part", file)
}
${body}`
  const companion = program(`
if (command === "pair") {
  record("pair.json", { code: fs.readFileSync(0, "utf8") })
  fs.writeFileSync(env.DTX_AGENT_CONFIG_DIR + "/config.json", '{"agentId":"device-1"}')
} else {
  process.on("SIGTERM", () => process.exit(0))
  setInterval(() => {}, 1000)
  record("run.json", { command })
}`)
  const go = program(`
if (command === "env") console.log("/modules")
else {
  record("build.json", {})
  const file = args[args.indexOf("-o") + 1]
  fs.writeFileSync(file, ${JSON.stringify(companion)}, { mode: 0o700 })
}`)
  writeFileSync(at("go"), go)
  chmodSync(at("go"), 0o700)
  const before = { ...process.env }
  Object.assign(process.env, {
    PATH: directory,
    HTTPS_PROXY: "http://proxy.example.invalid:3128",
    OPERATOR_SECRET: "private",
  })
  let client
  try {
    const model = "http://127.0.0.1:4011/v1"
    client = await openClient({ api: API, directory, model })
    const build = read("build.json")
    assert.equal(build.env.GOPROXY, "off")
    assert.equal(build.env.GOMODCACHE, "/modules")
    assert.equal(build.env.OPERATOR_SECRET, undefined)
    assert.ok(build.args.includes("-mod=readonly"))

    assert.equal(await client.pair("ABCD2345"), "device-1")
    const pair = read("pair.json")
    assert.equal(pair.code, "ABCD2345")
    assert.deepEqual(pair.args, ["--code-stdin", "--api", API])
    const settings = join(at("config"), "llm.txt")
    assert.match(readFileSync(settings, "utf8"), /^backend_url=http:\/\/127\.0\.0\.1:4011\/v1$/m)
    assert.equal(statSync(at("config")).mode & 0o077, 0)

    await client.start()
    for (let tries = 0; !existsSync(at("run.json")) && tries < 200; tries++)
      await delay(50)
    const { command, args, env } = read("run.json")
    assert.deepEqual([command, ...args], ["run", "--headless", "--no-update"])
    assert.deepEqual(env, {
      HOME: at("home"),
      TMPDIR: at("tmp"),
      PATH: at("no-programs"),
      DTX_AGENT_CONFIG_DIR: at("config"),
      DTX_AGENT_NO_UPDATE: "1",
      HTTP_PROXY: "http://127.0.0.1:9",
      HTTPS_PROXY: "http://127.0.0.1:9",
    })
    client.check()
    await client.stop()
    assert.throws(() => client.check(), /stopped by itself/)
  } finally {
    client?.kill()
    for (const name of ["HTTPS_PROXY", "OPERATOR_SECRET"])
      if (before[name] === undefined) delete process.env[name]
    Object.assign(process.env, before)
    rmSync(directory, { recursive: true, force: true })
  }
})

test("a build that still runs is killed when the run ends", posix, async () => {
  const directory = mkdtempSync(join(tmpdir(), "dtx-joint-agent-test-"))
  const file = join(directory, "build.pid")
  const go = `#!${process.execPath}
const fs = require("node:fs")
if (process.argv[2] === "env") console.log("/modules")
else {
  const file = ${JSON.stringify(file)}
  fs.writeFileSync(file + ".part", String(process.pid))
  fs.renameSync(file + ".part", file)
  setInterval(() => {}, 1000)
}`
  writeFileSync(join(directory, "go"), go, { mode: 0o700 })
  const until = async (check) => {
    for (let tries = 0; !check() && tries < 200; tries++) await delay(50)
    assert.ok(check())
  }
  let pid
  const gone = () => {
    try {
      return !process.kill(pid, 0)
    } catch (error) {
      return error.code === "ESRCH"
    }
  }
  const { PATH } = process.env
  process.env.PATH = directory
  const ending = new AbortController()
  try {
    const model = "http://127.0.0.1:4011/v1"
    const { signal } = ending
    const opening = openClient({ api: API, directory, model, signal })
    const refused = assert.rejects(opening, /^Error: The offline build failed:/)
    await until(() => existsSync(file))
    pid = Number(readFileSync(file, "utf8"))
    ending.abort()
    await refused
    await until(gone)
  } finally {
    ending.abort()
    process.env.PATH = PATH
    rmSync(directory, { recursive: true, force: true })
  }
})

test("a missing toolchain is named before anything is paired", posix, async () => {
  const directory = mkdtempSync(join(tmpdir(), "dtx-joint-agent-test-"))
  const { PATH } = process.env
  process.env.PATH = directory
  try {
    const model = "http://127.0.0.1:4011/v1"
    await assert.rejects(openClient({ api: API, directory, model }), /^Error: Go failed:/)
  } finally {
    process.env.PATH = PATH
    rmSync(directory, { recursive: true, force: true })
  }
})
