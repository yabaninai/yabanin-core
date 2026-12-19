import assert from "node:assert/strict";
import { once } from "node:events";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import {
  buildCursorCliArgs,
  classifyCursorCliError,
  cursorChildEnv,
  cursorStatusLooksLoggedIn,
  parseCursorPrintJson,
  realCursorRunner,
  spawnCaptured,
} from "./runners.ts";

test("cursor CLI args never pass an API key", () => {
  const analyze = buildCursorCliArgs("analyze", "/tmp/ws", "review auth");
  const implement = buildCursorCliArgs("implement", "/tmp/ws", "fix the bug");
  for (const args of [analyze, implement]) {
    assert.equal(args.includes("--api-key"), false);
    assert.equal(args.some((a) => a.startsWith("--api-key=")), false);
    assert.equal(args.includes("-p"), true);
    assert.equal(args.includes("--sandbox"), true);
    assert.equal(args.includes("enabled"), true);
    assert.equal(args.includes("--trust"), true);
  }
  assert.equal(analyze.includes("--mode"), true);
  assert.equal(analyze.includes("plan"), true);
  assert.equal(analyze.includes("--force"), false);
  assert.equal(implement.includes("--force"), true);
  assert.equal(implement.includes("--mode"), false);
});

test("cursor child env drops CURSOR_API_KEY so CLI uses subscription login", () => {
  const env = cursorChildEnv({ PATH: "/usr/bin", CURSOR_API_KEY: "cursor_should_not_leak", HOME: "/tmp" });
  assert.equal("CURSOR_API_KEY" in env, false);
  assert.match(String(env.PATH), /\.local\/bin/);
});

test("cursor status parser accepts CLI subscription login", () => {
  assert.equal(cursorStatusLooksLoggedIn("✓ Logged in as user@example.com"), true);
  assert.equal(cursorStatusLooksLoggedIn("Not authenticated"), false);
  assert.equal(cursorStatusLooksLoggedIn("logged out"), false);
  assert.equal(cursorStatusLooksLoggedIn("not logged in"), false);
});

test("cursor print JSON summary is extracted without secrets fields", () => {
  const stdout = [
    "noise",
    JSON.stringify({ type: "result", subtype: "success", is_error: false, result: "review ok" }),
  ].join("\n");
  assert.equal(parseCursorPrintJson(stdout), "review ok");
});

test("cursor CLI auth and quota map to stable errors", () => {
  assert.deepEqual(classifyCursorCliError("Not authenticated. Run agent login", 1), {
    error: "provider_not_authorized",
    startup: true,
  });
  assert.deepEqual(classifyCursorCliError("quota exceeded 429", 1), {
    error: "quota_exhausted",
    startup: false,
  });
});

for (const stream of ["stdout", "stderr"] as const) {
  test(`child ${stream} is truncated at 1 MiB and overflow terminates the child`, async () => {
    const out = await spawnCaptured(process.execPath, ["-e", `
      process.on("SIGTERM", () => process.${stream}.write("!!", () => process.exit(17)));
      setTimeout(() => process.exit(23), 3500);
      process.${stream}.write("é".repeat(524288) + "!");
    `], { env: {} });
    assert.deepEqual(out.truncation, { [`${stream}_bytes`]: 1048579 });
    assert.equal(out.termination_reason, "output_limit");
    assert.equal(out.code, 17);
    assert.equal(Buffer.byteLength(out[stream]), 1048576);
    assert.equal(out[stream].endsWith("!"), false);
  });
}

const termResistantChild = `
  const notify = () => process.kill(process.ppid, "SIGUSR2");
  process.on("SIGTERM", () => process.stderr.write("ignored SIGTERM", () => {
    if (process.argv[1] === "notify-timeout") notify();
  }));
  setTimeout(() => process.exit(23), 5000);
  process.stdout.write(String(process.pid));
  notify();
`;

function assertForcedExit(out: Awaited<ReturnType<typeof spawnCaptured>>, deadline: number) {
  assert.equal(out.stderr, "ignored SIGTERM");
  assert.equal(out.signal, "SIGKILL");
  assert.equal(out.code, null);
  assert.throws(() => process.kill(Number(out.stdout), 0), { code: "ESRCH" });
  assert.ok(performance.now() < deadline, "shutdown exceeded deadline");
}

test("timeout escalates SIGTERM to SIGKILL and reaps the child", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const ready = once(process, "SIGUSR2", { signal: AbortSignal.timeout(4000) });
  const pending = spawnCaptured(process.execPath, ["-e", termResistantChild, "notify-timeout"], {
    env: {},
    timeoutMs: 1000,
  });
  await ready;
  const started = performance.now();
  const termHandled = once(process, "SIGUSR2", { signal: AbortSignal.timeout(1000) });
  t.mock.timers.tick(1000);
  await termHandled;
  t.mock.timers.tick(250);
  const out = await pending;
  assert.equal(out.termination_reason, "timeout");
  assertForcedExit(out, started + 1500);
});

test("abort escalates SIGTERM to SIGKILL and reaps the child", async () => {
  const controller = new AbortController();
  const ready = once(process, "SIGUSR2", { signal: AbortSignal.timeout(2500) });
  const pending = spawnCaptured(process.execPath, ["-e", termResistantChild], {
    env: {},
    signal: controller.signal,
  });
  await ready;
  const started = performance.now();
  controller.abort();
  const out = await pending;
  assert.equal(out.termination_reason, "abort");
  assertForcedExit(out, started + 1000);
});

test("normal child keeps its output and result shape", async () => {
  const out = await spawnCaptured(process.execPath, ["-e", `
    process.stdout.write("é".repeat(524288));
    process.stderr.write("normal stderr");
  `], { env: {}, timeoutMs: 2500 });
  const { stdout, ...rest } = out;
  assert.deepEqual(rest, { code: 0, signal: null, stderr: "normal stderr" });
  assert.ok(stdout === "é".repeat(524288), "stdout changed at the exact byte limit");
});

test("capture preserves spawn errors", async () => {
  const bin = new URL("./missing-capture-test-command", import.meta.url).pathname;
  const out = await spawnCaptured(bin, [], { env: {}, timeoutMs: 2500 });
  const { error, ...result } = out;
  assert.equal(error?.code, "ENOENT");
  assert.deepEqual(result, { started: false, code: null, signal: null, stdout: "", stderr: "" });
});

test("capture does not spawn if already aborted", async () => {
  const out = await spawnCaptured("/dev/null/missing-command", [], { env: {}, signal: AbortSignal.abort() });
  assert.deepEqual(out, { started: false, code: null, signal: null, stdout: "", stderr: "", termination_reason: "abort" });
});

for (const [name, script, permissions, error] of [
  ["missing interpreter", "#!./missing-interpreter\n", 0o700, "provider_not_authorized"],
  ["invalid interpreter path", "#!/dev/null/missing-interpreter\n", 0o700, "executor_error"],
  ["permission denied", "", 0o600, "executor_error"],
] as const) {
  test(`implement spawn error (${name}) reports that the child never started`, async (t) => {
    const workspace = await mkdtemp(join(tmpdir(), "cursor-spawn-error-"));
    t.after(() => rm(workspace, { recursive: true, force: true }));
    const agent = join(workspace, "agent");
    await writeFile(agent, script, { mode: permissions });
    useCursorAgent(t, agent);
    const runner = await realCursorRunner();
    const out = await runner.run({ provider: "cursor", task: "write", mode: "implement", workspace }, new AbortController().signal);
    assert.deepEqual(out, {
      status: "error", executor: "cursor", summary: "", changed_files: [], error, write_state: "not_started",
    });
  });
}

function useCursorAgent(t: TestContext, agent: string) {
  const previous = process.env.YABANIN_CURSOR_AGENT;
  process.env.YABANIN_CURSOR_AGENT = agent;
  t.after(() => {
    if (previous === undefined) delete process.env.YABANIN_CURSOR_AGENT;
    else process.env.YABANIN_CURSOR_AGENT = previous;
  });
}

test("an already aborted implement reports that the child never started", async (t) => {
  useCursorAgent(t, process.execPath);
  const runner = await realCursorRunner();
  const out = await runner.run({ provider: "cursor", task: "write", mode: "implement", workspace: process.cwd() }, AbortSignal.abort());
  assert.deepEqual(JSON.parse(JSON.stringify(out)), {
    status: "error", executor: "cursor", summary: "", changed_files: [], error: "canceled",
    termination_reason: "abort", write_state: "not_started",
  });
});
