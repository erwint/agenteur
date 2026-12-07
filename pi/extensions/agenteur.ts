import { spawn, type ChildProcess } from "node:child_process";
import { dirname, join } from "node:path";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

// agenteur lets pi coordinate with Claude Code, Codex and opencode agents
// through a shared session. pi's built-in MCP support runs the agenteur server,
// but an MCP server cannot put anything into the conversation, so this
// extension supplies what it cannot:
//
//  - It registers the server with this session's ID (AGENTEUR_PI_SESSION),
//    which join_session records for the agent, and with direct exposure, so
//    the model sees the tools without codemode.
//  - It runs `agenteur watch` for the session. watch claims the agent's events
//    (messages, task assignments and outcomes, agents joining or leaving) and
//    prints one line each. Every line goes to the session as a custom message
//    that starts a turn when pi is idle and is steered in when it is busy.
//
// A resumed session keeps its ID, so its agent receives events again as soon
// as the session starts, without joining again.

const root = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const launcher = join(root, "scripts", "run.sh");

export default function (pi: ExtensionAPI) {
  let watcher: ChildProcess | undefined;
  let stopped = true;

  function deliver(lines: string[]): void {
    if (stopped || lines.length === 0) return;
    try {
      pi.sendMessage(
        { customType: "agenteur", content: lines.join("\n"), display: true },
        { triggerTurn: true, deliverAs: "steer" },
      );
    } catch {
      // The session is being replaced; the next one starts its own watch.
    }
  }

  function watch(session: string, delay: number): void {
    if (stopped) return;
    const child = spawn("sh", [launcher, "watch"], {
      env: { ...process.env, AGENTEUR_PI_SESSION: session },
      stdio: ["ignore", "pipe", "ignore"],
    });
    watcher = child;
    // Events that arrive together go out as one message.
    let batch: string[] = [];
    let timer: NodeJS.Timeout | undefined;
    createInterface({ input: child.stdout! }).on("line", (line) => {
      if (!line.startsWith("agenteur ")) return;
      batch.push(line);
      timer ??= setTimeout(() => {
        const lines = batch;
        batch = [];
        timer = undefined;
        deliver(lines);
      }, 200);
    });
    child.on("error", () => {});
    // watch only exits on failure, as when the binary is being replaced or
    // cannot be installed: start it again, backing off.
    child.on("exit", () => {
      if (watcher !== child || stopped) return;
      watcher = undefined;
      setTimeout(() => watch(session, Math.min(delay * 2, 60_000)), delay);
    });
  }

  pi.on("session_start", async (_event, ctx) => {
    const session = ctx.sessionManager.getSessionId();
    pi.registerMcpServer("agenteur", {
      command: "sh",
      args: [launcher],
      env: { AGENTEUR_PI_SESSION: session },
      exposure: "direct",
      description: "Coordinate with other coding agents (Claude Code, Codex, opencode, pi): shared sessions, messages, tasks and file leases",
    });
    stopped = false;
    watch(session, 1000);
  });

  pi.on("session_shutdown", async () => {
    stopped = true;
    watcher?.kill();
    watcher = undefined;
  });
}
