module Session.Handlers exposing
    ( handleDeltaEvent
    , handleFrameEvent
    , appendEndNotice
    )

import Dict exposing (Dict)
import Set exposing (Set)
import Json.Decode as D
import Json.Encode as E
import Session.Types exposing (..)
import Session.Protocol exposing (..)
import Session.ModelConfig as MC


-- Delta Event Handler (Ax)

handleDeltaEvent : SessionState -> DeltaEvent -> SessionState
handleDeltaEvent s ev =
    let
        role =
            if ev.contentType == "reasoning" then
                Reasoning
            else
                Assistant

        -- Accumulation is keyed by (content type, historyId): AX/Ax carry
        -- assistant text and assistant reasoning under one tag, so the kind
        -- — not the tag — is what keeps the two from sharing a slot.
        historyKey =
            historyKeyOf ev.contentType ev.historyId
    in
    case Dict.get historyKey s.historyContents of
        Just existing ->
            let
                newContent =
                    existing ++ ev.content

                newHistoryContents =
                    Dict.insert historyKey newContent s.historyContents

                newMsgs =
                    List.map
                        (\m ->
                            if m.historyId == Just ev.historyId && m.role == role then
                                { m | content = newContent }
                            else
                                m
                        )
                        s.messages
            in
            { s
                | historyContents = newHistoryContents
                , messages = newMsgs
                , sendPending = False
            }

        Nothing ->
            let
                newHistoryContents =
                    Dict.insert historyKey ev.content s.historyContents

                newMsg =
                    { id = "hist-" ++ ev.historyId
                    , role = role
                    , content = ev.content
                    , toolId = Nothing
                    , toolName = Nothing
                    , isError = False
                    , historyId = Just ev.historyId
                    , media = Nothing
                    }

                newMsgs =
                    s.messages ++ [ newMsg ]
            in
            { s
                | historyContents = newHistoryContents
                , messages = newMsgs
                , sendPending = False
            }


-- Frame Event Handler (dispatcher)

handleFrameEvent : SessionState -> FrameEvent -> SessionState
handleFrameEvent s ev =
    if isUserEchoTag ev.tag then
        handleUserEchoFrame s ev.contentType ev.historyId ev.content

    else if ev.tag == "AX" then
        handleCompleteFrame s ev.contentType ev.historyId ev.content

    else if ev.tag == "SM" then
        case ev.json of
            Just json ->
                case D.decodeValue systemMsgDecoder json of
                    Ok env ->
                        handleSystemMsg s env

                    Err _ ->
                        s

            Nothing ->
                s

    else if ev.tag == "AF" then
        case ev.json of
            Just json -> handleToolCallFrame s json ev.historyId
            Nothing -> s

    else if ev.tag == "UF" then
        case ev.json of
            Just json -> handleToolResultFrame s json ev.historyId
            Nothing -> s

    else if ev.tag == "CO" then
        case ev.json of
            Just json -> handleCommandResultFrame s json
            Nothing -> s

    else if ev.tag == "Af" then
        case ev.json of
            Just json -> handleToolDeltaFrame s json
            Nothing -> s

    else if ev.tag == "Uf" then
        case ev.json of
            Just json -> handleToolPreviewFrame s json
            Nothing -> s

    else
        s


-- User Echo Frame

handleUserEchoFrame : SessionState -> Maybe String -> Maybe String -> Maybe String -> SessionState
handleUserEchoFrame s contentType historyId content =
    let
        mediaType =
            case contentType of
                Just "image" -> Just Image
                Just "audio" -> Just Audio
                Just "video" -> Just Video
                Just "document" -> Just Document
                _ -> Nothing

        textContent =
            if contentType == Just "text" then
                Maybe.withDefault "" content
            else
                ""
    in
    -- The dedup key is content type + history id. v14 gives every echoed
    -- content item its own history id, so the id alone would usually do; the
    -- kind is folded in to match handleCompleteFrame/Events (AX/Ax carry text
    -- and reasoning under one tag) and to keep an adapter that reuses one id
    -- across a message's items from collapsing them — the shape that once
    -- dropped a voice message's audio chip and an image+text message's image
    -- preview, with nothing complaining because the attachment still reached
    -- the model.
    case historyId of
        Just hid ->
            let
                echoKey = Maybe.withDefault "" contentType ++ ":" ++ hid
            in
            if Set.member echoKey s.processedEchoIds then
                s

            else
                let
                    newEchoIds =
                        Set.insert echoKey s.processedEchoIds

                    lastMsg =
                        List.head (List.reverse s.messages)
                in
                case lastMsg of
                    Just msg ->
                        if msg.role == User then
                            appendToLastUserMessage s contentType textContent mediaType content historyId newEchoIds

                        else
                            { s
                                | messages = s.messages ++ [ userEchoMessage hid textContent mediaType content ]
                                , processedEchoIds = newEchoIds
                                , sendPending = False
                            }

                    Nothing ->
                        { s
                            | messages = s.messages ++ [ userEchoMessage hid textContent mediaType content ]
                            , processedEchoIds = newEchoIds
                            , sendPending = False
                        }

        Nothing ->
            s


-- Build a new user message from a user-echo frame.
userEchoMessage : String -> String -> Maybe MediaType -> Maybe String -> Message
userEchoMessage hid textContent mediaType content =
    { id = "user-" ++ hid
    , role = User
    , content = textContent
    , toolId = Nothing
    , toolName = Nothing
    , isError = False
    , historyId = Just hid
    , media =
        case ( mediaType, content ) of
            ( Just mt, Just c ) ->
                Just [ { mediaType = mt, uri = c, name = Nothing } ]

            _ ->
                Nothing
    }


appendToLastUserMessage : SessionState -> Maybe String -> String -> Maybe MediaType -> Maybe String -> Maybe String -> Set.Set String -> SessionState
appendToLastUserMessage s contentType textContent mediaType content historyId newEchoIds =
    let
        newMsgs =
            case List.reverse s.messages of
                last :: rest ->
                    if contentType == Just "text" then
                        let
                            sep =
                                if String.isEmpty last.content then "" else "\n\n"
                        in
                        List.reverse ({ last | content = last.content ++ sep ++ textContent, historyId = historyId } :: rest)

                    else
                        case ( mediaType, content ) of
                            ( Just mt, Just c ) ->
                                let
                                    existingMedia =
                                        Maybe.withDefault [] last.media

                                    newMedia =
                                        existingMedia ++ [ { mediaType = mt, uri = c, name = Nothing } ]
                                in
                                List.reverse ({ last | media = Just newMedia, historyId = historyId } :: rest)

                            _ ->
                                s.messages

                _ ->
                    s.messages
    in
    { s
        | messages = newMsgs
        , processedEchoIds = newEchoIds
        , sendPending = False
    }


-- Complete Frame (AX)

handleCompleteFrame : SessionState -> Maybe String -> Maybe String -> Maybe String -> SessionState
handleCompleteFrame s contentType historyId content =
    let
        role =
            if contentType == Just "reasoning" then Reasoning else Assistant
    in
    case content of
        Just c ->
            if String.isEmpty c then
                { s | sendPending = False }

            else
                case historyId of
                    Just hid ->
                        let
                            newHistoryContents =
                                Dict.insert (historyKeyOf (Maybe.withDefault "" contentType) hid) c s.historyContents

                            idx =
                                List.filter (\m -> m.historyId == Just hid && m.role == role) s.messages
                                    |> List.length

                            newMsgs =
                                if idx > 0 then
                                    List.map
                                        (\m ->
                                            if m.historyId == Just hid && m.role == role then
                                                { m | content = c }
                                            else
                                                m
                                        )
                                        s.messages

                                else
                                    s.messages
                                        ++ [ { id = "hist-" ++ hid
                                             , role = role
                                             , content = c
                                             , toolId = Nothing
                                             , toolName = Nothing
                                             , isError = False
                                             , historyId = Just hid
                                             , media = Nothing
                                             }
                                           ]
                        in
                        { s
                            | historyContents = newHistoryContents
                            , messages = newMsgs
                            , sendPending = False
                        }

                    Nothing ->
                        { s
                            | messages = s.messages
                                ++ [ { id = "msg-" ++ String.fromInt (List.length s.messages)
                                     , role = role
                                     , content = c
                                     , toolId = Nothing
                                     , toolName = Nothing
                                     , isError = False
                                     , historyId = Nothing
                                     , media = Nothing
                                     }
                                   ]
                            , sendPending = False
                        }

        Nothing ->
            { s | sendPending = False }


-- System Message Handler

handleSystemMsg : SessionState -> SystemMsgEnvelope -> SessionState
handleSystemMsg s env =
    case env.msgType of
        "task" -> handleSystemTask s env.data
        "error" -> handleSystemError s env.data
        "notify" -> handleSystemNotify s env.data
        "model_list" -> handleSystemModelList s env.data
        "model" -> handleSystemModel s env.data
        "reasoning_level" -> handleSystemReasoning s env.data
        "tool_confirm" -> handleSystemToolConfirm s env.data
        "mcp" -> handleSystemMcp s env.data
        "session" -> handleSystemSession s env.data
        _ -> s


{-| SM {"type":"session","data":{"state":...}} — the core's lifecycle signal.

`ready` is the only state this writes. It means MCP init is done, replay
ended, and the session is interactive (node prompts are held until it flips —
see App/Update's readiness gate).

`closed` (protocol v12) is deliberately NOT handled here. It is the session's
last frame, and the BACKEND already turns that frame into the one
`core-status connected:false` this client treats as the end of a session
(`Session/Events.elm statusEvent`, which also injects the runner's
`SessionDisconnected`). Marking the session disconnected a second time from
here would produce two producers of one fact — and two node failures, because
the runner reacts to each `connected:false` it is told about. What is pinned in
the tests below is exactly that: this arm changes nothing about `closed`.

The other two states the core can name (`starting`, `initializing`) are startup
phases it does not broadcast per-adapter; an unknown `state` is ignored so a
newer core cannot be read as ready by accident.
-}
handleSystemSession : SessionState -> D.Value -> SessionState
handleSystemSession s data =
    case D.decodeValue (D.field "state" D.string) data of
        Ok "ready" ->
            { s | ready = True }

        _ ->
            s


handleSystemTask : SessionState -> D.Value -> SessionState
handleSystemTask s data =
    let
        inProgress =
            D.decodeValue (D.field "in_progress" D.bool) data
                |> Result.toMaybe
                |> Maybe.withDefault False

        step =
            D.decodeValue (D.field "current_step" D.int) data
                |> Result.toMaybe

        maxSteps =
            D.decodeValue (D.field "max_steps" D.int) data
                |> Result.toMaybe

        -- The canonical wire field is `context_tokens` (adapter-guide; it
        -- matches the session file's frontmatter key). `context` is what
        -- older cores emitted, so keep it as a fallback rather than
        -- dropping the reading entirely.
        contextTokensField =
            D.decodeValue (D.field "context_tokens" D.int) data
                |> Result.toMaybe

        legacyContext =
            D.decodeValue (D.field "context" D.int) data
                |> Result.toMaybe

        contextTokens =
            case contextTokensField of
                Just c ->
                    c

                Nothing ->
                    Maybe.withDefault s.contextTokens legacyContext

        -- Latest completed step's end-to-end throughput (tokens/sec)
        -- and TTFT (ms). Absent until a step with output tokens
        -- completes; 0 for a tool-only step. Rendered by the
        -- session-bar as "12.5 tok/s · ttft 1.2s" (mirrors the
        -- terminal adapter's status bar).
        stepTps =
            D.decodeValue (D.field "step_tps" D.float) data
                |> Result.toMaybe
                |> Maybe.withDefault 0

        ttftMs =
            D.decodeValue (D.field "ttft_ms" D.int) data
                |> Result.toMaybe
                |> Maybe.withDefault 0

        done =
            not inProgress

        statusMsg =
            if done then
                "Task complete"
            else
                case ( step, maxSteps ) of
                    ( Just st, Just ms ) ->
                        "Step " ++ String.fromInt st ++ "/" ++ String.fromInt ms ++ "…"

                    _ ->
                        "Task in progress…"
    in
    { s
        | taskRunning = not done
        , taskCurrentStep = Maybe.withDefault s.taskCurrentStep step
        , taskMaxSteps = Maybe.withDefault s.taskMaxSteps maxSteps
        , contextTokens = contextTokens
        , taskStepTps = stepTps
        , taskTtftMs = ttftMs
        , statusMsg = statusMsg
        , sendPending = if done then False else s.sendPending
    }


handleSystemError : SessionState -> D.Value -> SessionState
handleSystemError s data =
    let
        text =
            D.decodeValue (D.field "text" D.string) data
                |> Result.withDefault "Unknown error"

        msg =
            { id = "err-" ++ String.fromInt (List.length s.messages)
            , role = Error
            , content = text
            , toolId = Nothing
            , toolName = Nothing
            , isError = True
            , historyId = Nothing
            , media = Nothing
            }
    in
    { s | messages = s.messages ++ [ msg ] }


handleSystemNotify : SessionState -> D.Value -> SessionState
handleSystemNotify s data =
    let
        text =
            D.decodeValue (D.field "text" D.string) data
                |> Result.withDefault ""

        msg =
            { id = "notify-" ++ String.fromInt (List.length s.messages)
            , role = Notify
            , content = text
            , toolId = Nothing
            , toolName = Nothing
            , isError = False
            , historyId = Nothing
            , media = Nothing
            }
    in
    { s | messages = s.messages ++ [ msg ] }


handleSystemModelList : SessionState -> D.Value -> SessionState
handleSystemModelList s data =
    let
        modelsResult =
            D.decodeValue (D.field "models" (D.list MC.modelInfoDecoder)) data
    in
    case modelsResult of
        Ok models ->
            { s | models = models }

        Err _ ->
            s


handleSystemModel : SessionState -> D.Value -> SessionState
handleSystemModel s data =
    let
        idResult =
            D.decodeValue (D.field "active_id" D.int) data

        nameResult =
            D.decodeValue (D.field "active_name" D.string) data

        contextResult =
            D.decodeValue (D.field "context_limit" D.int) data
    in
    case ( idResult, nameResult ) of
        ( Ok mid, Ok mname ) ->
            { s
                | activeModelId = Just mid
                , activeModelName = mname
                , contextLimit = Result.withDefault s.contextLimit contextResult
            }

        _ ->
            s


{-| SM {"type":"reasoning_level",...} — the core's boot frame reporting the
active reasoning level (0|1|2). Field name is not contractual across
cores, so accept the common spellings and ignore anything else (the
level stays at its default / last user selection).
-}
handleSystemReasoning : SessionState -> D.Value -> SessionState
handleSystemReasoning s data =
    let
        levelResult =
            D.decodeValue
                (D.oneOf
                    [ D.field "level" D.int
                    , D.field "active_level" D.int
                    , D.field "reasoning_level" D.int
                    ]
                )
                data
    in
    case levelResult of
        Ok lvl ->
            if lvl >= 0 && lvl <= 2 then
                { s | reasoningLevel = lvl }

            else
                s

        Err _ ->
            s


handleSystemToolConfirm : SessionState -> D.Value -> SessionState
handleSystemToolConfirm s data =
    case D.decodeValue (D.field "call_id" D.string) data of
        Ok id ->
            let
                tc =
                    Dict.get id s.toolCalls

                item =
                    { id = id
                    , toolName = Maybe.map (\t -> t.name) tc
                    , toolInput =
                        tc
                            |> Maybe.andThen (\t -> t.input)
                            |> Maybe.andThen (Dict.get "raw")
                            |> Maybe.map (E.encode 2)
                    }
            in
            { s | pendingConfirm = s.pendingConfirm ++ [ item ] }

        Err _ ->
            s


handleSystemMcp : SessionState -> D.Value -> SessionState
handleSystemMcp s data =
    let
        status =
            D.decodeValue (D.field "status" D.string) data |> Result.toMaybe

        server =
            D.decodeValue (D.field "server" D.string) data |> Result.toMaybe |> Maybe.withDefault ""

        url =
            D.decodeValue (D.field "url" D.string) data |> Result.toMaybe
    in
    case status of
        Just "connecting" ->
            -- Add server to list if not already present
            let
                newServers =
                    if List.member server s.mcpServers then
                        s.mcpServers
                    else
                        s.mcpServers ++ [ server ]
            in
            { s | mcpStatus = Just "connecting", mcpServers = newServers }

        Just "connected" ->
            -- Remove server from list and any pending auth for it
            { s
                | mcpStatus = Just "connecting"
                , mcpServers = List.filter (\n -> n /= server) s.mcpServers
                , pendingMcpAuths = List.filter (\a -> a.server /= server) s.pendingMcpAuths
                , mcpAuthRunning =
                    if s.mcpAuthRunning == Just server then
                        Nothing

                    else
                        s.mcpAuthRunning
            }

        Just "failed" ->
            -- Remove from list; if list empty, mcp init is done
            let
                remaining =
                    List.filter (\n -> n /= server) s.mcpServers
            in
            { s
                | mcpStatus = Just (if List.isEmpty remaining then "failed" else "connecting")
                , mcpServers = remaining
                , pendingMcpAuths = List.filter (\a -> a.server /= server) s.pendingMcpAuths
                , mcpAuthRunning =
                    if s.mcpAuthRunning == Just server then
                        Nothing

                    else
                        s.mcpAuthRunning
            }

        Just "auth_required" ->
            -- One entry per server: replace any existing entry for this
            -- server (refreshes the URL) so repeated requests don't stack.
            let
                newAuth =
                    { server = server
                    , url = Maybe.withDefault "" url
                    }

                cleaned =
                    List.filter (\a -> a.server /= server) s.pendingMcpAuths
            in
            { s
                | pendingMcpAuths = cleaned ++ [ newAuth ]
                , mcpAuthRunning =
                    if s.mcpAuthRunning == Just server then
                        Nothing

                    else
                        s.mcpAuthRunning
                , mcpStatus = Just "auth_required"
            }

        Just "auth_running" ->
            { s | mcpStatus = Just "auth_running" }

        Just "done" ->
            { s
                | mcpStatus = Nothing
                , mcpServers = []
                , pendingMcpAuths = []
                , mcpAuthRunning = Nothing
            }

        Just st ->
            { s | mcpStatus = Just st }

        Nothing ->
            s


-- Command Result Frame (CO)

-- CO carries only the command ID; the reader injects the command `name`
-- (resolved from the CI we sent) into the JSON so we can render results
-- without tracking command IDs on the frontend. Success results with useful
-- info (save/fork/mcp) become Notify-style messages; errors become
-- Error-style messages. Silent commands (cancel, reasoning_level_set,
-- model_set, mcp_skip, ...) render nothing — the state change itself is
-- the confirmation.
handleCommandResultFrame : SessionState -> D.Value -> SessionState
handleCommandResultFrame s json =
    let
        isError =
            D.decodeValue (D.field "is_error" D.bool) json
                |> Result.toMaybe
                |> Maybe.withDefault False

        result =
            D.decodeValue (D.field "result" D.value) json
                |> Result.toMaybe

        name =
            D.decodeValue (D.field "name" D.string) json
                |> Result.toMaybe
                |> Maybe.withDefault ""
    in
    if isError then
        let
            code =
                result
                    |> Maybe.andThen (\o -> D.decodeValue (D.field "code" D.string) o |> Result.toMaybe)
                    |> Maybe.withDefault ""

            message =
                result
                    |> Maybe.andThen (\o -> D.decodeValue (D.field "message" D.string) o |> Result.toMaybe)
                    |> Maybe.withDefault "Command failed"

            text =
                if code == "" then
                    message
                else
                    code ++ ": " ++ message
        in
        appendSystemMessage s Error text

    else
        case renderCommandResult name result of
            Just text ->
                appendSystemMessage s Notify text

            Nothing ->
                s


renderCommandResult : String -> Maybe D.Value -> Maybe String
renderCommandResult name result =
    let
        str key =
            result
                |> Maybe.andThen (\o -> D.decodeValue (D.field key D.string) o |> Result.toMaybe)
                |> Maybe.withDefault ""

        int key =
            result
                |> Maybe.andThen (\o -> D.decodeValue (D.field key D.int) o |> Result.toMaybe)
                |> Maybe.withDefault 0
    in
    case name of
        "save" ->
            Just ("Session saved to " ++ str "path")

        "fork" ->
            Just ("Session forked to " ++ str "path" ++ " (up to content ID " ++ String.fromInt (int "history_id") ++ ")")

        "mcp_authorize" ->
            Just ("MCP auth code received for \"" ++ str "server" ++ "\".")

        "mcp_decline" ->
            Just ("MCP authorization for \"" ++ str "server" ++ "\" declined.")

        _ ->
            Nothing


appendSystemMessage : SessionState -> Role -> String -> SessionState
appendSystemMessage s role text =
    let
        newMsg =
            { id = "sys-" ++ String.fromInt (List.length s.messages)
            , role = role
            , content = text
            , toolId = Nothing
            , toolName = Nothing
            , isError = False
            , historyId = Nothing
            , media = Nothing
            }
    in
    { s | messages = s.messages ++ [ newMsg ] }


{-| The transcript line that says a session ENDED, carrying the reason the
backend reported (`core-status.message`).

Why it goes into the messages and not into a status line: commit 7c99f83 dropped
the title-bar status line and routed failures into the transcript instead, so
`SessionState.statusMsg` has no reader — a reason that only lands there is a
reason nobody sees. This is the one place that turns it into something visible.

Idempotent on the text: the reader already promises one end announcement per
session, but a buffered status event can be replayed onto a session that has
already taken it, and the transcript must not say one death twice.
-}
appendEndNotice : String -> SessionState -> SessionState
appendEndNotice text s =
    let
        trimmed =
            String.trim text

        already =
            s.messages
                |> List.reverse
                |> List.head
                |> Maybe.map (\m -> m.role == Error && m.content == trimmed)
                |> Maybe.withDefault False
    in
    if trimmed == "" || already then
        s

    else
        { s
            | messages =
                s.messages
                    ++ [ { id = "end-" ++ String.fromInt (List.length s.messages)
                         , role = Error
                         , content = trimmed
                         , toolId = Nothing
                         , toolName = Nothing
                         , isError = True
                         , historyId = Nothing
                         , media = Nothing
                         }
                       ]
        }


-- Tool Call Frame (AF)
--
-- AlayaCore emits TWO AF frames per tool call (wire protocol):
--   * start frame:    {id, call_id, name}            — announces the tool name
--   * complete frame: {id, call_id, input}           — full arguments (name omitted)
-- Replayed history carries the full {id, call_id, name, input} in one frame.
-- (id is the history id; call_id pairs the call with its UF.)
-- The start frame creates the ToolCall + message window; the complete
-- frame only fills the input into the existing ToolCall (no second
-- message). Without this split the complete frame used to be dropped
-- (name is required by the decoder), so edit_file/write_file arguments
-- never reached the transcript.

handleToolCallFrame : SessionState -> D.Value -> Maybe String -> SessionState
handleToolCallFrame s json historyId =
    let
        toolId =
            D.decodeValue (D.field "call_id" D.string) json |> Result.toMaybe |> Maybe.withDefault ""

        toolName =
            D.decodeValue (D.field "name" D.string) json |> Result.toMaybe

        toolInput =
            D.decodeValue (D.field "input" D.value) json |> Result.toMaybe
    in
    case ( toolName, toolInput ) of
        -- Complete frame: the full arguments arrive after the start frame.
        -- The wire protocol omits the name field entirely; some adapters
        -- send it as an explicit empty string — both are handled here.
        ( Just "", Just raw ) ->
            fillToolInput s toolId raw

        ( Nothing, Just raw ) ->
            fillToolInput s toolId raw

        -- Start frame (or a full replayed frame): create the ToolCall and
        -- its message window. A replayed frame carries input too.
        ( Just name, _ ) ->
            let
                newToolCalls =
                    Dict.insert toolId
                        { id = toolId
                        , name = name
                        , input = Maybe.map (\i -> Dict.singleton "raw" i) toolInput
                        , output = Nothing
                        , isError = False
                        , started = True
                        , inputReceived = toolInput /= Nothing
                        , accumulatedDelta = Nothing
                        }
                        s.toolCalls

                newMsg =
                    { id = "tool-" ++ toolId
                    , role = Tool
                    , content = ""
                    , toolId = Just toolId
                    , toolName = Just name
                    , isError = False
                    , historyId = historyId
                    , media = Nothing
                    }
            in
            { s
                | toolCalls = newToolCalls
                , messages = s.messages ++ [ newMsg ]
            }

        -- Neither name nor input: nothing to do.
        ( Nothing, Nothing ) ->
            s


-- Complete AF frame: fill the full arguments into the existing ToolCall
-- (created by the start frame); clear any Af-streamed input text from the
-- message body — the per-tool input view renders the full arguments
-- instead of the raw stream.

fillToolInput : SessionState -> String -> D.Value -> SessionState
fillToolInput s toolId raw =
    case Dict.get toolId s.toolCalls of
        Just tc ->
            let
                newTc =
                    { tc
                        | input = Just (Dict.singleton "raw" raw)
                        , inputReceived = True
                        , accumulatedDelta = Nothing
                    }

                newToolCalls =
                    Dict.insert toolId newTc s.toolCalls

                newMsgs =
                    List.map
                        (\m ->
                            if m.toolId == Just toolId then
                                { m | content = "" }
                            else
                                m
                        )
                        s.messages
            in
            { s | toolCalls = newToolCalls, messages = newMsgs }

        Nothing ->
            s


-- Tool Result Frame (UF)

-- The authoritative tool result. Output is a JSON array of content
-- blocks (text, image, ...); text blocks are joined for display and
-- truncated to keep the transcript readable. On error, output is a
-- uniform {"code","message"} object.
handleToolResultFrame : SessionState -> D.Value -> Maybe String -> SessionState
handleToolResultFrame s json historyId =
    let
        toolId =
            D.decodeValue (D.field "call_id" D.string) json |> Result.toMaybe |> Maybe.withDefault ""

        isError =
            D.decodeValue (D.field "is_error" D.bool) json |> Result.toMaybe |> Maybe.withDefault False

        output =
            D.decodeValue (D.field "output" D.value) json |> Result.toMaybe
    in
    let
        outStr =
            if isError then
                case output of
                    Just o ->
                        let
                            code =
                                D.decodeValue (D.field "code" D.string) o
                                    |> Result.toMaybe
                                    |> Maybe.withDefault ""

                            message =
                                D.decodeValue (D.field "message" D.string) o
                                    |> Result.toMaybe
                                    |> Maybe.withDefault ""
                        in
                        if message == "" then
                            "<output received>"

                        else if code == "" then
                            message

                        else
                            code ++ ": " ++ message

                    Nothing ->
                        "<output received>"

            else
                case output of
                    Just o ->
                        let
                            text =
                                toolOutputText o
                        in
                        if String.isEmpty text then
                            "<output received>"

                        else
                            truncateToolOutput text

                    Nothing ->
                        "<output received>"

        tc =
            Dict.get toolId s.toolCalls

        -- The window header already shows the tool name and status icon,
        -- so the body carries only the raw output text — no markdown
        -- fences, no emoji prefix.
        newMsgs =
            List.map
                (\m ->
                    if m.toolId == Just toolId then
                        { m
                            | content = outStr
                            , isError = isError
                            , historyId = historyId
                        }
                    else
                        m
                )
                s.messages

        -- Authoritative UF overwrites any live Uf preview (snapshot) and
        -- ends input streaming (Af), so the header status flips to done.
        -- inputReceived is reset too, otherwise the ⏳ "running" state in
        -- toolStatus would stick after completion for tools that had input.
        newToolCalls =
            case Dict.get toolId s.toolCalls of
                Just existingTc ->
                    Dict.insert toolId
                        { existingTc | output = Nothing, accumulatedDelta = Nothing, inputReceived = False }
                        s.toolCalls

                Nothing ->
                    s.toolCalls
    in
    { s | messages = newMsgs, toolCalls = newToolCalls }


-- Extract readable text from a tool output value (array of content
-- blocks, e.g. [{"type":"text","text":"..."}, ...]).
toolOutputText : D.Value -> String
toolOutputText value =
    case D.decodeValue (D.list outputBlockText) value of
        Ok texts ->
            texts
                |> List.filter (not << String.isEmpty)
                |> String.join "\n"

        Err _ ->
            ""


outputBlockText : D.Decoder String
outputBlockText =
    D.oneOf
        [ D.field "text" D.string
        , D.succeed ""
        ]


-- Keep tool output bounded so long results do not flood the transcript.
truncateToolOutput : String -> String
truncateToolOutput text =
    if String.length text > 8000 then
        String.left 8000 text ++ "\n… (truncated)"

    else
        text


-- Tool Delta Frame (Af)

handleToolDeltaFrame : SessionState -> D.Value -> SessionState
handleToolDeltaFrame s json =
    let
        toolId =
            D.decodeValue (D.field "call_id" D.string) json |> Result.toMaybe |> Maybe.withDefault ""

        delta =
            D.decodeValue (D.field "delta" D.string) json |> Result.toMaybe |> Maybe.withDefault ""
    in
    if String.isEmpty toolId || String.isEmpty delta then
        s

    else
        case Dict.get toolId s.toolCalls of
            Just tc ->
                let
                    accumulated =
                        Maybe.withDefault "" tc.accumulatedDelta ++ delta

                    newTc =
                        { tc | accumulatedDelta = Just accumulated }

                    newToolCalls =
                        Dict.insert toolId newTc s.toolCalls

                    newMsgs =
                        List.map
                            (\m ->
                                if m.toolId == Just toolId then
                                    { m | content = accumulated }
                                else
                                    m
                            )
                            s.messages
                in
                { s
                    | toolCalls = newToolCalls
                    , messages = newMsgs
                }

            Nothing ->
                s


-- Tool Result Preview Frame (Uf)

-- Uf is an ephemeral, display-only tool result preview **snapshot**:
-- each frame replaces the previous one (never concatenated), and the
-- authoritative UF overwrites it. Unknown tool IDs are ignored — AF
-- always precedes Uf in practice (a tool must start before it streams).
handleToolPreviewFrame : SessionState -> D.Value -> SessionState
handleToolPreviewFrame s json =
    let
        toolId =
            D.decodeValue (D.field "call_id" D.string) json |> Result.toMaybe |> Maybe.withDefault ""

        text =
            D.decodeValue (D.field "text" D.string) json |> Result.toMaybe |> Maybe.withDefault ""
    in
    if String.isEmpty toolId then
        s

    else
        case Dict.get toolId s.toolCalls of
            Just tc ->
                let
                    newTc =
                        { tc | output = Just text }

                    newToolCalls =
                        Dict.insert toolId newTc s.toolCalls

                    newMsgs =
                        List.map
                            (\m ->
                                if m.toolId == Just toolId then
                                    { m | content = text }
                                else
                                    m
                            )
                            s.messages
                in
                { s
                    | toolCalls = newToolCalls
                    , messages = newMsgs
                }

            Nothing ->
                s
