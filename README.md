# mcp-chat-gateway

Adds [MCP](https://modelcontextprotocol.io) tools to any app that uses an
OpenAI-compatible chat API, while the app keeps its own tools.

Some chat apps bring tools of their own but cannot connect to MCP servers. This
gateway stands between such an app and its model:

1. The app sends a chat, with its own tools, to the gateway instead of the model.
2. The gateway adds the tools you allow from your MCP servers and asks the model.
3. When the model calls one of those, the gateway runs it, gives the model the
   result and lets it go on. The app sees only a longer answer.
4. When the model calls one of the app's tools, the gateway passes the call on.
   The app runs it as always, with its own permissions and approvals.

## Before you use it

**Whoever may chat may use every tool here.** The gateway does not know who
asks, and the app does not know of these tools, so it cannot ask anyone to
approve them. Allow tools that only read, and nothing that some of the app's
users should not see.

**What a tool returns goes to the model.** Text in it can try to give the model
instructions, and the model has the app's tools too.

The gateway has no sign-in. Put it on a network that only the app joins.

## Setup

[`compose.example.yaml`](compose.example.yaml) runs it with this
configuration, a JSON file that `GATEWAY_CONFIG` names:

```json
{
  "upstream": "http://llama:8080/v1",
  "instructions": "Tools whose names start with status_ look at the server's containers.",
  "servers": {
    "status": {
      "url": "http://status:8080/mcp",
      "tools": ["services", "logs"]
    }
  }
}
```

To let the app's users choose among some of the server's models only, and to set
a field in every request:

```json
{
  "upstream": "https://api.example.com/v1",
  "models": ["fast-model", "able-model"],
  "request": {"safety_level": "high"}
}
```

In the app, set the address of the model to `http://mcp-chat-gateway:8080/v1`.
The app's API key, if it has one, goes on to the model's server.

| Setting | Default | |
|---------|---------|-|
| `upstream` | none, required | the model's server, up to and with `/v1` |
| `models` | all | the only models the app may use, by their exact names |
| `request` | none | fields set in every request, over what the app sends there |
| `servers` | none | the MCP servers, by a name of letters, digits and dashes |
| `servers.*.url` | none, required | its address, for MCP's Streamable HTTP |
| `servers.*.tools` | none, required | the tools the model may use. No others reach it |
| `servers.*.token_file` | none | a file with a bearer token for the server |
| `instructions` | none | text added to the app's system message |
| `max_rounds` | `6` | how many times it runs tools for one request |
| `budget_seconds` | `120` | after this long, it runs no more tools for the request |
| `tool_seconds` | `30` | how long one tool may take |
| `max_result_chars` | `24000` | longer results are cut |
| `listen` | `:8080` | the address to serve on |

It does not start with a setting that is wrong or unknown. The model sees the
tool `logs` of the server `status` as `status_logs`. A few tools work better
than many, above all with a small model.

## How it behaves

- It answers `POST /v1/chat/completions`, streamed or not, and
  `GET /v1/models`. Settings of a request that it does not know go on to the
  model.
- With `models`, the list has only those that the server has too, in your order,
  and a request for any other gets a `403`.
- After the last round or the budget, the model has to answer with what it has.
- When the app sets `tool_choice` to anything but `auto`, the gateway adds
  nothing: the app wants a tool of its own, or none.
- It asks the model for one call at a time. If a model still calls both kinds
  at once, the app's calls go through and the gateway's are left out.
- An app does not get to see what the gateway looked up, so a later question can
  make the model look it up again.
- A request that has a tool with the name of one of the gateway's is refused.
- An MCP server that does not answer only takes its own tools away. A tool that
  fails tells the model so.
- The log says which tools ran and how long they took, never what was asked or
  found.

`/healthz` answers `200` while the gateway runs, also without the model. The
image's health check uses it.

## Image

`ghcr.io/patrickh298/mcp-chat-gateway`, for `linux/amd64` and `linux/arm64`. It
holds one static program and the public certificate authorities, and needs no
root, no capabilities and no place to write.

| Tag | Tracks |
|-----|--------|
| `1.2.3` | that version |
| `1.2` | the newest `1.2.x` |
| `latest` | the newest version |

[CI](.github/workflows/ci.yml) builds and publishes it on every merge to
`main`, so also for each merged dependency update, and every Monday. A build
with nothing new in it has the same digest as the one before.

## Updates

[Renovate](renovate.json) proposes every dependency update as a pull request
for review; nothing merges itself. The program uses only Go's standard library,
so what can change the image is the Go release. The rest is for CI and the
image's test.

## Versions

Versions follow [semver](https://semver.org), and are set in one place,
[`version.go`](version.go).

- A change to the program needs the next version: MAJOR if existing settings
  stop working, MINOR for something new, PATCH for a fix. The **Image** check
  fails without it. The merge publishes the image, a `vX.Y.Z` tag and a GitHub
  release.
- A dependency update needs none. It publishes the same version again, with a
  new digest.

## Development

```sh
go test -race ./...
```

```sh
docker build -t mcp-chat-gateway:dev . && npm ci --prefix ci/e2e --ignore-scripts
```

```sh
node ci/e2e/test.mjs mcp-chat-gateway:dev 0.2.0
```

The last runs the image between Vercel's AI SDK, a common chat library, and a
server made with MCP's own SDK. Only the model is a stand-in.
