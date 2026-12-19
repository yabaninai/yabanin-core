import { writeFile } from "node:fs/promises";
import { join } from "node:path";
import { realCursorRunner } from "../../../services/subscription-bridge/src/runners.ts";
import { createBridge } from "../../../services/subscription-bridge/src/server.ts";

const root = process.argv[2];
const agent = join(root, "overflow-agent.cjs");
await writeFile(agent, `#!${process.execPath}
const { existsSync, writeFileSync } = require("node:fs");
if (existsSync("written-before-overflow")) {
  writeFileSync("fallback-ran", "second executor ran\\n");
  process.exit(0);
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
const runner = await realCursorRunner();
const bridge = createBridge({
  host: "127.0.0.1", port: 0, launchRoot: root,
  runners: { codex: runner, cursor: runner },
});
const { url } = await bridge.listen();
console.log(url);
