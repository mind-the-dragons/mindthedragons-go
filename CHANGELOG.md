# Changes

## 0.1.0

The first version.

- The one line, `Track`, for any Go MCP server that is reached over HTTP: the official MCP package, mcp-go, or a server you wrote yourself.
- The plain function, `NewRecorder`, for every other server.
- `Identify`, to say who a call is for. IDs are scrambled on the server before they are sent.
- By default no input value and nothing a tool sent back leaves the server.
- Not in yet: the switches in the app that add an input or a tool to a server.
