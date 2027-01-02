# Changes

## 0.3.1

- Agents answer more reliably, in more AI apps.

## 0.3.0

- The Hatchling knows the address to send to, so `Endpoint` can be left out.
- Records always go out over `https://`: it is added when the address you give has none, and `http://` becomes `https://`. Only a stand-in on the same computer (`localhost`) is still reached over `http://`.
- An address that cannot be used is mentioned once in the server's log. What you gave is never repeated there.
- With `AllowAppSwitches`, while "Likes", "Reasons for calls", "What is missing" or "Feedback" is on in the app, your server's introduction (`instructions`) also has a short text that asks agents for it, after your own opening lines. Many AI apps load a tool only when they need it, and their agents then left these inputs empty. Your own text is not changed.
- The question whether an agent likes your server has new words: a first impression is enough, and the last answer counts.
- The key is never sent along to another address, also when a redirect asks for it.

## 0.2.1

- `Flush` can be called while calls are being served, and it stops waiting when its context ends.
- The outcome of a call is now also recorded when your server packs its answers with gzip or deflate itself.
- Word that your server sends ahead of its answer, such as "early hints", no longer changes how the answer is handled.
- What waits to be looked at now also has a limit in size (32 MB), so a rush of large answers cannot fill your server's memory. Calls past that are not recorded.
- An email address, a phone number or a card number is now also recognised when it is written with full-width letters, Arabic digits, other kinds of dashes or characters nobody sees. Bank account numbers are left out too.
- Two servers in one program that use the same key follow the strictest settings of the two: what one of them never sends (`NeverSendValues`, `NeverSendRealIDs`, `NeverSendAddress`) is not sent for the other either.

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
