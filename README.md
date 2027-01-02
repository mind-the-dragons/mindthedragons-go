# Mind the Dragons Hatchling for Go

[Mind the Dragons](https://mindthedragons.com) shows the owner of an MCP server how AI apps use its tools: which tools are called, how often a call is rejected or fails, which input was not valid, and which AI apps the calls come from.

The Hatchling is the part that runs on your server. It is one line in your code and has no dependencies.

- **It never slows or breaks a tool call.** It looks at each call after the answer has gone out, on a goroutine of its own.
- **It sends no input values and nothing a tool sent back**, unless you turn that on yourself.
- **With no key it does nothing.**

## Install

```sh
go get github.com/mind-the-dragons/mindthedragons-go
```

Your server's key comes from Mind the Dragons when you add your server. That is all the Hatchling needs: it knows the address to send to. Keep the key in a secret named `MINDTHEDRAGONS_KEY`. Never write it into your code.

## The one line

`Track` wraps the HTTP handler of your MCP server and hands back a handler that behaves exactly like it. It works with any Go MCP server that is reached over HTTP, whichever package it is made with. Your server's own code does not change.

**The official MCP package** (`github.com/modelcontextprotocol/go-sdk`):

```go
import "github.com/mind-the-dragons/mindthedragons-go"

handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)

http.Handle("/mcp", mindthedragons.Track(handler, mindthedragons.Options{
	Key:      os.Getenv("MINDTHEDRAGONS_KEY"),
}))
```

**mcp-go** (`github.com/mark3labs/mcp-go`):

```go
http.Handle("/mcp", mindthedragons.Track(server.NewStreamableHTTPServer(s), mindthedragons.Options{
	Key:      os.Getenv("MINDTHEDRAGONS_KEY"),
}))
```

**A server you wrote yourself:** wrap its `http.Handler` the same way.

Wrap the MCP handler itself, inside your own sign-in middleware. Wrap a handler once, never twice: otherwise every call is recorded twice.

**A server that is not reached over HTTP**, such as one that runs over standard input and output. `TrackStdio` wraps the reader and the writer and hands back a pair that behaves exactly like them:

```go
in, out := mindthedragons.TrackStdio(os.Stdin, os.Stdout, mindthedragons.Options{
	Key:      os.Getenv("MINDTHEDRAGONS_KEY"),
})

// The official MCP package:
err := server.Run(ctx, &mcp.IOTransport{Reader: in, Writer: out})

// mcp-go:
err := server.NewStdioServer(s).Listen(ctx, in, out)

// Before the program ends, send what still waits in memory.
mindthedragons.Flush(context.Background())
```

**Anything else:** see [The plain function](#the-plain-function).

## What it works out by itself

From each request and answer as they pass through:

1. Which tool was called, how long it took and how it ended.
2. The tool definitions, from your server's own answer to `tools/list`. You can also pass them in with `Tools`.
3. For a rejected call, which input was not valid and why. Only the name of the input is sent, never its value or the server's message.
4. Whether a call started a long job and answered "still working". See [Long jobs](#long-jobs).
5. Which AI app made the call, when the app says so.

## How it adds no waiting

1. While your server reads the request and writes its answer, the Hatchling only keeps a copy of what goes by. The answer is passed on first.
2. Everything else happens afterwards, on a goroutine of the Hatchling's own: reading the request and the answer, working out the facts, and sending them.
3. Sending is tried twice, with 10 seconds for each try, and then given up. A batch that cannot be sent is dropped. A problem in the Hatchling never reaches your server, and a panic of your server passes through untouched.
4. On a platform that stops all work once an answer is out, call `mindthedragons.Flush(ctx)` before your function returns. It waits until everything is sent or the context ends.

## What it sends

1. **Tool call:** the time, the tool's name, a fingerprint of the tool's definition, how long the call took and how it ended. For a rejected call, the names of the inputs that were not valid with a reason for each. The reason comes from a fixed list: missing, wrong type, not an allowed value, wrong format, out of range, other.
2. **Sizes, not contents:** the size in bytes of what the agent sent and of what the tool sent back, whether the answer was empty, and how many items it held when that can be told.
3. **Which AI app:** the app's name when it says one, and two request headers, `User-Agent` and `X-Anthropic-Client`. No other header is ever sent.
4. **The chat a call belongs to**, when the AI app sends an ID for it. The ID is scrambled on your server first.
5. **Tool definition:** the tool's name, the fingerprint, and the names of its inputs and which are required. No descriptions.
6. **Your server's public name**, such as `https://mcp.acme.com/`, so that the server is known in the app. Never the path. It is only known when the request reached your server over https. `NeverSendAddress` rules it out.
7. **Who a call is for**, only when your code says it, scrambled. See below.

The name of an input is sent only when your tool's own definition contains that name.

## Who a call is for

Optional, and recommended. With it you can see the numbers for one user, one account, or an ID of your own naming, such as a project. MCP has no user ID and every server keeps it somewhere else, so one setting says where yours is:

```go
mindthedragons.Track(handler, mindthedragons.Options{
	Key:      os.Getenv("MINDTHEDRAGONS_KEY"),
	Identify: func(r *http.Request) *mindthedragons.Identity {
		user := userFrom(r.Context()) // where your sign-in keeps the user
		return &mindthedragons.Identity{User: user.ID, Account: user.OrgID}
	},
})
```

1. `Identify` runs after the answer has gone out, so it adds no waiting. It is given the request as the wrapped handler got it. For a server over standard input and output there is no request, and it is given `nil`. If it panics, or takes longer than two seconds, the call is recorded without IDs.
2. `User` and `Account` are the two names every screen knows. `Other` holds up to three more of your own naming, for example `"project"`. Use your own ID for a user, not an email address. Never give a key, a token or a session ID as an ID.
3. **Every ID is scrambled on your server before it is sent** (HMAC-SHA-256, cut to 32 hex characters). The secret is your server's key, or `IDSecret` if you set one. Mind the Dragons cannot turn a scrambled ID back.
4. Real IDs are off by default. You can turn them on in the app for one name, such as "user". Only a plain ID is then sent as it is, never an email address. `NeverSendRealIDs` rules it out, whatever is turned on in the app.
5. To tell new users from existing ones, set `UserCreated` to when the user's account was created. The date never leaves your server. Only "new: yes or no" does.
6. A tool's own code can also say it at the moment it knows: `mindthedragons.Identify(ctx, mindthedragons.Identity{Other: map[string]string{"project": project.ID}})`, with the context the tool was called with. This works where your MCP package hands the request's context on to your tool. mcp-go does over HTTP. The official MCP package does not: use the `Identify` setting there.

## Long jobs

Some tools start a job that takes minutes and answer "still working". That answer is not a success and not a failure.

1. A server that uses MCP's own tasks needs no setting.
2. A server with its own "still working" answer adds one setting:

```go
StillWorking: func(answer map[string]any, tool string) bool {
	structured, _ := answer["structuredContent"].(map[string]any)
	return structured["status"] == "running"
},
```

It is given the tool's answer as MCP writes it. It runs after the answer has gone out. Only the yes or no is used. Nothing from the answer is sent.

## Switches in the app

Some things are turned on in the Mind the Dragons app, with no change to your code. Each is off until you turn it on.

**Values agents send.** On the page of a tool you choose, input by input: don't collect values (the default), collect values of rejected calls, or collect values of every call. A value goes through a filter for secrets on your server before it leaves: an input whose name says it is private is never sent, a value that looks like a key, a token or a sign-in is not sent, email addresses and long numbers inside a text are replaced by a marker, and the text is cut to 200 characters. A filter cannot recognise every secret. `NeverSendValues` rules all of this out.

**Error messages.** The message a failed call answered with, after the same filter. `NeverSendValues` rules it out too.

**Real IDs.** See [Who a call is for](#who-a-call-is-for).

**What agents see.** "Likes", "Reasons for calls", "What is missing", "Feedback" and "AI model name" add an optional input or a tool to your server, so your code has to allow them first, once, with `AllowAppSwitches: true`. Without it nothing in the Hatchling ever touches a request or an answer. With it:

1. While a switch is on in the app, your server's list of tools goes out with what the switch adds. While "Likes", "Reasons for calls", "What is missing" or "Feedback" is on, your server's introduction (`instructions`) also has a short text that asks agents for it, after your own opening lines. Your own text is not changed.
2. What a switch adds to a call is taken out before your server sees the call. A request with nothing of ours in it reaches your server byte for byte.
3. A call to an added tool goes to your server first, so your own sign-in still decides who gets an answer. Your server has no such tool and says so, and only then does the agent get the added tool's answer. An answer in which your server refuses the request for another reason goes out as it is.
4. It never waits on the network. Everything it adds has a name that starts with `mindthedragons_`. A tool that has an input of the same name itself is left alone.
5. So that a server that has just started knows which switches are on, the Hatchling keeps that in a small file in the cache folder of the computer it runs on (`mindthedragons/switches-….json`). The file holds six yes-or-no values and a time, and nothing else.

## The plain function

For a server the one line does not cover, your code tells a recorder about each tool call:

```go
recorder := mindthedragons.NewRecorder(mindthedragons.RecorderOptions{
	Key:      os.Getenv("MINDTHEDRAGONS_KEY"),
	Tools:    tools,
})

// after a tool call has answered:
recorder.Record(mindthedragons.Call{
	Tool:          "list_sightings",
	Outcome:       mindthedragons.InvalidArguments,
	InvalidInputs: []mindthedragons.InvalidInput{{Name: "start_date", Reason: "wrong_format"}},
	Duration:      took,
})
```

`Record` only adds to a list in memory and never panics. Sending happens in the background. `Tools` is your server's list of tools as it gives it to AI apps, as JSON objects. Who the call is for goes in `Identity`.

## Settings

| Setting | What it does |
|---|---|
| `Key` | The key for this server. With no key the Hatchling does nothing. |
| `Endpoint` | Optional. The address records are sent to. Without it that is `https://ingest.mindthedragons.com`. Records always go out over `https://`, also when the address is given without it or with `http://`. Only a stand-in on the same computer (`localhost`) is reached over `http://`. An address that cannot be used is mentioned once in the server's log, and nothing is sent. |
| `Tools` | Your server's tool definitions, as it lists them. Optional: without it they are read from the server's own answers to `tools/list`. |
| `Path` | Only requests to this path are looked at. Default: paths that end in `/mcp`, and requests that carry MCP headers. |
| `Identify` | Says who a call is for. |
| `IDSecret` | A secret of your own that IDs are scrambled with. Without it the server's key is used, and scrambled IDs start over when the key is replaced. |
| `StillWorking` | For a server with long jobs that has its own way of answering "still working". |
| `AllowAppSwitches` | Allows the switches in the app that add an input or a tool. |
| `NeverSendValues` | Makes sure no value an agent sends and no error message ever leaves your server. It also rules out the switches that add an input or a tool. |
| `NeverSendRealIDs` | Makes sure no ID ever leaves your server unscrambled. |
| `NeverSendAddress` | Makes sure nothing about where your server is reached is sent. |
| `Timeout` | How long one try at sending may take. Default 10 seconds. |
| `HTTPClient` | The client records are sent with. Optional. |

## What it runs on

Go 1.22 or later. It is tested with `github.com/modelcontextprotocol/go-sdk` 1.9.1 and `github.com/mark3labs/mcp-go` 1.10.0, with AI apps that speak MCP 2025-11-25 and MCP 2026-07-28.

## Known limits

1. A call to a tool name your server does not have is not recorded.
2. A failed call is recorded only once your server's tools are known, from its answer to `tools/list` or from `Tools`.
3. A request of more than 256 KB is not recorded. An answer is read up to 2 MB.
4. With the switches allowed, an answer is only changed when your server sends it as plain JSON or as an event stream, not packed, and a request of more than 1 MB is handed on as it arrived.
5. A request, a list of tools or an introduction that is changed is written out again as JSON. Its numbers stay as they were written. The order of the names inside it can change.
6. It does not promise that every record arrives. Call `mindthedragons.Flush(ctx)` before your program ends to send what still waits in memory.

## Working on the Hatchling

```sh
go test ./...
```

Security reports: security@mindthedragons.com.

## Licence

Apache-2.0. See `LICENSE`.
