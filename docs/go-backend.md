# Go Backend Design (HTTP + WebSocket, Shared Elm Client)

## 1. Goal and Shared Boundary

The project currently has a single Tauri (Rust) + Elm backend. The goal is to add a
**Go backend** that provides an HTTP service implementing the equivalent functionality
of the Rust backend (starting/managing AlayaCore subprocesses, frame forwarding,
preset/model/MCP/settings/filesystem commands), while **sharing the same Elm client**
with the Rust backend.

Shared boundary:

| Layer | Content | Shared? |
|-------|---------|---------|
| Elm application logic | `src-elm/src/**` (Main / App / Session / Ports) | ✅ Fully shared, zero changes |
| Frontend static assets | `elm.js`, `index.html`, `style.css`, `homescreen.css` | ✅ Shared (served by Go) |
| JS bridge layer | `src-elm/transport.js` | 🔧 Minimal change: abstract `__TAURI__.invoke / listen` into a transport |
| Backend | `src-tauri/**` ↔ new `src-go/**` | ❌ Separate implementations, **behavior and JSON shapes must match** |

Key conclusion: **the only contract between Elm and the backend is the JSON format**.
As long as the Go backend produces request arguments / return values / pushed events
identical to Rust, the Elm client can be reused as-is.

---

## 2. Transport Design

Rust/Tauri has two channels, each of which needs a Go counterpart:

| Tauri channel | Semantics | Go counterpart |
|---------------|-----------|----------------|
| `invoke(cmd, args, timeoutMs?, opts?) → Promise<result>` | Request/response (the command list is whatever `scripts/check-backend-parity.sh` counts — it prints Rust / Go / bridge side by side) | `POST /rpc/{command}` |
| `event.listen(name, cb)` | Server push (tlv-delta / tlv-frame / core-status) | WebSocket `GET /ws` |

### 2.1 Command channel: RPC-style `POST /rpc/{command}`

**RPC style is recommended over full REST**, because:

1. **Lowest alignment cost**: a Tauri invoke is exactly `(command name, args object) → result`.
   `POST /rpc/create_session` + JSON body maps 1:1; transport.js changes are compressed
   to "swap the invoke implementation", with no 30-entry command→URL/method table in JS.
2. **Consistent validation**: Rust commands take snake_case param names (e.g. `binary_path`)
   converted by serde from camelCase at the invoke layer; Go aligns via `json:"binaryPath"`
   tags matching the camelCase args transport.js already sends.
3. A REST facade (`/api/...`) can be added later for curl/external tooling, but is not
   the primary channel, avoiding dual-API drift.

Protocol:

- Request: `POST /rpc/{command}`, body = JSON args object (identical to invoke args,
  `Content-Type: application/json`).
- Success: `200`, body = command return value (identical to the Tauri invoke resolve
  value; `create_session` returns a bare string `"<sessionId>"`, `list_presets` returns
  an array, etc.).
- Failure: `4xx/5xx`, body = `{"error": "..."}`, aligned with Tauri rejection semantics
  (transport.js's `.catch(err => String(err.message || err))` stays unchanged).
- Void commands (e.g. `close_session`): `200` + empty body.

### 2.2 Event channel: WebSocket `GET /ws`

One-way push (server → client), message format:

```json
{ "type": "tlv-delta",  "payload": { ...DeltaEvent... } }
{ "type": "tlv-frame",  "payload": { ...FrameEvent... } }
{ "type": "core-status","payload": { ...StatusEvent... } }
```

`payload` field names must match the Tauri event payloads byte-for-byte (see §4).

- Multiple sessions share one WS connection, distinguished by `session_id` in the payload.
- Reconnection is handled by transport.js (exponential backoff); no server-side state
  recovery is needed — sessions live in the Go process memory, and the Elm side
  reconciles via existing flows (`list_session_dirs` / `onStatus`) after reconnect.
- Optional extension: `GET /ws?session=<id>` filtering, for future multi-tab/debugging.

---

## 3. Command Mapping (Rust command → Go endpoint)

| Rust command | Go endpoint | Args (camelCase) | Return |
|--------------|-------------|------------------|--------|
| `create_session` | `POST /rpc/create_session` | `binaryPath`, `configPath`, `toolConfirm`(nullable), `preset`(nullable), `builtinTools`(nullable), `systemPrompt`(nullable), `reasoningLevel`(nullable, 0|1|2), `workDir`(nullable), `planId`(nullable), `nodeId`(nullable), `originSessionId`(nullable), `clientId` | string sessionId (spawn args persisted to `<sessionDir>/session.spawn.json` for resume, incl. `reasoning_level`; the level is resolved from the preset's settings.conf by default and passed as `--reasoning-level=<n>`) |
| `resume_session` | `POST /rpc/resume_session` | `sessionId`, `binaryPath`, `workDir`(nullable), `planId`(nullable), `nodeId`(nullable), `originSessionId`(nullable), `clientId` | string sessionId (re-applies the persisted spawn args: tool-confirm policy, builtin-tools restriction, system prompt, reasoning level, work dir). Refused BEFORE spawning when the file records a different `message_version` than `SupportedMessageVersion` — nothing gets registered, so the answer is the reason every time instead of "Session is already active"; an unknown version is left to the core (plan-mode.md §8.8) |
| `close_session` | `POST /rpc/close_session` | `sessionId` | — (graceful: CI cancel → CI save → stdin EOF → ≤5s natural exit → SIGKILL fallback; the client-visible end usually arrives earlier, from the core's `closed` frame — see plan-mode.md §8.8) |
| `close_all_sessions` | `POST /rpc/close_all_sessions` | `clientId` | — (graceful close of the CALLING client's sessions only — empty `clientId` = all; the frontend fires it once on page load so sessions orphaned by a page refresh are reclaimed — otherwise `resume_session` fails with "Session is already active" until the backend restarts) |
| `list_session_dirs` | `POST /rpc/list_session_dirs` | — | `[{id, created_at}]` (top-level session dirs only; plan subtrees excluded) |
| `delete_session_dir` | `POST /rpc/delete_session_dir` | `sessionId`, `planId`(nullable), `nodeId`(nullable), `originSessionId`(nullable) | — |
| `fork_session` | `POST /rpc/fork_session` | `sourceSessionId`, `historyId`, `binaryPath` + optional (P38): `toolConfirm`, `preset`, `builtinTools`, `systemPrompt`, `reasoningLevel`(nullable, 0|1|2), `workDir`, `planId`, `nodeId`, `originSessionId`, `clientId` | string sessionId |
| `alayacore_send_prompt` | `POST /rpc/alayacore_send_prompt` | `sessionId`, `text`, `media:[{media_type,uri}]` | — |
| `alayacore_cancel` | `POST /rpc/alayacore_cancel` | `sessionId` | — |
| `alayacore_model_set` | `POST /rpc/alayacore_model_set` | `sessionId`, `modelId`(int) | — |
| `alayacore_write_session_models` | `POST /rpc/alayacore_write_session_models` | `sessionId`, `config` (whole `model.conf` text) | — |
| `alayacore_confirm` | `POST /rpc/alayacore_confirm` | `sessionId`, `id`, `allowed` | — |
| `alayacore_mcp_decline` | `POST /rpc/alayacore_mcp_decline` | `sessionId`, `server` | — |
| `alayacore_mcp_cancel` | `POST /rpc/alayacore_mcp_cancel` | `sessionId` | — |
| `list_models` | `POST /rpc/list_models` | `binaryPath`, `configPath` | `[model]` |

| `list_default_models` | `POST /rpc/list_default_models` | `binaryPath`, `preset` | `{models, active_id}` |
| `sync_default_models` | `POST /rpc/sync_default_models` | `binaryPath`, `config`, `preset` | CO `result` |
| `set_default_model` | `POST /rpc/set_default_model` | `preset`, `modelId` | CO `result` (probe `model_set` → persists `active_model` into the preset's runtime.conf) |
| `list_default_mcp` | `POST /rpc/list_default_mcp` | `preset` | `{ "text": <mcp.conf verbatim> }` |
| `sync_default_mcp` | `POST /rpc/sync_default_mcp` | `config` (whole `mcp.conf` text), `preset` | — |
| `get_global_settings` | `POST /rpc/get_global_settings` | `preset` | `{tool_confirm, builtin_tools, reasoning_level, system_prompt}` |
| `sync_global_settings` | `POST /rpc/sync_global_settings` | `config`, `preset` | — (merge semantics: absent fields keep current values) |
| `get_global_config` | `POST /rpc/get_global_config` | — | `{recursion_limit}` |
| `sync_global_config` | `POST /rpc/sync_global_config` | `config` | `{recursion_limit}` (normalized) |
| `get_ui_config` | `POST /rpc/get_ui_config` | — | `{version, config}` — `config` is the stored layout document verbatim, or `null` when `~/.alayaface/ui.conf` does not exist |
| `sync_ui_config` | `POST /rpc/sync_ui_config` | `config` (a WHOLE document) | `{written}` — replaces the file; refuses a non-object or a `windows` map over `MaxStoredWindows` instead of trimming it (only the client knows which windows are open, so eviction is the client's job). Schema owner: `src-elm/src/App/UiConfig.elm`; write policy: `App/UiLayout.elm` |
| `list_presets` | `POST /rpc/list_presets` | — | `[{name}]` |
| `copy_preset` | `POST /rpc/copy_preset` | `source`, `name` | — |
| `rename_preset` | `POST /rpc/rename_preset` | `oldName`, `newName` | — |
| `delete_preset` | `POST /rpc/delete_preset` | `name` | — |
| `fs_list_dir` | `POST /rpc/fs_list_dir` | `path` | `[{name, isDir}]` |
| `fs_home_dir` | `POST /rpc/fs_home_dir` | — | string |
| `fs_resolve_path` | `POST /rpc/fs_resolve_path` | `path` | `{resolved, exists, isDir}` |
| `fs_read_file_data_uri` | `POST /rpc/fs_read_file_data_uri` | `path` | string data URI |
| `fs_write_file_text` | `POST /rpc/fs_write_file_text` | `path`, `content`, `createParents` | — |
| `fs_read_file_text` | `POST /rpc/fs_read_file_text` | `path` | string |
| `fs_delete_file` | `POST /rpc/fs_delete_file` | `path` | — |
| `start_mcp_auth_flow` | `POST /rpc/start_mcp_auth_flow` | `sessionId`, `serverName`, `authUrl` | string filled URL |
| `fill_mcp_auth_url` | `POST /rpc/fill_mcp_auth_url` | `sessionId`, `serverName`, `authUrl` | string filled URL |

> **`model.conf` and `mcp.conf` are opaque to both backends.** They cache
> `model_list` entries as raw JSON (`[]json.RawMessage` in Go,
> `Vec<serde_json::Value>` in Rust) and never interpret a field. Since AlayaCore
> v19 the model editor's save carries the whole `model.conf` as TEXT (produced
> by the client's `ModelConfig.encodeModels`) and the backends only write those
> bytes — atomically and 0600, because the file can hold the only copy of an API
> key — then apply them with `model_load`. `mcp.conf` follows the same shape
> (`App/McpConfig.encode`), read back verbatim for the editor. The `AlayaCore` `model.conf` schema still lives in exactly one
> place, the client's `src-elm/src/Session/ModelConfig.elm` (see `AGENTS.md`;
> guarded by `make check-schema`). Adding a model field to AlayaCore therefore
> needs no backend change and DOES need a ModelConfig one, or the field is
> deleted from `model.conf` on the next save. That check has two axes now:
> the key set, and which keys `validateModel` requires — an empty required
> value deletes the whole entry, and neither axis can be verified from a
> backend, because a backend never parses this payload.

> Note: snake_case fields in Rust command returns (`tool_confirm`,
> `builtin_tools`, `system_prompt`, `media_type`, ...) are serde defaults (no rename). Go JSON tags must
> match these exactly — do not "fix" them to camelCase — the Elm decoders read these keys.

---

## 4. Event Payload Parity Contract (most important)

The Elm decoders in `Session/Protocol.elm` decode the following keys; the Go side must
match them field-for-field:

### DeltaEvent (Ax streaming deltas)
```json
{ "session_id": "…", "history_id": "…", "content": "…", "tag": "Ax", "content_type": "text|reasoning" }
```

### FrameEvent (complete frames)
```json
{
  "session_id": "…",
  "tag": "AX",
  "raw_value": "…",
  "history_id": "…|null",
  "content": "…|null",
  "json": { } | null,
  "content_type": "text|reasoning|image|…|null"
}
```
Rust `Option` fields serialize as `null` (no `skip_serializing_if`); Go must use
`*string` / `any` with **no** `omitempty` so the keys always exist.

### StatusEvent
```json
{ "session_id": "…", "connected": true, "message": "…" }
```

### Behavior contract (matches reader.rs)
- `Ax` emits **only** `tlv-delta`, never `tlv-frame` (double dispatch causes
  unnecessary re-renders on the Elm side); `content_type` carries the kind.
- `AX`/`UX` go through `tlv-frame`; the content is the item's `text` (text /
  reasoning) or `uri` (media), and `content_type` carries the item's `type`.
- `Af/AF/UF/Uf`: attach `json` (null if parsing fails); the history id rides the
  top-level `"id"`, the tool-call id is `"call_id"`.
- `CO`: **command-name injection** — look up `pending_commands[commandId]` and inject the
  command name into the JSON `name` field before emitting.
- `SM`: transform to `{type, data}` before emitting (same as Rust `handle_sm_frame`).
- Any `SM model_list` updates the model cache first (global, shared across sessions).
- Reader on EOF/error: `connected=false`, kill the child, emit `core-status`, exit loop.
  `core-status.message` quotes the last line of the child's stderr when there is one
  (`disconnectMessage`), because a core that dies at startup — an unloadable
  session file, a bad config — says why only there, before any frame exists. The
  tail is collected by `core.Spawn`'s stderr pump and bounded (20 lines).
- `SM {"type":"session","data":{"state":"closed"}}` (protocol v12) ends the
  session: `dispatchFrame` returns "terminal", and the reader announces
  `core-status connected:false` with the message `SessionClosedMessage` at that
  point. Exactly one announcement per session (`announced`) — the EOF that follows
  the frame reaps the child but must not emit a second one, or the plan runner
  fails one node twice. The frame is still forwarded to the client as a
  `tlv-frame`. This is the port of `reader.rs`'s `ends_the_session`.

---

## 5. Go Backend Project Layout

```
src-go/
├── go.mod
├── cmd/
│   └── alayaface-server/
│       └── main.go            # entry: parse flags, assemble server, graceful shutdown
├── internal/
│   ├── wire/                  # ← port of wire.rs
│   │   └── wire.go            #   encode / readFrame / writeFrame + JSON payloads
│   ├── core/                  # ← port of alayacore.rs
│   │   └── core.go            #   findBinary / spawn(--rawio) / killChild
│   ├── dirs/                  # ← port of dirs.rs
│   │   └── dirs.go            #   ~/.alayaface layout, presets, session dirs
│   ├── session/               # ← port of session.rs
│   │   ├── session.go         #   SessionHandle / SessionMap / create / close / get
│   │   └── reader.go          # ← port of reader.rs: stdout goroutine + dispatchFrame
│   ├── probe/                 # ← port of models.rs TempCore/run_temp_probe
│   │   └── probe.go           #   throwaway alayacore probes (model_list / model_load)
│   ├── mcp/                   # ← port of mcp.rs OAuth part
│   │   └── oauth.go           #   127.0.0.1:0 callback server + URL fill + open browser + 5min timeout
│   ├── hub/                   #   WebSocket event bus (new)
│   │   └── hub.go             #   Hub{clients} + Broadcast(Event) + per-connection write goroutine
│   └── server/
│       ├── server.go          #   http.Server, routing, static files, CORS
│       ├── rpc.go             #   POST /rpc/{command} dispatcher (command→handler registry)
│       ├── ws.go              #   GET /ws upgrade + read loop (keepalive/disconnect)
│       └── handlers/          # ← port of commands/*
│           ├── sessions.go
│           ├── io.go
│           ├── cmd.go
│           ├── models.go
│           ├── presets.go
│           ├── settings.go
│           ├── global_config.go #   cross-preset global config overlay (~/.alayaface/global.conf)
│           └── fs.go
```

Prefer the standard library; only one third-party dependency is required:

- `github.com/gorilla/websocket` (WS upgrade/read/write)
- Open browser via `os/exec` calling `xdg-open` / `open` / `rundll32` (or
  `github.com/pkg/browser`) — no extra dependency needed.

---

## 6. Per-Module Porting Notes

### 6.1 wire (internal/wire)
- Frame format: one frame per line — `[2B tag][JSON value]\n`; the control frames
  `UE`/`CE` carry no value. Ported from AlayaCore's `internal/wire`.
- **Line reads**: `bufio.Reader.ReadSlice('\n')` in a loop, accumulating the chunks
  of one line and bounding the total by `MaxFrameSize` (64 MiB). The reader must be
  buffered and held across the stream, so reading one frame does not consume the
  next.
- EOF detection: a clean EOF at a frame boundary → `(nil, nil)`; a stream that ends
  with bytes and no terminator is an unterminated-frame error. A malformed frame
  (blank line, bad tag, non-object value) is terminal.
- A trailing CR is stripped (a CRLF writer); a raw LF or CR in a value is rejected by
  `Encode`.

### 6.2 core (internal/core)
- `findBinary`: `ALAYACORE_BIN` → `which/where alayacore` → common paths → fallback
  `"alayacore"`.
- `spawn(binary, configPath, sessionPath, toolConfirm)`: `--rawio`, optional
  `--config-path / --session / --tool-confirm=`; stdin/stdout piped, and stderr
  piped into a `StderrTail` by a draining goroutine that also logs every line (an
  explicit `os.Pipe`, not `StderrPipe`, because `cmd.Wait()` closes a pipe it
  created and the reader reaps while the pump is still draining).
- `killChild`: close stdin (EOF) → wait ≤3s for natural exit → force kill.
  `Manager.Close` additionally sends the CI `save` command before closing
  stdin and waits ≤5s (`gracefulCloseTimeout`) for the reader to observe
  the child's natural exit (polling `Connected()`, NOT calling `cmd.Wait()`
  — reaping is owned by the reader's `killOnce → killChild`, since
  `os/exec` forbids concurrent Waits), then SIGKILL fallback.

### 6.3 session + reader (internal/session)
```go
type Session struct {
    id          string
    stdin       io.WriteCloser
    stdinMu     sync.Mutex        // concurrent-write guard (Rust's tokio Mutex)
    connected   atomic.Bool
    pendingCmds sync.Map          // commandID → commandName (CO injection)
    child       *exec.Cmd
    sessionDir  string
    cancel      context.CancelFunc
}
type SessionManager struct { mu sync.Mutex; sessions map[string]*Session }
```
- One **stdout reader goroutine** per session: `bufio.Reader` loop `wire.ReadFrame` →
  `dispatchFrame` → `hub.Broadcast(...)`.
- Exit cleanup: EOF/error → `connected=false`, `killChild`, broadcast `core-status`,
  remove from manager (Rust relies on Drop; Go must do this explicitly in `close()`).
- All stdin writes go through `session.WriteFrame(tag, value)`: check connected → lock →
  `writeFrame` + `flush`.

### 6.4 model probes (internal/probe)
Port `run_temp_probe` wholesale: spawn temp process → (optionally) send one CI →
close stdin → read frames for 5s, collect `SM model_list` (refresh cache) and/or the
matching `CO` → kill process. Note Rust passes `--config-path` only when non-empty
(same as the real spawn); `list_default_models` must use a temp probe, not the session
cache (different semantics).

### 6.5 mcp.conf (bytes only — the codec is in App/McpConfig.elm)
`list_default_mcp` returns the file verbatim and `sync_default_mcp` writes the text it
is given (atomic, 0600 — OAuth secrets live there). There is deliberately no parser
here: the schema, the key order and the escaping belong to `App/McpConfig.elm`, which
is what removed the Rust/Go drift (Go's `json.Marshal` escaped `&`, `<` and `>` in a
way AlayaCore's parser does not understand) and the silent loss of `auth-scopes`.

### 6.6 MCP OAuth (internal/mcp)
Rust uses a non-blocking `TcpListener 127.0.0.1:0` poll loop; Go uses
`net.Listen("tcp", "127.0.0.1:0")` + a small http.Server (or a hand-rolled handler).
Logic aligned: random state → replace `{{redirect_uri}}`/`{{state}}` → open browser →
validate state/code in callback → send `mcp_authorize`/`mcp_decline` (CI command) →
return the filled URL. 5-minute timeout fallback via `context.WithTimeout` closing
the server. (`mcp_authorize` is AlayaCore v20's name; it was `mcp_confirm` before,
and the core ships no alias — a client still sending the old name gets
`REQUEST_UNKNOWN_COMMAND`, so the flow looks like it worked and the server is
never authorized. `TestIntegrationMcpAuthorizeCompletesTheFlow` is the check.)

### 6.7 Other plain commands
presets / settings / fs are pure filesystem operations — direct ports;
`normalize_tool_confirm`, `valid_preset_name`, directory copy (excluding
`settings.conf`) keep the same behavior as Rust; port their tests accordingly.

---

## 7. transport.js Changes (the only frontend change)

Current state: transport.js calls `__TAURI__.core.invoke` / `__TAURI__.event.listen`
in ~40 places.

Plan: a **transport abstraction** — transport.js picks the implementation at the top
based on the environment; the remaining ~40 call sites change only to
`transport.invoke(...)` / `transport.onEvent(...)`, zero logic changes:

```js
var transport = (window.__TAURI__ && window.__TAURI__.core)
  ? tauriTransport()   // invoke → __TAURI__.core.invoke
                       // onEvent → __TAURI__.event.listen
  : httpTransport();   // invoke → POST /rpc/{cmd} (body=args, 200=result, else reject)
                       // onEvent → WebSocket /ws (dispatch by type + reconnect)
```

- `httpTransport.invoke(cmd, args, timeoutMs, opts)`: `fetch("/rpc/"+cmd, {method:"POST",
  headers:{"Content-Type":"application/json"}, body: JSON.stringify(args||{}),
  signal: <AbortController>, keepalive: !!opts.keepalive})`;
  reject `{message: body.error}` on non-2xx so `.catch(err => String(err.message||err))`
  behaves like Tauri. `timeoutMs` bounds the HTTP fetch only (the Tauri transport has
  no client-side abort); `opts.keepalive` is used by exactly one command —
  `sync_ui_config`, because the layout flush it performs may be running while the page
  is going away, and a plain fetch is cancelled there.
- `httpTransport.onEvent(name, cb)`: a single internal WS; on `{type, payload}` call
  `cb(payload)` when `type===name`; reconnect with exponential backoff.
- No OS-window state at all. The bridge used to report "maximized" (Tauri
  `isMaximized()` + `onResized`, degraded in browser mode to
  `innerHeight >= availHeight` + a `resize` listener) into `Model.isMaximized`, which
  nothing ever read; F4.1 deleted the field, the port, the message and both transports'
  members. What the app DOES need from the viewport — its size — arrives independently
  through `Browser.Events.onResize → RequerySize` (`Main.elm`) and `overlay.js`'s
  container re-measure, so neither transport exposes a window-state API now.

Thus **index.html doesn't change** (still loads the same transport.js); the Tauri and Go
runtimes auto-switch on the presence of `window.__TAURI__`, avoiding two bridge files.

> Optional: override the backend URL via `window.ALAYA_BACKEND_URL` (default same-origin),
> useful for separating the Go port from static hosting or for debugging.

---

## 8. Static Assets and Startup

- The Go server serves `GET /` statically from `../src-elm/` (`elm.js`, `index.html`,
  `transport.js`, css, icons). Set correct MIME (`.js` → `text/javascript`) and
  `Cache-Control: no-cache` for development; hash-based caching in production.
- Startup flags:
  ```
  alayaface-server \
    --addr 127.0.0.1:8765 \
    --static ../src-elm \
    [--alayacore-bin /path/to/alayacore] \
    [--token <random>]        # optional: validated on WS/fetch to protect against other local processes
    [--allow-host <host>]     # pin the Host header (repeatable); the DNS-rebinding defense
  ```

  With `--token`, the server injects the token into the served index
  document (`<meta name="alayaface-token">`); `transport.js` reads it and
  attaches it to every RPC (`Authorization: Bearer`) and the WebSocket
  URL (`?token=`), so the shipped client works unchanged — no manual
  header configuration. Note the page itself is the credential: anyone
  who can fetch `/` also gets the token (fine for SSH-forwarded dev, not
  a substitute for TLS + real auth).
- Access policy for browser requests (`internal/server/authz.go`, enforced
  in front of the router): a cross-origin or `Sec-Fetch-Site: cross-site`
  call to `/rpc` or `/ws` gets 403, and a browser-originated RPC must post
  `application/json`. A CORS "simple request" (e.g. `text/plain`) is sent
  by the browser *before* CORS is consulted — CORS only hides the response
  — so without this policy any page the user visits could invoke the
  file-writing / session-deleting commands. Clients with no `Origin`,
  `Referer` or `Sec-Fetch-Site` (curl, scripts, tests) are treated as
  native and gated by `--token` only. Because the same-origin test compares
  two attacker-controlled headers under DNS rebinding, `--allow-host` is
  what actually pins it (it gates the `Host` header, static index included
  — that is where the token leaks in a rebound session). The server logs a
  warning when bound to a non-loopback address with no `--token`.
- Graceful shutdown: SIGINT/SIGTERM → `http.Server.Shutdown` (stop accepting
  so a racing `create_session` cannot slip past the sweep) → close all
  sessions (cancel-first, then killChild).

---

## 9. Testing Strategy

| Suite | Content | Reference |
|-------|---------|-----------|
| Go unit tests | wire encode/decode/line/EOF edges; dirs creation/exclusion of settings.conf; preset lifecycle; settings normalize; mcp.conf text roundtrip (verbatim + 0600); reader dispatch (delta-only, empty→null, JSON frames, CO name injection, SM wrap/cache, echoes, disconnect, the terminal frame and its one-announcement rule, the stderr tail in the message); core spawn/kill/find; hub broadcast/unregister/slow-client drop | port the same-named Rust tests one by one |
| Go integration | `internal/fakecore` (scriptable rawio stand-in) + `internal/server/integration_test.go`: full end-to-end over HTTP+WS against a real subprocess — conversation flow, every CI command roundtrip with CO name injection, fork, model probes (live + fallback), sync error paths, resume/delete, token auth | implemented 2026-08-05 (commit 7838e93); run with `go test ./... -race` |
| Elm tests | unchanged — verify the shared client is not broken | `make test` |
| Dual-backend smoke | run the same Elm frontend against both Tauri and Go, diff the event streams | manual (GUI env) |
| CI | `.github/workflows/ci.yml`: Go (`go vet` + `go test -race`), Elm (0.19.3 toolchain: `elm make` + `elm-test`), Rust (Tauri system deps + `cargo test`), plus the schema, layout-invariant, CSS and AlayaCore-protocol guards (fixture mode — AlayaCore is absent there) | — |

---

## 10. Phased Implementation Plan

1. **P0 skeleton**: `go.mod`, `main.go`, `internal/wire` (with tests), static hosting + `/ws` empty hub.
2. **P1 session core**: `core` + `session` + `reader` + `hub` + `rpc.go`; implement
   create/resume/close/send_prompt/cancel plus tlv-delta/frame/status push.
   → conversation main flow works (minimal viable).
3. **P2 remaining commands**: cmd (model_set/write_session_models/confirm/mcp_*) + fork + session-dir management.
4. **P3 config domain**: presets, settings, models (incl. probes), mcp.conf, MCP OAuth.
5. **P4 frontend wrap-up**: transport.js transport abstraction, window-event degradation, reconnection.
6. **P5 wrap-up**: Makefile (`make run-go` / `make test-go`), README update, integration tests.

---

## 11. Risks and Caveats

1. **JSON field-name drift** (highest risk): any mismatch in return/push field names or
   null semantics silently breaks Elm decoding. Treat `Session/Protocol.elm` and the Rust
   serde output as the single source of truth; add JSON round-trip tests to lock the Go
   struct formats.
2. **Concurrent stdin writes**: prompts may race with CI commands; a per-session write
   lock is required.
3. **Child-process cleanup**: Go has no Drop; every exit path (close, reader EOF, server
   shutdown) must explicitly killChild to avoid zombies.
4. **CO injection ordering**: register `pendingCmds` **before** writing the CI frame
   (the race point Rust comments call out).
5. **Temp probes**: `list_default_models` etc. must not read the session cache; use temp probes.
6. **Dual-backend coexistence**: both backends share `~/.alayaface/sessions/`
   (plain sessions at the top level, plan node sessions nested under
   `sessions/<originSessionId>/plans/<planId>/<nodeId>/<uuid>/` — same
   sanitizer on both sides; P28 is the only layout, no legacy
   fallbacks); resuming the same session dir from both sides at
   once conflicts (Rust already guards double-resume). Recommend using
   one backend at a time; document "do not operate the same session from
   both backends simultaneously".
7. **WS/fetch ordering**: Elm command callbacks (onSessionCreated etc.) come via fetch
   promises, events via WS — independent. Go must ensure `create_session` returns only
   after the session is registered and the reader goroutine is started (same ordering as
   Rust), so `onStatus` is not received before `onSessionCreated`.
