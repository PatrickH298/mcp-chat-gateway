# Security policy

This repository holds mcp-chat-gateway, which gives a chat app's model tools
from MCP servers, and its container image. A weakness in it can let the model
use a tool that its configuration does not allow.

## Reporting a vulnerability

Please report privately, through GitHub: the repository's **Security** tab,
then **Report a vulnerability**. Do not open a public issue or pull request for
a security problem.

Useful details: the request, the configuration, and what happens that should
not.

## Scope

- In scope: the program, the image (`Dockerfile`), the examples and CI in this
  repository.
- Out of scope: that everyone who may chat may use the tools allowed
  (README.md, "Before you use it"), and vulnerabilities in the app, the model's
  server, an MCP server or Go; report those to their projects.
