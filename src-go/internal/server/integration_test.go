package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"alayaface/src-go/internal/core"
	"alayaface/src-go/internal/dirs"
	"alayaface/src-go/internal/session"
)

// ─── Fake alayacore binary ──────────────────────────────────────────
//
// internal/fakecore is a scriptable alayacore stand-in (rawio).
// It is built once in TestMain; every test points ALAYACORE_BIN at it,
// so create/resume/fork/commands/probes all run against a real
// subprocess without needing a reachable model server.

var fakeCorePath string

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "alayaface-fakecore-*")
	if err != nil {
		panic(err)
	}
	fakeCorePath = filepath.Join(tmp, "fakecore")
	cmd := exec.Command("go", "build", "-o", fakeCorePath, "alayaface/src-go/internal/fakecore")
	cmd.Dir = "../.." // module root (tests run with CWD = package dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.RemoveAll(tmp)
		panic("build fakecore: " + err.Error() + "\n" + string(out))
	}
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

// ─── Test environment ───────────────────────────────────────────────

type testEnv struct {
	t    *testing.T
	srv  *httptest.Server
	ws   *websocket.Conn
	base string
}

// newTestEnv starts a full backend (fresh HOME, fresh sessions) with a
// connected WS client. Token empty unless tokenArg is non-empty.
func newTestEnv(t *testing.T, tokenArg string) *testEnv {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALAYACORE_BIN", fakeCorePath)

	s := New("", tokenArg)
	ts := httptest.NewServer(s.Routes())
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	if tokenArg != "" {
		wsURL += "?token=" + tokenArg
	}
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		if resp != nil {
			t.Fatalf("ws dial failed (status %d): %v", resp.StatusCode, err)
		}
		t.Fatalf("ws dial failed: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	return &testEnv{t: t, srv: ts, ws: ws, base: ts.URL}
}

// rpc invokes a command and returns the raw body + HTTP status.
func (e *testEnv) rpc(t *testing.T, cmd string, args any) ([]byte, int) {
	t.Helper()
	body, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", e.base+"/rpc/"+cmd, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return data, resp.StatusCode
}

// rpcOK invokes a command expecting 200 and returns the body.
func (e *testEnv) rpcOK(t *testing.T, cmd string, args any) []byte {
	t.Helper()
	body, status := e.rpc(t, cmd, args)
	if status != http.StatusOK {
		t.Fatalf("%s: expected 200, got %d: %s", cmd, status, body)
	}
	return body
}

// rpcErr invokes a command expecting a non-2xx error and returns {"error"}.
func (e *testEnv) rpcErr(t *testing.T, cmd string, args any) string {
	t.Helper()
	body, status := e.rpc(t, cmd, args)
	if status >= 200 && status < 300 {
		t.Fatalf("%s: expected error status, got %d: %s", cmd, status, body)
	}
	var errBody struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &errBody); err != nil {
		t.Fatalf("%s: error body not JSON: %s", cmd, body)
	}
	return errBody.Error
}

// createSession runs create_session and returns the new session id.
func (e *testEnv) createSession(t *testing.T) string {
	t.Helper()
	body := e.rpcOK(t, "create_session", map[string]any{"binaryPath": "", "configPath": "", "toolConfirm": nil, "preset": "Simple"})
	var id string
	if err := json.Unmarshal(body, &id); err != nil {
		t.Fatalf("create_session: bad id body %q: %v", body, err)
	}
	return id
}

// waitSessionFile blocks until fakecore has written <sid>/session.alaya
// on disk. resume_session checks the file BEFORE the in-memory
// "Session is already active" guard, and fakecore writes the file
// asynchronously during boot — so any test asserting the double-resume
// guard must wait for the file first or it races (flaky "Session file
// not found" instead of "Session is already active").
func waitSessionFile(t *testing.T, sid string) {
	t.Helper()
	path := filepath.Join(dirs.AlayafaceDir(), "sessions", sid, "session.alaya")
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("session.alaya not written for %s", sid)
}

// waitEvent reads WS events until one of type typ matches pred (or a
// 6s deadline). Non-matching events are drained. Single read deadline:
// gorilla connections cannot be re-read after a read error, so a
// deadline hit fails the test (fine for deterministic fakecore tests).
func (e *testEnv) waitEvent(t *testing.T, typ string, pred func(payload map[string]any) bool) map[string]any {
	t.Helper()
	return e.collectUntil(t, typ, pred, nil)
}

// collectUntil reads WS events, calling collect (if given) for each,
// until an event of type typ matches pred. Returns the matching payload.
func (e *testEnv) collectUntil(t *testing.T, typ string, pred func(payload map[string]any) bool, collect func(typ string, payload map[string]any)) map[string]any {
	t.Helper()
	e.ws.SetReadDeadline(time.Now().Add(6 * time.Second))
	for {
		_, msg, err := e.ws.ReadMessage()
		if err != nil {
			t.Fatalf("ws read while waiting for %s: %v", typ, err)
		}
		var ev struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal(msg, &ev); err != nil {
			continue
		}
		if collect != nil {
			collect(ev.Type, ev.Payload)
		}
		if ev.Type == typ && (pred == nil || pred(ev.Payload)) {
			return ev.Payload
		}
	}
}

// ─── Conversation flow: create → prompt → stream → close ───────────

func TestIntegrationConversationFlow(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)

	// Session start: core-status connected, plus an SM task frame.
	status := e.waitEvent(t, "core-status", func(p map[string]any) bool {
		return p["session_id"] == sid && p["connected"] == true
	})
	if status["message"] == "" {
		t.Error("core-status connected message should be non-empty")
	}
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "SM" && js != nil && js["type"] == "task"
	})

	// Send a prompt.
	e.rpcOK(t, "alayacore_send_prompt", map[string]any{
		"sessionId": sid, "text": "hello", "media": []any{},
	})

	// User echo: tlv-frame with content_type set to the content item's type.
	echoPayload := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		return p["tag"] == "UX" && p["content_type"] == "text"
	})
	if echoPayload["content"] != "hello" {
		t.Errorf("echo content = %v, want hello", echoPayload["content"])
	}
	if echoPayload["history_id"] == nil {
		t.Error("echo should carry the history id from the JSON \"id\"")
	}

	// Streaming deltas: collect everything until the AX terminator.
	// Expected order (fakecore replies reasoning first, then text deltas,
	// then empty AX terminators): reasoning, text, text — as tlv-delta
	// ONLY (never tlv-frame for Ax).
	var deltas []string
	var badFrameTags []string
	at := e.collectUntil(t, "tlv-frame", func(p map[string]any) bool { return p["tag"] == "AX" }, func(typ string, p map[string]any) {
		tag, _ := p["tag"].(string)
		switch typ {
		case "tlv-delta":
			deltas = append(deltas, p["content_type"].(string)+":"+p["content"].(string))
		case "tlv-frame":
			if tag == "Ax" {
				badFrameTags = append(badFrameTags, tag)
			}
		}
	})
	if len(badFrameTags) > 0 {
		t.Errorf("Ax must emit tlv-delta only, got tlv-frame for %v", badFrameTags)
	}
	want := []string{"reasoning:Thinking about it...", "text:Hello", "text: world"}
	if strings.Join(deltas, "|") != strings.Join(want, "|") {
		t.Errorf("deltas = %v, want %v", deltas, want)
	}
	// AX text terminator: tlv-frame with empty content (delta mode).
	if at["content"] != "" || at["content_type"] != "text" {
		t.Errorf("AX content = %v/%v, want empty text terminator", at["content"], at["content_type"])
	}

	// AX reasoning terminator arrives after it.
	ar := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		return p["tag"] == "AX" && p["content_type"] == "reasoning"
	})
	if ar["content"] != "" {
		t.Errorf("AX reasoning content = %v, want empty", ar["content"])
	}

	// Close: session killed, core-status disconnected, manager emptied.
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})
	e.waitEvent(t, "core-status", func(p map[string]any) bool {
		return p["session_id"] == sid && p["connected"] == false
	})
	if msg := e.rpcErr(t, "alayacore_send_prompt", map[string]any{"sessionId": sid, "text": "x"}); msg != "Session not found" {
		t.Errorf("send after close = %q, want 'Session not found'", msg)
	}
}

// ─── Command roundtrips: model_set / write_session_models / confirm / mcp / cancel ─

func TestIntegrationCommandRoundtrips(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)

	// model_set: CO must carry the injected command name and echoed id.
	e.rpcOK(t, "alayacore_model_set", map[string]any{"sessionId": sid, "modelId": 7})
	co := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "CO" && js != nil && js["name"] == "model_set"
	})
	js := co["json"].(map[string]any)
	if js["result"].(map[string]any)["modelId"] != "7" {
		t.Errorf("model_set result = %v, want modelId 7", js["result"])
	}

	// write_session_models: the adapter writes the session's model.conf and
	// then waits for model_load's CO (fakecore answers it like the real core).
	const modelConf = "name: \"x\"\nprotocol_type: \"openai\"\nbase_url: \"http://x/v1\"\nmodel_name: \"m\"\n"
	e.rpcOK(t, "alayacore_write_session_models", map[string]any{"sessionId": sid, "config": modelConf})
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "CO" && js != nil && js["name"] == "model_load"
	})
	confPath := filepath.Join(dirs.AlayafaceDir(), "sessions", sid, "config", "model.conf")
	if got, err := os.ReadFile(confPath); err != nil || string(got) != modelConf {
		t.Errorf("model.conf = %q, %v; want %q", got, err, modelConf)
	}

	// tool_confirm (allowed=true → command name tool_confirm).
	e.rpcOK(t, "alayacore_confirm", map[string]any{"sessionId": sid, "id": "tool-1", "allowed": true})
	co2 := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "CO" && js != nil && js["name"] == "tool_confirm"
	})
	out := co2["json"].(map[string]any)["result"].(map[string]any)
	if out["call_id"] != "tool-1" || out["allowed"] != true {
		t.Errorf("tool_confirm result = %v", out)
	}

	// tool_decline (allowed=false → command name tool_decline).
	e.rpcOK(t, "alayacore_confirm", map[string]any{"sessionId": sid, "id": "tool-2", "allowed": false})
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "CO" && js != nil && js["name"] == "tool_decline"
	})

	// mcp_decline + mcp_skip.
	e.rpcOK(t, "alayacore_mcp_decline", map[string]any{"sessionId": sid, "server": "srv-a"})
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "CO" && js != nil && js["name"] == "mcp_decline"
	})
	e.rpcOK(t, "alayacore_mcp_cancel", map[string]any{"sessionId": sid})
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "CO" && js != nil && js["name"] == "mcp_skip"
	})

	// cancel.
	e.rpcOK(t, "alayacore_cancel", map[string]any{"sessionId": sid})
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "CO" && js != nil && js["name"] == "cancel"
	})

	// Errors: unknown session.
	if msg := e.rpcErr(t, "alayacore_model_set", map[string]any{"sessionId": "nope", "modelId": 1}); msg != "Session not found" {
		t.Errorf("model_set on unknown session = %q", msg)
	}
}

// ─── MCP OAuth: the callback answers the pending authorization ──────
//
// AlayaCore v20 renamed the command that carries the authorization code
// (`mcp_confirm` → `mcp_authorize`) and shipped no alias, so an adapter still
// sending the old name gets REQUEST_UNKNOWN_COMMAND and the server is never
// authorized — silently, because the browser half of the flow succeeded and the
// user sees "Authorization Successful". The command is not typed by anyone: this
// backend writes it from its own callback handler, so nothing in the UI shows the
// refusal. Driving the flow end to end (fill URL → HTTP callback → CI frame → CO)
// is the only place the wire name is observable.
//
// The decline half is asserted too: a mismatched `state` must settle MCP init
// with mcp_decline rather than leave the server pending forever.

// startMcpFlow runs fill_mcp_auth_url (the form that starts the callback
// listener without opening a browser) and returns the state + callback URL the
// provider would redirect back to.
func startMcpFlow(t *testing.T, e *testEnv, sid, server string) (state, callback string) {
	t.Helper()
	body := e.rpcOK(t, "fill_mcp_auth_url", map[string]any{
		"sessionId":  sid,
		"serverName": server,
		"authUrl":    "https://example.invalid/authorize?redirect_uri={{redirect_uri}}&state={{state}}",
	})
	var filled string
	if err := json.Unmarshal(body, &filled); err != nil {
		t.Fatalf("fill_mcp_auth_url: bad body %q: %v", body, err)
	}
	u, err := url.Parse(filled)
	if err != nil {
		t.Fatalf("filled auth url %q: %v", filled, err)
	}
	// The placeholders are filled with a real redirect_uri (query-escaped, so
	// Query().Get decodes it back) and the state this callback server expects.
	state = u.Query().Get("state")
	callback = u.Query().Get("redirect_uri")
	if state == "" || !strings.HasPrefix(callback, "http://127.0.0.1:") {
		t.Fatalf("filled auth url carries no state/callback: %q", filled)
	}
	return state, callback
}

// completeMcpCallback is the browser coming back: one GET on the callback URL.
func completeMcpCallback(t *testing.T, callback, query string) {
	t.Helper()
	resp, err := http.Get(callback + "?" + query)
	if err != nil {
		t.Fatalf("callback request: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
}

func TestIntegrationMcpAuthorizeCompletesTheFlow(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)

	state, callback := startMcpFlow(t, e, sid, "srv-a")
	completeMcpCallback(t, callback, "code=the-code&state="+state)

	// The first CO on this session's wire is the flow's answer: nothing else
	// sends a command here. Matching on the TAG rather than on the name is what
	// makes a rename show up as this message instead of a 6s wait timeout.
	co := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		return p["tag"] == "CO"
	})
	js := co["json"].(map[string]any)
	if js["name"] != "mcp_authorize" {
		t.Fatalf("the OAuth callback sent %q — AlayaCore v20 renamed it to mcp_authorize and ships no alias, so the core refuses it and the server is never authorized: %v", js["name"], js)
	}
	if js["is_error"] == true {
		t.Fatalf("mcp_authorize was refused: %v", js["result"])
	}
	if got := js["result"].(map[string]any)["server"]; got != "srv-a" {
		t.Errorf("mcp_authorize result = %v, want server srv-a", js["result"])
	}
}

func TestIntegrationMcpAuthorizeStateMismatchDeclines(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)

	state, callback := startMcpFlow(t, e, sid, "srv-b")
	completeMcpCallback(t, callback, "code=the-code&state=not-"+state)

	co := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		return p["tag"] == "CO"
	})
	js := co["json"].(map[string]any)
	if js["name"] != "mcp_decline" {
		t.Fatalf("a mismatched state answered with %q, want mcp_decline: %v", js["name"], js)
	}
	if got := js["result"].(map[string]any)["server"]; got != "srv-b" {
		t.Errorf("mcp_decline result = %v, want server srv-b", got)
	}
}

// ─── Fork: source session → history → new session with session file ─

func TestIntegrationForkSession(t *testing.T) {
	e := newTestEnv(t, "")
	src := e.createSession(t)
	e.waitEvent(t, "core-status", func(p map[string]any) bool {
		return p["session_id"] == src && p["connected"] == true
	})

	// Fork up to the fake's history id.
	body := e.rpcOK(t, "fork_session", map[string]any{
		"sourceSessionId": src, "historyId": "hist-1", "binaryPath": "",
	})
	var newID string
	if err := json.Unmarshal(body, &newID); err != nil {
		t.Fatalf("fork_session: bad id body %q", body)
	}
	if newID == "" || newID == src {
		t.Fatalf("fork returned invalid id %q", newID)
	}

	// The fork CO arrives with the injected command name.
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["tag"] == "CO" && js != nil && js["name"] == "fork"
	})

	// New session connected; session file exists on disk.
	e.waitEvent(t, "core-status", func(p map[string]any) bool {
		return p["session_id"] == newID && p["connected"] == true
	})
	file := filepath.Join(dirs.AlayafaceDir(), "sessions", newID, "session.alaya")
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("forked session file missing: %v", err)
	}

	// list_session_dirs shows both sessions, newest (forked) first.
	dirsBody := e.rpcOK(t, "list_session_dirs", map[string]any{})
	var list []map[string]any
	if err := json.Unmarshal(dirsBody, &list); err != nil {
		t.Fatalf("list_session_dirs: %s", dirsBody)
	}
	if len(list) != 2 {
		t.Fatalf("list_session_dirs len = %d, want 2: %s", len(list), dirsBody)
	}
	// Both sessions must be listed. Ordering is by dir mtime;
	// same-second timestamps make it ambiguous, so assert set membership
	// (matches Rust, which has the same granularity ambiguity).
	ids := map[string]bool{}
	for _, item := range list {
		ids[item["id"].(string)] = true
	}
	if !ids[src] || !ids[newID] {
		t.Errorf("list_session_dirs missing src/new: %s", dirsBody)
	}
}

// ─── Models: cache / live session / probe fallback ──────────────────

func TestIntegrationListModels(t *testing.T) {
	// No sessions → probe fallback (temp fakecore, stdin closed).
	e := newTestEnv(t, "")
	body := e.rpcOK(t, "list_models", map[string]any{"binaryPath": "", "configPath": ""})
	var models []map[string]any
	if err := json.Unmarshal(body, &models); err != nil {
		t.Fatalf("list_models (probe): %s", body)
	}
	if len(models) != 2 || models[0]["name"] != "fake-model-1" {
		t.Fatalf("list_models (probe) = %s", body)
	}

	// Live session: cache or model_load path — result must be the same.
	e2 := newTestEnv(t, "")
	sid := e2.createSession(t)
	e2.waitEvent(t, "core-status", func(p map[string]any) bool {
		return p["session_id"] == sid && p["connected"] == true
	})
	body = e2.rpcOK(t, "list_models", map[string]any{"binaryPath": "", "configPath": ""})
	if err := json.Unmarshal(body, &models); err != nil {
		t.Fatalf("list_models (live): %s", body)
	}
	if len(models) != 2 {
		t.Fatalf("list_models (live) = %s", body)
	}
	// Second call must come from cache.
	if body2 := e2.rpcOK(t, "list_models", map[string]any{"binaryPath": "", "configPath": ""}); !bytes.Equal(body, body2) {
		t.Errorf("cached list_models differs: %s vs %s", body, body2)
	}
}

func TestIntegrationListDefaultModels(t *testing.T) {
	e := newTestEnv(t, "")
	body := e.rpcOK(t, "list_default_models", map[string]any{"binaryPath": "", "preset": "Simple"})
	var res struct {
		Models   []map[string]any `json:"models"`
		ActiveID *int             `json:"active_id"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("list_default_models: %s", body)
	}
	if len(res.Models) != 2 || res.Models[0]["name"] != "fake-model-1" {
		t.Fatalf("list_default_models = %s", body)
	}
	// No runtime.conf yet → no default model (active_id null).
	if res.ActiveID != nil {
		t.Fatalf("active_id = %v, want null without runtime.conf", *res.ActiveID)
	}
}

// ─── set_default_model: probe model_set persists the default ────────

func TestIntegrationSetDefaultModel(t *testing.T) {
	e := newTestEnv(t, "")
	// Unknown preset is rejected.
	if msg := e.rpcErr(t, "set_default_model", map[string]any{"preset": "nope", "modelId": 0}); msg == "" {
		t.Fatal("expected error for unknown preset")
	}
	// fakecore answers model_set with CO ok echoing the id AND writes
	// runtime.conf (active_model: fake-model-<id>) into the preset dir —
	// mirroring real alayacore, so the preset's default model persists.
	body := e.rpcOK(t, "set_default_model", map[string]any{"preset": "Simple", "modelId": 1})
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("set_default_model: %s", body)
	}
	if out["modelId"] != "1" {
		t.Fatalf("set_default_model output = %s, want echoed id", body)
	}

	// The default now shows up in list_default_models as active_id.
	body = e.rpcOK(t, "list_default_models", map[string]any{"binaryPath": "", "preset": "Simple"})
	var res struct {
		Models   []map[string]any `json:"models"`
		ActiveID *int             `json:"active_id"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("list_default_models: %s", body)
	}
	if res.ActiveID == nil || *res.ActiveID != 1 {
		t.Fatalf("active_id = %v, want 1 (fake-model-1), models=%s", res.ActiveID, body)
	}
}

// ─── sync_default_models: success + error paths via probe ───────────

func TestIntegrationSyncDefaultModels(t *testing.T) {
	e := newTestEnv(t, "")
	const modelConf = "name: \"new-model\"\nprotocol_type: \"openai\"\nbase_url: \"http://x/v1\"\nmodel_name: \"m\"\n"

	// Success: the candidate is validated in a throwaway config dir, then
	// written to the preset. The response is the list that was loaded.
	body := e.rpcOK(t, "sync_default_models", map[string]any{
		"binaryPath": "", "preset": "Simple", "config": modelConf,
	})
	var out struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("sync_default_models success: %s", body)
	}
	if len(out.Models) != 1 || out.Models[0]["name"] != "new-model" {
		t.Errorf("sync_default_models output = %s", body)
	}
	confPath := filepath.Join(dirs.PresetDir("Simple"), "model.conf")
	if got, err := os.ReadFile(confPath); err != nil || string(got) != modelConf {
		t.Errorf("preset model.conf = %q, %v; want %q", got, err, modelConf)
	}

	// A candidate the core refuses leaves the user's file untouched: the
	// validation happens in a scratch dir, so nothing is written before the
	// answer. (This is the guarantee :model_sync's validate-then-persist had.)
	before, _ := os.ReadFile(confPath)
	if msg := e.rpcErr(t, "sync_default_models", map[string]any{
		"binaryPath": "", "preset": "Simple", "config": "invalid: true\n",
	}); msg != "invalid config" {
		t.Errorf("sync_default_models error = %q, want 'invalid config'", msg)
	}
	after, _ := os.ReadFile(confPath)
	if string(after) != string(before) {
		t.Errorf("a refused candidate changed model.conf: %q → %q", before, after)
	}
}

// ─── Resume + delete session dir ────────────────────────────────────

func TestIntegrationResumeAndDeleteSession(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)
	// Wait until fakecore has fully started: the startup SM task frame
	// is emitted AFTER the session file is written, so receiving it
	// guarantees session.alaya exists on disk.
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == sid && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})

	// Resume the on-disk session dir → fresh session id, connected.
	body := e.rpcOK(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""})
	var newID string
	if err := json.Unmarshal(body, &newID); err != nil {
		t.Fatalf("resume_session: %s", body)
	}
	if newID == sid {
		t.Fatal("resume returned the same id")
	}
	// Wait until the resumed fakecore finished startup writes (SM task
	// frame is emitted after session.alaya is written) so the delete
	// below cannot race with the child recreating files.
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == newID && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})

	// Double-resume of the same dir must fail.
	if msg := e.rpcErr(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""}); msg != "Session is already active" {
		t.Errorf("double resume = %q, want 'Session is already active'", msg)
	}

	// Delete the session dir: the dir is removed. Rust parity: the
	// resumed session (different id, same dir) is NOT closed by
	// delete_session_dir — it only closes by the passed session id —
	// so newID stays alive and can be closed explicitly.
	e.rpcOK(t, "delete_session_dir", map[string]any{"sessionId": sid})
	dirsBody := e.rpcOK(t, "list_session_dirs", map[string]any{})
	var list []map[string]any
	if err := json.Unmarshal(dirsBody, &list); err != nil {
		t.Fatalf("list_session_dirs: %s", dirsBody)
	}
	for _, item := range list {
		if item["id"] == sid {
			t.Fatalf("session dir %s still listed after delete", sid)
		}
	}
	// The resumed session survives (matches Rust); close it explicitly.
	e.rpcOK(t, "close_session", map[string]any{"sessionId": newID})
	if msg := e.rpcErr(t, "close_session", map[string]any{"sessionId": newID}); msg != "Session not found" {
		t.Errorf("second close after delete = %q, want 'Session not found'", msg)
	}
}

// TestIntegrationResumeKeepsSpawnArgs: the capability envelope of a
// session (tool_confirm, builtin_tools restriction, system prompt, work
// dir) must survive close + resume — a Plan Session with NO tools must
// not come back with ALL tools after a restart.
func TestIntegrationResumeKeepsSpawnArgs(t *testing.T) {
	e := newTestEnv(t, "")

	// Boot frame of a session created with a restricted envelope.
	waitBoot := func(sid string, want map[string]any) {
		t.Helper()
		e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
			js, _ := p["json"].(map[string]any)
			if p["session_id"] != sid || p["tag"] != "SM" || js == nil || js["type"] != "task" {
				return false
			}
			data, _ := js["data"].(map[string]any)
			if data == nil {
				return false
			}
			for k, v := range want {
				if data[k] != v {
					return false
				}
			}
			return true
		})
	}

	workDir := filepath.Join(t.TempDir(), "plan-work")
	body := e.rpcOK(t, "create_session", map[string]any{
		"binaryPath":   "",
		"configPath":   "",
		"toolConfirm":  "allow",
		"preset":       "Simple",
		"builtinTools": "", // explicitly NO builtin tools (Plan Session)
		"systemPrompt": "planner-hint",
		"workDir":      workDir,
	})
	var sid string
	if err := json.Unmarshal(body, &sid); err != nil {
		t.Fatalf("create_session: %s", body)
	}
	waitBoot(sid, map[string]any{
		"tool_confirm":      "allow",
		"builtin_tools":     "",
		"builtin_tools_set": true,
		"system":            "planner-hint",
		"cwd":               workDir,
	})

	// The spawn args were persisted next to the session.
	spawnFile := filepath.Join(dirs.AlayafaceDir(), "sessions", sid, "session.spawn.json")
	if _, err := os.Stat(spawnFile); err != nil {
		t.Fatalf("session.spawn.json missing: %v", err)
	}

	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})

	// Resume WITHOUT passing workDir (the frontend omits it) — the
	// persisted envelope must be re-applied.
	resumeBody := e.rpcOK(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""})
	var newID string
	if err := json.Unmarshal(resumeBody, &newID); err != nil {
		t.Fatalf("resume_session: %s", resumeBody)
	}
	waitBoot(newID, map[string]any{
		"tool_confirm":      "allow",
		"builtin_tools":     "",
		"builtin_tools_set": true,
		"system":            "planner-hint",
		"cwd":               workDir,
	})
	e.rpcOK(t, "close_session", map[string]any{"sessionId": newID})

	// A legacy session without spawn.json resumes with the old behavior
	// (no restrictions): build one by deleting the file.
	legacyID := e.createSession(t)
	waitBoot(legacyID, map[string]any{"builtin_tools_set": false})
	os.Remove(filepath.Join(dirs.AlayafaceDir(), "sessions", legacyID, "session.spawn.json"))
	e.rpcOK(t, "close_session", map[string]any{"sessionId": legacyID})
	resumeBody = e.rpcOK(t, "resume_session", map[string]any{"sessionId": legacyID, "binaryPath": ""})
	var legacyNewID string
	if err := json.Unmarshal(resumeBody, &legacyNewID); err != nil {
		t.Fatalf("resume legacy: %s", resumeBody)
	}
	// No --builtin-tools flag → boot frame has builtin_tools_set=false.
	waitBoot(legacyNewID, map[string]any{"builtin_tools_set": false})
	e.rpcOK(t, "close_session", map[string]any{"sessionId": legacyNewID})
}

// TestIntegrationReasoningLevelSpawn: create_session spawns alayacore
// with --reasoning-level=<n> — resolved from the preset's settings.conf
// (default 1) unless an explicit per-session override is passed. The
// level is persisted in session.spawn.json so resume_session re-applies
// it (level 0 = "Off" must survive the round-trip).
func TestIntegrationReasoningLevelSpawn(t *testing.T) {
	e := newTestEnv(t, "")

	waitBootLevel := func(sid string, want float64) {
		t.Helper()
		e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
			js, _ := p["json"].(map[string]any)
			if p["session_id"] != sid || p["tag"] != "SM" || js == nil || js["type"] != "task" {
				return false
			}
			data, _ := js["data"].(map[string]any)
			return data != nil && data["reasoning_level"] == want
		})
	}

	// Default: preset Simple's seed reasoning_level = 1 (Balanced).
	sid := e.createSession(t)
	waitBootLevel(sid, 1)
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})

	// Preset setting wins: sync Simple → 2 (Deep), then create.
	e.rpcOK(t, "sync_global_settings", map[string]any{
		"config": `{"reasoning_level":2}`,
		"preset": "Simple",
	})
	sid = e.createSession(t)
	waitBootLevel(sid, 2)
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})

	// An explicit per-session override wins (0 = Off, valid).
	body := e.rpcOK(t, "create_session", map[string]any{
		"binaryPath": "", "configPath": "", "toolConfirm": nil,
		"preset": "Simple", "reasoningLevel": 0,
	})
	var sid0 string
	if err := json.Unmarshal(body, &sid0); err != nil {
		t.Fatalf("create with reasoningLevel 0: %s", body)
	}
	waitBootLevel(sid0, 0)
	// The override is persisted; resume re-applies 0 (not the preset's 2).
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid0})
	waitSessionFile(t, sid0)
	resumeBody := e.rpcOK(t, "resume_session", map[string]any{"sessionId": sid0, "binaryPath": ""})
	var resumedID string
	if err := json.Unmarshal(resumeBody, &resumedID); err != nil {
		t.Fatalf("resume: %s", resumeBody)
	}
	waitBootLevel(resumedID, 0)
	e.rpcOK(t, "close_session", map[string]any{"sessionId": resumedID})

	// Out-of-range explicit level is rejected before spawning.
	if msg := e.rpcErr(t, "create_session", map[string]any{
		"binaryPath": "", "configPath": "", "toolConfirm": nil,
		"preset": "Simple", "reasoningLevel": 3,
	}); msg != "Reasoning level must be 0, 1 or 2" {
		t.Fatalf("invalid reasoningLevel = %q, want rejection", msg)
	}
}

// TestIntegrationCloseAllSessionsReclaimsOnPageLoad: a page refresh
// leaves the backend holding session handles whose windows are gone —
// resume then fails with "Session is already active" until the backend
// restarts. The frontend fires close_all_sessions on page load to
// reclaim them (graceful close, history kept on disk).
func TestIntegrationCloseAllSessionsReclaimsOnPageLoad(t *testing.T) {
	e := newTestEnv(t, "")
	sid1 := e.createSession(t)
	sid2 := e.createSession(t)
	// resume_session's "already active" guard only fires after the
	// on-disk session.alaya check passes; fakecore writes it during
	// boot, so wait for both files before the assertion.
	waitSessionFile(t, sid1)
	waitSessionFile(t, sid2)

	// Both are active: a direct resume must be rejected.
	if msg := e.rpcErr(t, "resume_session", map[string]any{"sessionId": sid1, "binaryPath": ""}); msg != "Session is already active" {
		t.Fatalf("pre-reclaim double resume = %q, want 'Session is already active'", msg)
	}

	// Page load: reclaim ALL active sessions.
	e.rpcOK(t, "close_all_sessions", map[string]any{})

	// Old handles are gone.
	for _, sid := range []string{sid1, sid2} {
		if msg := e.rpcErr(t, "close_session", map[string]any{"sessionId": sid}); msg != "Session not found" {
			t.Errorf("close %s after close_all_sessions = %q, want 'Session not found'", sid, msg)
		}
	}

	// Resume now works again (history preserved on disk) — this is the
	// exact flow that used to require a backend restart.
	for _, sid := range []string{sid1, sid2} {
		body := e.rpcOK(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""})
		var newID string
		if err := json.Unmarshal(body, &newID); err != nil {
			t.Fatalf("resume_session after close_all_sessions: %s", body)
		}
		e.rpcOK(t, "close_session", map[string]any{"sessionId": newID})
	}
}

// TestIntegrationCloseAllSessionsScopedByClient: close_all_sessions
// with a clientId must reclaim only THAT client's sessions — another
// client's live sessions survive (multi-client LAN/SSH scenario; a
// second tab's page load must not kill the first tab's sessions). An
// empty clientId (legacy client) still closes everything.
func TestIntegrationCloseAllSessionsScopedByClient(t *testing.T) {
	e := newTestEnv(t, "")

	createFor := func(client string) string {
		t.Helper()
		body := e.rpcOK(t, "create_session", map[string]any{
			"binaryPath": "", "configPath": "", "toolConfirm": nil, "clientId": client, "preset": "Simple",
		})
		var id string
		if err := json.Unmarshal(body, &id); err != nil {
			t.Fatalf("create_session: %s", body)
		}
		return id
	}
	sidA := createFor("client-a")
	sidB := createFor("client-b")
	// B's session.alaya is written asynchronously by fakecore; the
	// double-resume guard below only fires once the file exists.
	waitSessionFile(t, sidB)

	// A page load for client A reclaims only A's session.
	e.rpcOK(t, "close_all_sessions", map[string]any{"clientId": "client-a"})
	if msg := e.rpcErr(t, "close_session", map[string]any{"sessionId": sidA}); msg != "Session not found" {
		t.Errorf("client A's session after its reclaim = %q, want 'Session not found'", msg)
	}
	// B's session is still active (resume is rejected).
	if msg := e.rpcErr(t, "resume_session", map[string]any{"sessionId": sidB, "binaryPath": ""}); msg != "Session is already active" {
		t.Errorf("client B's session after A's reclaim = %q, want 'Session is already active'", msg)
	}

	// B's own page load reclaims B's session.
	e.rpcOK(t, "close_all_sessions", map[string]any{"clientId": "client-b"})
	if msg := e.rpcErr(t, "close_session", map[string]any{"sessionId": sidB}); msg != "Session not found" {
		t.Errorf("client B's session after its reclaim = %q, want 'Session not found'", msg)
	}

	// Empty clientId (legacy client) closes everything.
	sidC := createFor("client-c")
	e.rpcOK(t, "close_all_sessions", map[string]any{})
	if msg := e.rpcErr(t, "close_session", map[string]any{"sessionId": sidC}); msg != "Session not found" {
		t.Errorf("legacy close_all_sessions did not close everything: %q", msg)
	}
}

// ─── Graceful close (save + EOF + natural exit) ─────────────────────

func TestIntegrationGracefulCloseSavesSession(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)

	// Wait until fakecore finished startup: the startup SM task frame is
	// emitted AFTER the session file is written.
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == sid && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})

	sessionFile := filepath.Join(dirs.AlayafaceDir(), "sessions", sid, "session.alaya")
	if b, err := os.ReadFile(sessionFile); err != nil || !strings.Contains(string(b), `"version":1`) {
		t.Fatalf("session file missing before close: %v %q", err, b)
	}

	// close_session must send the CI `save` frame before EOF: fakecore
	// rewrites session.alaya with the saved marker, proving the save
	// command arrived while the child was still alive (EOF alone would
	// NOT persist — alayacore only auto-saves at task end).
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})

	b, err := os.ReadFile(sessionFile)
	if err != nil {
		t.Fatalf("read session file after graceful close: %v", err)
	}
	if !strings.Contains(string(b), `"saved":true`) {
		t.Fatalf("session file after close = %q, want save marker (graceful close did not save)", b)
	}

	// Double close still fails with the parity message.
	if msg := e.rpcErr(t, "close_session", map[string]any{"sessionId": sid}); msg != "Session not found" {
		t.Errorf("second close = %q, want 'Session not found'", msg)
	}
}

// ─── Cancel-first close (CI cancel aborts a hung task) ──────────────

func TestIntegrationCloseCancelsHungTask(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)

	// Wait until fakecore finished startup (SM task frame after the
	// session file is written).
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == sid && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})

	// Send a prompt that triggers fakecore's hang-once: the task hangs
	// (never answers) but the process keeps reading stdin and serving CI
	// commands — so a cancel-first close can abort it. Unique text keeps
	// the shared marker keyed to THIS run.
	text := "hang-once-" + fmt.Sprintf("%d", time.Now().UnixNano())
	e.rpcOK(t, "alayacore_send_prompt", map[string]any{"sessionId": sid, "text": text})

	// Wait until the task is actually hung (marker written).
	h := sha256.Sum256([]byte(text))
	marker := filepath.Join(os.TempDir(), fmt.Sprintf("alayaface-fakecore-hang-once-%x.marker", h[:8]))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("hang marker never appeared — fakecore did not enter hang mode")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// close_session runs cancel → save → EOF. The CI `cancel` must abort
	// the hung task so the process exits naturally and quickly. WITHOUT
	// cancel-first, the close would have to wait out the whole hang (the
	// old fakecore slept 30s) plus the 5s grace SIGKILL.
	start := time.Now()
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("close_session took %v — CI cancel did not abort the hung task", elapsed)
	}
}

// ─── Work-dir isolation (per-plan working directory) ────────────────

func TestIntegrationSessionWorkDir(t *testing.T) {
	e := newTestEnv(t, "")
	workDir := filepath.Join(dirs.AlayafaceDir(), "plans", "demo-1", "work")

	// create_session with workDir: the backend must create it and spawn
	// the child with it as cwd (fakecore reports cwd in the boot SM).
	sid := e.rpcOK(t, "create_session", map[string]any{
		"binaryPath": "", "configPath": "", "toolConfirm": nil, "preset": "Simple", "workDir": workDir,
	})
	var id string
	if err := json.Unmarshal(sid, &id); err != nil {
		t.Fatalf("create_session: %s", sid)
	}
	ev := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == id && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})
	js, _ := ev["json"].(map[string]any)
	data, _ := js["data"].(map[string]any)
	if cwd, _ := data["cwd"].(string); cwd != workDir {
		t.Fatalf("create_session cwd = %q, want %q", cwd, workDir)
	}
	if _, err := os.Stat(workDir); err != nil {
		t.Fatalf("workDir not created: %v", err)
	}
	e.rpcOK(t, "close_session", map[string]any{"sessionId": id})

	// resume_session with workDir: the resumed child keeps the cwd.
	body := e.rpcOK(t, "resume_session", map[string]any{"sessionId": id, "binaryPath": "", "workDir": workDir})
	var newID string
	if err := json.Unmarshal(body, &newID); err != nil {
		t.Fatalf("resume_session: %s", body)
	}
	ev2 := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == newID && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})
	js2, _ := ev2["json"].(map[string]any)
	data2, _ := js2["data"].(map[string]any)
	if cwd, _ := data2["cwd"].(string); cwd != workDir {
		t.Fatalf("resume_session cwd = %q, want %q", cwd, workDir)
	}
	e.rpcOK(t, "close_session", map[string]any{"sessionId": newID})

	// Without workDir the child keeps the backend's cwd (pre-isolation).
	sid2 := e.createSession(t)
	ev3 := e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == sid2 && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})
	js3, _ := ev3["json"].(map[string]any)
	data3, _ := js3["data"].(map[string]any)
	cwd, _ := data3["cwd"].(string)
	backendCwd, _ := os.Getwd()
	if cwd != backendCwd {
		t.Fatalf("default cwd = %q, want backend cwd %q", cwd, backendCwd)
	}
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid2})
}

// ─── Nested plan-session directories ────────────────────────────────

// Plan node sessions (create_session with planId/nodeId/originSessionId)
// must be stored NESTED under sessions/<originSessionId>/plans/<planId>/<nodeId>/
// — every plan lives inside the session that created it, and the
// sessions/ top level only ever contains plain sessions. The session
// manager (list_session_dirs) must not show plan dirs, resume must find
// the nested dir, and delete must remove it.
func TestIntegrationNestedPlanSessionDir(t *testing.T) {
	e := newTestEnv(t, "")
	sessionsRoot := filepath.Join(dirs.AlayafaceDir(), "sessions")

	// Plain sessions stay at the top level. session.alaya is written by
	// the core on boot, so wait for the boot SM before asserting.
	plainSid := e.createSession(t)
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == plainSid && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})
	if _, err := os.Stat(filepath.Join(sessionsRoot, plainSid, "session.alaya")); err != nil {
		t.Fatalf("plain session dir missing: %v", err)
	}
	e.rpcOK(t, "close_session", map[string]any{"sessionId": plainSid})

	// The ORIGIN session (a plain chat session that created the plan).
	originSid := e.createSession(t)
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == originSid && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})

	// Plan node session goes NESTED under the ORIGIN session's dir. The
	// originSessionId parameter carries the origin's REAL DIRECTORY
	// (sessions/<id> for a top-level session — P28 fix: the frontend
	// passes the directory, not the bare id, so plan children of plan
	// children stay nested too). id with '/' + spaces exercises the
	// sanitizer; create and resume must agree on the mapping.
	workDir := filepath.Join(sessionsRoot, originSid, "plans", "demo 1", "work")
	body := e.rpcOK(t, "create_session", map[string]any{
		"binaryPath": "", "configPath": "", "toolConfirm": nil,
		"preset": "Simple", "workDir": workDir, "planId": "demo 1", "nodeId": "t1/x", "originSessionId": filepath.Join(sessionsRoot, originSid),
	})
	var sid string
	if err := json.Unmarshal(body, &sid); err != nil {
		t.Fatalf("create_session: %s", body)
	}
	nestedDir := filepath.Join(sessionsRoot, originSid, "plans", "demo_1", "t1_x", sid)
	// The nested DIR (with config/) is created synchronously; the
	// session.alaya appears once the core boots.
	if _, err := os.Stat(filepath.Join(nestedDir, "config")); err != nil {
		t.Fatalf("plan session not nested at %s: %v", nestedDir, err)
	}
	// Top level must NOT contain the plan session id or a plan dir.
	if _, err := os.Stat(filepath.Join(sessionsRoot, sid)); err == nil {
		t.Fatal("plan child session must not live at the sessions top level")
	}
	if _, err := os.Stat(filepath.Join(sessionsRoot, "demo_1")); err == nil {
		t.Fatal("plan dir must not live at the sessions top level")
	}
	if _, err := os.Stat(workDir); err != nil {
		t.Fatalf("per-plan work dir not created: %v", err)
	}
	e.waitEvent(t, "tlv-frame", func(p map[string]any) bool {
		js, _ := p["json"].(map[string]any)
		return p["session_id"] == sid && p["tag"] == "SM" && js != nil && js["type"] == "task"
	})
	if _, err := os.Stat(filepath.Join(nestedDir, "session.alaya")); err != nil {
		t.Fatalf("nested session.alaya missing: %v", err)
	}

	// list_session_dirs shows only top-level SESSION dirs (the two plain
	// sessions) — never plan dirs or plan child sessions.
	var dirs1 []map[string]any
	body = e.rpcOK(t, "list_session_dirs", map[string]any{})
	if err := json.Unmarshal(body, &dirs1); err != nil {
		t.Fatalf("list_session_dirs: %s", body)
	}
	ids := map[string]bool{}
	for _, d := range dirs1 {
		ids[d["id"].(string)] = true
	}
	if len(dirs1) != 2 || !ids[plainSid] || !ids[originSid] {
		t.Fatalf("list_session_dirs = %v, want the two plain sessions %s/%s", dirs1, plainSid, originSid)
	}

	// Resume with originSessionId/planId/nodeId finds the nested dir
	// (close the live session first — double-resume is rejected).
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})
	body = e.rpcOK(t, "resume_session", map[string]any{
		"sessionId": sid, "binaryPath": "", "workDir": workDir,
		"planId": "demo 1", "nodeId": "t1/x", "originSessionId": filepath.Join(sessionsRoot, originSid),
	})
	var newID string
	if err := json.Unmarshal(body, &newID); err != nil {
		t.Fatalf("resume_session: %s", body)
	}
	if newID == sid {
		t.Fatal("resume must hand out a fresh id")
	}
	e.rpcOK(t, "close_session", map[string]any{"sessionId": newID})

	// Resume WITHOUT originSessionId/planId must NOT find it (the lookup
	// is nested-aware, not a flat fallback).
	e.rpcErr(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""})

	// Delete with originSessionId/planId/nodeId removes the nested dir.
	e.rpcOK(t, "delete_session_dir", map[string]any{"sessionId": sid, "planId": "demo 1", "nodeId": "t1/x", "originSessionId": filepath.Join(sessionsRoot, originSid)})
	if _, err := os.Stat(nestedDir); err == nil {
		t.Fatal("nested plan session dir not deleted")
	}
}

// ─── Token auth hardening ───────────────────────────────────────────

func TestIntegrationTokenAuth(t *testing.T) {
	e := newTestEnv(t, "secret-token")

	// RPC without the bearer token → 401.
	body, status := e.rpc(t, "list_presets", map[string]any{})
	if status != http.StatusUnauthorized || !strings.Contains(string(body), "unauthorized") {
		t.Fatalf("rpc without token: status %d body %s", status, body)
	}

	// WS without ?token= → dial fails with 401.
	wsURL := "ws" + strings.TrimPrefix(e.base, "http") + "/ws"
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		t.Fatal("ws without token should be rejected")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ws without token: status %v", resp)
	}

	// RPC with the token → 200 (list_presets returns the Default preset).
	req, _ := http.NewRequest("POST", e.base+"/rpc/list_presets", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret-token")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("rpc with token: status %d", resp2.StatusCode)
	}
}

// ─── The resume pre-flight: another protocol version ────────────────

// TestIntegrationResumeRefusesAnotherProtocolVersion covers the refusal that
// keeps an unloadable session file from opening a window that dies.
//
// The core aborts on such a file BEFORE it writes any frame, so without the
// pre-flight the user gets: a window, "Connection closed", and — worse — a
// registered session whose directory then answers every retry with "Session is
// already active". Refusing up front turns that into one readable error,
// repeatable, and nothing registered.
func TestIntegrationResumeRefusesAnotherProtocolVersion(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)
	waitSessionFile(t, sid)
	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})
	// Wait for the child to be GONE before replacing its file: close sends CI
	// `save`, and the dying process writes session.alaya itself. Overwriting
	// during that window races a rewrite back to the fake's JSON — which reads
	// as "no version" and would let the resume through.
	e.waitEvent(t, "core-status", func(p map[string]any) bool {
		return p["session_id"] == sid && p["connected"] == false
	})

	path := filepath.Join(dirs.AlayafaceDir(), "sessions", sid, "session.alaya")
	writeHeader := func(version int) {
		t.Helper()
		body := fmt.Sprintf("---\ncreated_at: 2026-09-08T22:26:51+08:00\nmessage_version: %d\n---\n\x00history bytes", version)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// One behind this build's pin: what a user's existing sessions look like
	// after AlayaFace ships with a newer bundled core.
	writeHeader(core.SupportedMessageVersion - 1)
	msg := e.rpcErr(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""})
	for _, want := range []string{
		fmt.Sprintf("v%d", core.SupportedMessageVersion-1),
		fmt.Sprintf("v%d", core.SupportedMessageVersion),
		"session.alaya",
		"was not modified",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q lacks %q", msg, want)
		}
	}

	// Repeatable: nothing was registered, so the second attempt must report the
	// same reason rather than the orphan-guard's "Session is already active".
	if again := e.rpcErr(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""}); again != msg {
		t.Errorf("second refusal = %q, want the same reason again (%q)", again, msg)
	}

	// A same-version header resumes: the pre-flight is a version test, not a
	// blanket ban on files it can read.
	writeHeader(core.SupportedMessageVersion)
	body := e.rpcOK(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""})
	var newID string
	if err := json.Unmarshal(body, &newID); err != nil || newID == "" {
		t.Fatalf("resume of a matching-version file: %s", body)
	}
	e.rpcOK(t, "close_session", map[string]any{"sessionId": newID})

	// And a file with NO header (what fakecore writes, and what every other
	// resume test in this file relies on) is unknown rather than refused.
	e.rpcOK(t, "close_all_sessions", map[string]any{"clientId": ""})
	if err := os.WriteFile(path, []byte(`{"version":1,"saved":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// rpcOK, not rpcErr: "not refused" here means the RPC went through and the
	// core was allowed to decide. Asserting on an error would invert the case.
	body = e.rpcOK(t, "resume_session", map[string]any{"sessionId": sid, "binaryPath": ""})
	if err := json.Unmarshal(body, &newID); err != nil || newID == "" {
		t.Fatalf("a headerless file must reach the core, not the pre-flight: %s", body)
	}
	e.rpcOK(t, "close_session", map[string]any{"sessionId": newID})
}

// ─── Core-status ordering (B5) ──────────────────────────────────────

// TestIntegrationCoreStatusOrderingImmediateExit verifies that a session
// whose child dies instantly (bad spawn) ends up with connected:false as
// its FINAL status. create_session must broadcast connected:true BEFORE
// starting the stdout reader — otherwise the reader's immediate
// disconnect broadcast can arrive first and the client would believe a
// dead session is connected (no frames, no further status updates).
func TestIntegrationCoreStatusOrderingImmediateExit(t *testing.T) {
	e := newTestEnv(t, "")

	// A binary that exits immediately after spawn (overrides the
	// fakecore path newTestEnv set).
	script := filepath.Join(t.TempDir(), "alayacore")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALAYACORE_BIN", script)

	sid := e.createSession(t)

	// Collect core-status events for this session until we have seen
	// both transitions (or a timeout — a timeout means the session was
	// reported connected and never disconnected, which is the bug).
	// The FIRST status must be connected:true — create_session emits it
	// BEFORE the reader starts, so a dying child's disconnect can never
	// arrive first and leave the client believing a dead session is
	// connected.
	sawTrue := false
	sawFalse := false
	firstConnected := "unset"
	deadline := time.Now().Add(5 * time.Second)
	for !(sawTrue && sawFalse) && time.Now().Before(deadline) {
		ev := e.collectUntil(t, "core-status", func(p map[string]any) bool {
			return p["session_id"] == sid
		}, nil)
		if firstConnected == "unset" {
			firstConnected = fmt.Sprintf("%v", ev["connected"])
		}
		if conn, _ := ev["connected"].(bool); conn {
			sawTrue = true
		} else {
			sawFalse = true
		}
	}
	if !sawTrue || !sawFalse {
		t.Fatalf("expected connected:true then connected:false for the dying session, got true=%v false=%v", sawTrue, sawFalse)
	}
	if firstConnected != "true" {
		t.Fatalf("first core-status for a dying session must be connected:true (the disconnect must follow), got %s", firstConnected)
	}
}

// ─── The core's terminal frame (protocol v12: session state "closed") ──

// TestIntegrationSessionEndsOnTheTerminalFrame pins the whole chain over a
// real subprocess: fakecore ends its output with
// SM {"type":"session","data":{"state":"closed"}} like the real core does, the
// reader reports the end FROM THAT FRAME, and the EOF which follows it stays
// quiet.
//
// Two things are being protected. The message: "Session closed by alayacore"
// says the core finished, "Connection closed" says the pipe went away, and the
// user needs the difference (the second one may carry a stderr reason, the
// first one never does). And the count: the client's plan runner fails its node
// on every connected:false it is told about, so announcing the same death twice
// reports one failure as two.
func TestIntegrationSessionEndsOnTheTerminalFrame(t *testing.T) {
	e := newTestEnv(t, "")
	sid := e.createSession(t)
	e.waitEvent(t, "core-status", func(p map[string]any) bool {
		return p["session_id"] == sid && p["connected"] == true
	})

	var ends []string
	sawFrame := false
	// The collector sees EVERY event on the way to the end status, so this is
	// where to check that the reader forwards the frame it interpreted: a
	// client that wants to render the lifecycle later must still be able to.
	note := func(typ string, payload map[string]any) {
		if typ == "core-status" && payload["session_id"] == sid && payload["connected"] == false {
			ends = append(ends, fmt.Sprintf("%v", payload["message"]))
		}
		if typ != "tlv-frame" || payload["tag"] != "SM" {
			return
		}
		js, _ := payload["json"].(map[string]any)
		if js == nil || js["type"] != "session" {
			return
		}
		if data, _ := js["data"].(map[string]any); data["state"] == "closed" {
			sawFrame = true
		}
	}

	e.rpcOK(t, "close_session", map[string]any{"sessionId": sid})
	end := e.collectUntil(t, "core-status", func(p map[string]any) bool {
		return p["session_id"] == sid && p["connected"] == false
	}, note)

	if got, want := fmt.Sprintf("%v", end["message"]), session.SessionClosedMessage; got != want {
		t.Errorf("end message = %q, want %q — the terminal frame, not EOF, must decide how a clean end is described", got, want)
	}
	if !sawFrame {
		t.Error("the SM session/closed frame must also reach the client as a tlv-frame")
	}

	// Now wait out the EOF: nothing may arrive after the one announcement.
	e.ws.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	for {
		_, msg, err := e.ws.ReadMessage()
		if err != nil {
			break // deadline: the quiet we want
		}
		var ev struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal(msg, &ev) == nil && ev.Type == "core-status" && ev.Payload["session_id"] == sid && ev.Payload["connected"] == false {
			ends = append(ends, fmt.Sprintf("%v", ev.Payload["message"]))
		}
	}
	if len(ends) != 1 {
		t.Errorf("exactly one end announcement expected, got %d: %v", len(ends), ends)
	}
}
