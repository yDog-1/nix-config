import { readFileSync, readdirSync, statSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

export default function (pi: ExtensionAPI) {
  if (process.env.PI_SUBAGENT_PARENT_SESSION !== undefined) return;

  const directory = fileURLToPath(new URL("./sections/", import.meta.url));
  const sections = new Map<string, string>();
  for (const name of readdirSync(directory).sort()) {
    if (!/^[A-Za-z][A-Za-z0-9_-]*\.md$/.test(name)) continue;

    const path = join(directory, name);
    if (!statSync(path).isFile()) continue;

    const content = readFileSync(path, "utf8").trim();
    if (content) sections.set(name.slice(0, -3), content);
  }

  pi.on("before_agent_start", (event) => {
    for (const [tag, content] of sections) {
      event.systemPromptOptions.sections[tag] = content;
    }
  });
}
