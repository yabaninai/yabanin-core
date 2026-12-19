import { appendFile, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { realCursorRunner } from "../../../services/subscription-bridge/src/runners.ts";
import { createBridge } from "../../../services/subscription-bridge/src/server.ts";

const [root, scenario] = process.argv.slice(2);
const agent = join(root, "local-agent.cjs");
await writeFile(agent, `#!${process.execPath}
const { writeFileSync } = require("node:fs");
const task = process.argv.at(-1);
if (task === "truncate-summary") {
  process.stdout.write(JSON.stringify({ result: "a".repeat(3999) + "😀" }));
  return;
}
if (task === "fallback") {
  writeFileSync("fallback-wrote", "second executor wrote\\n");
  process.exit(0);
}
if (task !== "overflow") {
  writeFileSync("written-before-failure", "first executor wrote\\n");
  process.stderr.write("not authenticated", () => process.exit(17));
  return;
}
writeFileSync("written-before-overflow", "first executor wrote\\n");
process.on("SIGTERM", () => {});
setTimeout(() => process.exit(23), 5000);
process.stdout.write("child-output-canary".padEnd(1048576, "x"), () => {
  process.stderr.write("child-output-canary".padEnd(1048576, "y"), () => {
    process.stdout.write("!");
    process.stderr.write("!!");
  });
});
`, { mode: 0o700 });
process.env.YABANIN_CURSOR_AGENT = agent;
if (scenario === "spawn-error") {
  const blocked = join(root, "not-executable");
  await writeFile(blocked, "", { mode: 0o600 });
  process.env.YABANIN_CURSOR_AGENT = blocked;
}
const runner = await realCursorRunner();
const bridge = createBridge({
  host: "127.0.0.1", port: 0, launchRoot: root,
  runners: {
    codex: runner,
    cursor: {
      ...runner,
      async run(req, signal) {
        await appendFile(join(root, "fallback-ran"), "call\n");
        process.env.YABANIN_CURSOR_AGENT = agent;
        return runner.run({ ...req, task: "fallback" }, signal);
      },
    },
  },
});
const { url } = await bridge.listen();
console.log(url);
