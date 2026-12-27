# Changes

## 0.2.0

- `TrackStdio`, for a server that is not reached over HTTP, such as one over standard input and output.
- `AllowAppSwitches` allows the switches in the app that add an input or a tool: likes, reasons for calls, AI model name, what is missing and feedback.
- `Identify(ctx, ...)`, to say who a call is for from inside a tool, where the MCP package hands the request's context on.
- The inputs of a tool are sent in the order the server's own list has them.

## 0.1.0

The first version.

- The one line, `Track`, for any Go MCP server that is reached over HTTP: the official MCP package, mcp-go, or a server you wrote yourself.
- The plain function, `NewRecorder`, for every other server.
- `Identify`, to say who a call is for. IDs are scrambled on the server before they are sent.
- By default no input value and nothing a tool sent back leaves the server.
