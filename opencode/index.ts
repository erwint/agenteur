// The agenteur plugin for opencode 2.x, installed with
//   opencode plugin add 'git+https://github.com/erwint/agenteur.git'
// It registers the agenteur MCP server and the agenteur skills. The server
// delivers events itself, through the opencode service's HTTP API.
//
// It imports nothing from @opencode/plugin: Plugin.define returns its argument,
// and the branded skill fields are plain strings at run time, so the package
// needs no dependencies.
import { readdir, readFile } from "node:fs/promises";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = dirname(dirname(fileURLToPath(import.meta.url)));

// The frontmatter fields the skills use, each on one line.
function frontmatter(text: string) {
  const match = /^---\n([\s\S]*?)\n---\n?/.exec(text);
  const fields: Record<string, string> = {};
  for (const line of match?.[1].split("\n") ?? []) {
    const field = /^([\w-]+):\s*(.*)$/.exec(line);
    if (field) fields[field[1]] = field[2].replace(/^"(.*)"$/, "$1");
  }
  return { fields, body: match ? text.slice(match[0].length) : text };
}

async function skills() {
  const dir = join(root, "skills");
  const names = await readdir(dir);
  const found = await Promise.all(
    names.map(async (name) => {
      const path = join(dir, name, "SKILL.md");
      const text = await readFile(path, "utf8").catch(() => undefined);
      if (text === undefined) return undefined;
      const { fields, body } = frontmatter(text);
      const id = `agenteur-${fields.name ?? name}`;
      return { id, name: id, description: fields.description, autoinvoke: true, path, content: body };
    }),
  );
  return found.filter((skill) => skill !== undefined);
}

export default {
  id: "agenteur",
  async setup(ctx: any) {
    await ctx.mcp.transform((editor: any) => {
      // A server the user configured by hand takes precedence.
      if (editor.get("agenteur")) return;
      editor.set("agenteur", {
        type: "local",
        // run.sh installs and updates the agenteur binary shared with the
        // Claude Code, Codex and pi plugins.
        command: ["sh", join(root, "scripts", "run.sh")],
        // opencode sets nothing that tells an MCP server which client runs it.
        environment: { AGENTEUR_HOST: "opencode" },
        // Code Mode hides the tools behind a search the model must think of.
        codemode: false,
      });
    });
    const found = await skills();
    await ctx.skill.transform((editor: any) => {
      for (const skill of found) if (!editor.get(skill.id)) editor.add(skill);
    });
  },
};
