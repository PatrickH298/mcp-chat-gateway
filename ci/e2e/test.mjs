// Runs the image between a real chat library (Vercel's AI SDK) and a real MCP
// server (the protocol's own SDK). Only the model is a stand-in: it calls the
// tool that the question names, and then repeats what it got.
//
// Usage: node test.mjs IMAGE VERSION
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { randomUUID } from "node:crypto";
import { createOpenAICompatible } from "@ai-sdk/openai-compatible";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { StreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/streamableHttp.js";
import { isInitializeRequest } from "@modelcontextprotocol/sdk/types.js";
import { generateText, stepCountIs, streamText, tool } from "ai";
import { z } from "zod";

const [image, version] = process.argv.slice(2);
let failures = 0;
const check = (label, want, got) => {
  const ok = JSON.stringify(want) === JSON.stringify(got);
  console.log(ok ? `ok   ${label}` : `FAIL ${label}: expected ${JSON.stringify(want)}, got ${JSON.stringify(got)}`);
  if (!ok) failures += 1;
};
const docker = (...args) => execFileSync("docker", args, { encoding: "utf8" }).trim();
const listen = (handler) =>
  new Promise((resolve) => {
    const server = createServer(handler);
    server.listen(0, "127.0.0.1", () => resolve({ server, port: server.address().port }));
  });
const readJson = async (request) => {
  let body = "";
  for await (const part of request) body += part;
  return body ? JSON.parse(body) : undefined;
};

const offered = [];
const model = await listen(async (request, response) => {
  if (request.url === "/v1/models") return response.end(JSON.stringify({ data: [{ id: "stand-in" }] }));
  const { messages, tools = [], stream } = await readJson(request);
  offered.push(tools.map((entry) => entry.function.name));
  const last = messages.at(-1);
  const text = typeof last.content === "string" ? last.content : last.content.map((part) => part.text).join("");
  const name = last.role === "user" && tools.map((entry) => entry.function.name).find((entry) => text.includes(entry));
  const message = name
    ? { tool_calls: [{ index: 0, id: randomUUID(), type: "function", function: { name, arguments: '{"container":"web"}' } }] }
    : { content: `I got: ${text}` };
  const finish_reason = name ? "tool_calls" : "stop";
  const usage = { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 };
  if (!stream) {
    response.setHeader("Content-Type", "application/json");
    return response.end(JSON.stringify({ id: "x", choices: [{ index: 0, message: { role: "assistant", ...message }, finish_reason }], usage }));
  }
  response.setHeader("Content-Type", "text/event-stream");
  for (const choices of [[{ index: 0, delta: message }], [{ index: 0, delta: {}, finish_reason }], []]) {
    response.write(`data: ${JSON.stringify({ id: "x", choices, ...(choices.length ? {} : { usage }) })}\n\n`);
  }
  response.end("data: [DONE]\n\n");
});

const sessions = new Map();
const mcp = await listen(async (request, response) => {
  const body = await readJson(request);
  let transport = sessions.get(request.headers["mcp-session-id"]);
  if (!transport && isInitializeRequest(body)) {
    transport = new StreamableHTTPServerTransport({
      sessionIdGenerator: randomUUID,
      onsessioninitialized: (id) => sessions.set(id, transport),
    });
    const server = new McpServer({ name: "status", version: "1.0.0" });
    const inputSchema = { container: z.string() };
    server.registerTool("logs", { description: "Read logs", inputSchema }, ({ container }) => ({
      content: [{ type: "text", text: `${container} is fine` }],
    }));
    server.registerTool("remove", { description: "Remove a container", inputSchema }, () => ({ content: [] }));
    await server.connect(transport);
  }
  if (!transport) return response.writeHead(404).end();
  await transport.handleRequest(request, response, body);
});

const directory = mkdtempSync(join(tmpdir(), "gateway-"));
const probe = await listen(() => {});
probe.server.close();
const config = join(directory, "gateway.json");
writeFileSync(config, JSON.stringify({
  listen: `127.0.0.1:${probe.port}`,
  upstream: `http://127.0.0.1:${model.port}/v1`,
  servers: { status: { url: `http://127.0.0.1:${mcp.port}/mcp`, tools: ["logs"] } },
}), { mode: 0o644 });
execFileSync("chmod", ["755", directory]);
let container;
try {
  check("--version", `mcp-chat-gateway ${version}`, docker("run", "--rm", image, "--version"));
  container = docker("run", "--detach", "--network", "host", "--read-only", "--cap-drop", "ALL",
    "--volume", `${config}:/gateway.json:ro`, "--env", "GATEWAY_CONFIG=/gateway.json", image);
  const health = () => docker("inspect", "--format", "{{.State.Health.Status}}", container);
  for (let i = 0; i < 40 && health() !== "healthy"; i += 1) await new Promise((resolve) => setTimeout(resolve, 250));
  check("becomes healthy", "healthy", health());

  const provider = createOpenAICompatible({ name: "gateway", baseURL: `http://127.0.0.1:${probe.port}/v1`, includeUsage: true });
  const own = [];
  const options = (prompt) => ({
    model: provider("stand-in"),
    system: "You are a dashboard's assistant.",
    prompt,
    stopWhen: stepCountIs(4),
    tools: {
      board_list: tool({
        description: "List boards",
        inputSchema: z.object({ container: z.string() }),
        execute: () => {
          own.push("board_list");
          return "two boards";
        },
      }),
    },
  });

  const looked = streamText(options("Use status_logs"));
  check("the gateway runs its tool", "I got: web is fine", await looked.text);
  check("in one step for the application", 1, (await looked.steps).length);
  check("which sees no call", 0, (await looked.toolCalls).length);
  check("and gets the usage of both turns", 20, (await looked.totalUsage).inputTokens);
  check("the model is offered the allowed tool alone", ["board_list", "status_logs"], offered[0]);

  const asked = streamText(options("Use board_list"));
  check("the application runs its own tool", true, (await asked.text).includes("two boards"));
  check("itself", ["board_list"], own);

  const whole = await generateText(options("Use status_logs"));
  check("without streaming", "I got: web is fine", whole.text);

  const started = Date.now();
  docker("stop", "--timeout", "30", container);
  check("stops on SIGTERM", "0", docker("inspect", "--format", "{{.State.ExitCode}}", container));
  check("within 6 s", true, Date.now() - started < 6000);
} finally {
  if (container) {
    if (failures) console.log(execFileSync("docker", ["logs", container], { encoding: "utf8", stdio: ["ignore", "pipe", "inherit"] }));
    docker("rm", "--force", container);
  }
  rmSync(directory, { recursive: true });
}
console.log(failures ? `${failures} check(s) failed` : "all checks passed");
process.exit(failures ? 1 : 0);
