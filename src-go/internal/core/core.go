// Package core manages the AlayaCore subprocess.
//
// Spawns `alayacore --rawio` as a child process and provides access to
// its stdin/stdout for wire communication. Port of src-tauri/src/alayacore.rs.
package core

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"alayaface/src-go/internal/wire"
)

// SupportedMessageVersion is the alayacore wire protocol
// `message_version` this adapter implements.
//
// alayacore announces its version as the first boot frame
// (`SM {"type":"version","data":{"message_version":N,...}}`, see
// alayacore/adapter-guide/README.md). A mismatch means the wire
// format the adapter knows about has drifted from the binary the user
// installed — silently sending prompts into a binary that parses them
// differently is worse than refusing to start, so `CheckAlayacore`
// hard-fails on mismatch with the same UX as a missing binary.
//
// The number tracks the ADAPTER protocol — the tags, the SM types, and the
// states those carry — and alayacore moves it for additive changes too,
// because a client that knows only the older format has no other way to
// learn that a newer one exists (adapter-guide, "Protocol Version").
//
// v20: one command renamed, and nothing else. `:mcp_confirm` is
// `:mcp_authorize` — it does not confirm anything (the confirmation is the
// dialog the user answers before the browser opens); it carries the
// authorization code the browser produced to the flow waiting for it. The word
// "confirm" now names one thing here, the pending tool call (`:tool_confirm`).
// `:mcp_decline` and `:mcp_skip` are unchanged. No alias, following v16 and
// v19: a second name for a command on the wire is what the core's vocabulary
// doc exists to prevent, so a client still sending the old one gets
// `REQUEST_UNKNOWN_COMMAND` — which is what the number moving is for. Nothing
// in a session file changes (a file carries no commands), so the upgrade of a
// user's sessions is the frontmatter line this constant writes.
//
// v19: the wire lost its one write path into the model list — `:model_sync` is
// gone. The adapter edits `model.conf` and sends `:model_load`, which was
// always the file `:model_sync` rewrote (see this repo's model-config module,
// `src-elm/src/Session/ModelConfig.elm`).
//
// v18: `:cancel` gained one optional argument, `keep_steering` (stop the task,
// leave the queued steering to run next). The bare form every adapter sent
// before is unchanged, so this client was unaffected.
//
// v17: the command plane's vocabulary, and what a command accepts. CI is
// `{command_id, name, args}` and CO is `{command_id, result, is_error}` —
// "call_id"/"input"/"output" belong to the tool plane (AF/UF), where the id
// is the provider's tool_call_id and the payloads are typed content. Every
// CO error code is renamed into one vocabulary whose first segment says what
// a caller can do about it (REQUEST_, CONFIG_, STATE_, IO_, INTERNAL_), so
// `MODEL_NOT_FOUND` is `REQUEST_MODEL_UNKNOWN` and the fallback `ERROR` is
// `INTERNAL_UNCLASSIFIED`. A CI the agent cannot read — no command_id, or
// JSON it cannot parse — is answered with an SM error instead of a CO,
// because a CO answers exactly one request and an unreadable one has no id
// to echo; a well-formed CI without a command_id is refused rather than run.
// A command also takes exactly the arguments its usage line declares (a
// stray token is `REQUEST_INVALID_ARGS`), a canceled MCP initialization no
// longer reports per-server `failed` frames, and a stream that ends without
// a terminal event says "aborted unexpectedly" rather than "canceled".
//
// v16: the vocabulary only, with no framing change. `:mcp_cancel` is
// `:mcp_skip` ("cancel" already stops the running task); `:reason` is
// `:reasoning_level_set`; the SM that reports a reasoning-level change is
// `reasoning_level`, so no wire string means two things; the task SM's token
// count is `context_tokens`, the name the session file and this client
// already used; a tool call's id is `call_id` in the CO result too, and the
// arguments that carry an id say which one (`:fork <history_id>
// <filename>`). A short form (`q`, `r`) is an adapter's word, resolved
// before the frame is written, not a wire name.
//
// v15: the wire dropped its 4-byte length field. A frame is now one line — a
// two-byte tag, a JSON value, an LF — so the boundary rests on the value being
// one line (the encoder enforces it and the decoder checks it) instead of on a
// length a peer could get wrong. Session file bodies lost their blank line
// between frames with it: every line is one frame. The frame bound is 64MB,
// down from 2GB.
//
// v14: every content frame's value is JSON. Text and media tags collapsed
// into a 2x2 — UX/AX (content) and AF/UF (function) — with the concrete kind
// carried as a content item's "type". The history id moved from a
// NUL-delimited prefix into the frame's top-level "id" (so WrapID/UnwrapID
// are gone), and the tool-call id became "call_id" (freeing "id" to mean the
// history id everywhere). ContentMeta gained "time" (message time, persisted
// and replayed), and video fps/resolution became per-part.
//
// v13: steering is reported by a dedicated "steering" SM (queued / delivered
// / dropped / refused), replacing the "steering queued"/"steering dropped"
// notify texts and the SM error a full queue used to raise. Additive for
// adapters that ignore unknown SM types.
//
// v12: `CE` (input end) joined the tag alphabet, the `session` SM gained the
// terminal state `closed`, and `quit` (alias `q`) joined the command
// vocabulary.
//
// NOTE: the same number is written into every session file's frontmatter
// (`message_version: N`) and alayacore's loader demands an EXACT match, so a
// v16 file is refused by a v17 core before a single frame is written —
// the failure is startup exit 1 with the reason on stderr only. Users'
// existing sessions are affected by every bump, not just this one, and the
// reason is invisible in a GUI build (the core's stderr is not the terminal)
// unless this backend reads it — see the disconnect path in reader.go for
// what reaches the user.
//
// Must stay in sync with src-tauri/src/alayacore.rs::SUPPORTED_MESSAGE_VERSION
// (AGENTS.md: "two backends must stay symmetric").
const SupportedMessageVersion = 20

// SessionHeaderWindow is how far into a session file its frontmatter is
// searched. The block is eight short scalar lines, so this is generous by
// orders of magnitude; the window exists so a file with no header is reported
// as "unknown" rather than costing a read of the whole frame body.
const SessionHeaderWindow = 4096

// SessionFileMessageVersion returns the `message_version` recorded in a session
// file's frontmatter, and false when the file has no readable header carrying
// the key.
//
// false means "unknown", NOT "compatible": the caller must let the core decide,
// because the core owns the load rule. This exists to turn the ONE case
// AlayaFace can identify cheaply — a file written under a different protocol
// version, which alayacore refuses outright — into an error the user sees where
// they were acting (the Session Manager row, the owning plan window), instead of
// a window that opens, dies, and says "Connection closed".
//
// A file may legitimately have no frontmatter at all: the e2e double writes JSON
// there. That reports false and resumes, as it must.
//
// Port of alayacore.rs::session_file_message_version.
func SessionFileMessageVersion(path string) (int64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()

	scanner := bufio.NewScanner(io.LimitReader(f, SessionHeaderWindow))
	if !scanner.Scan() || strings.TrimRight(scanner.Text(), "\r") != "---" {
		return 0, false
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.TrimSpace(line) == "---" {
			return 0, false // header ended without the key
		}
		if rest, ok := strings.CutPrefix(line, "message_version:"); ok {
			var v int64
			if _, err := fmt.Sscanf(strings.TrimSpace(rest), "%d", &v); err != nil {
				return 0, false
			}
			return v, true
		}
	}
	return 0, false
}

// SessionFileRejection is the refusal for a session file this build's protocol
// pin cannot load, or nil when the file matches OR its version is unknown —
// unknown is the core's call to make, not ours.
//
// Port of alayacore.rs::session_file_rejection; read, compare and message are
// together so the DECISION is testable, not just the parsing.
func SessionFileRejection(path string) error {
	found, known := SessionFileMessageVersion(path)
	if !known || found == int64(SupportedMessageVersion) {
		return nil
	}
	return errors.New(SessionVersionRejection(path, found))
}

// SessionVersionRejection is the refusal message for a session file this pair
// cannot load.
//
// The wording is shared with Rust's `session_version_rejection`
// (scripts/check-backend-parity.sh compares the distinctive tail), and it says
// the one thing a user needs reassured about: nothing was written to their file.
// AlayaFace does not migrate or edit another program's session files.
func SessionVersionRejection(file string, found int64) string {
	return fmt.Sprintf(
		"Session file %s is alayacore protocol v%d; this AlayaFace and the alayacore it bundles speak v%d and will not load it (the file was not modified)",
		filepath.Base(file), found, SupportedMessageVersion,
	)
}

// VersionProbeTimeout is how long CheckMessageVersion waits for the
// boot version frame before giving up. The version frame is the
// FIRST thing alayacore emits on stdout (before any
// task/model/reasoning/ready SMs and before any replayed history) —
// in practice it arrives in a few ms, so 2s is generous. Anything
// slower means the binary is hung or running a different mode;
// either way we cannot trust it.
const VersionProbeTimeout = 2 * time.Second

// CoreProcess is a spawned alayacore process with its pipes.
type CoreProcess struct {
	Cmd    *exec.Cmd
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	// StderrTail holds the child's trailing stderr, collected by the pump
	// Spawn starts. The session's reader quotes it when the pipe dies.
	StderrTail *StderrTail
}

// StderrTailLines is how many trailing stderr lines a StderrTail keeps.
//
// Must stay in sync with src-tauri/src/alayacore.rs::STDERR_TAIL_LINES
// (scripts/check-backend-parity.sh compares the two).
const StderrTailLines = 20

// StderrTailMaxChars is the longest stderr line that may be put into a
// user-facing status message, counted in RUNES — the same unit Rust counts when
// it takes `STDERR_TAIL_MAX_CHARS` `chars()`, and the reason the limit is not
// in bytes: a byte slice can cut a multi-byte character in half, and the core
// prints paths that may contain one.
//
// Must stay in sync with src-tauri/src/alayacore.rs::STDERR_TAIL_MAX_CHARS.
const StderrTailMaxChars = 400

// StderrTail is the last few lines a spawned alayacore wrote to stderr.
//
// alayacore reports here everything it cannot report over the wire, because
// the wire only exists once a session has started: a session file whose
// `message_version` it will not load, an unusable config, a tool it could not
// exec. Those abort startup BEFORE the first frame is written, so all the
// adapter used to observe was stdout EOF, and the whole story the user got
// was "Connection closed". The Go backend may be reached over SSH or the LAN
// with no terminal attached at all, so the reason was written nowhere they
// could find.
//
// Port of alayacore.rs::StderrTail. Safe for concurrent use: one pump goroutine
// writes, reader goroutines read.
type StderrTail struct {
	mu    sync.Mutex
	lines []string

	// done is closed by the pump when stderr reaches EOF. stdout EOF and
	// stderr EOF are INDEPENDENT: a reader that composes its disconnect
	// message as soon as stdout ends can quote the tail before the pump has
	// drained the child's last line, which is exactly how a startup failure
	// ("session file version mismatch: …") lost its reason and read as a bare
	// "Connection closed". The reader waits on this, bounded, first.
	initOnce  sync.Once
	closeOnce sync.Once
	done      chan struct{}
}

// Finished returns the channel closed when the pump reaches EOF. Lazily
// created so the zero value (used by tests and by any caller that builds a
// tail without a pump) stays usable.
func (t *StderrTail) Finished() <-chan struct{} {
	t.initOnce.Do(func() { t.done = make(chan struct{}) })
	return t.done
}

// Close is called by the pump at EOF. Idempotent.
func (t *StderrTail) Close() {
	t.closeOnce.Do(func() {
		t.initOnce.Do(func() { t.done = make(chan struct{}) })
		close(t.done)
	})
}

// Wait gives the pump up to d to finish before the reader reads the tail.
// It returns immediately once the pump has finished, so the normal child-exit
// path costs nothing.
func (t *StderrTail) Wait(d time.Duration) {
	select {
	case <-t.Finished():
	case <-time.After(d):
	}
}

// Push records one line, dropping the oldest when full. Blank lines are
// skipped rather than stored: alayacore's stderr is line-based, an empty line
// carries no reason, and letting them in would push real lines out of the
// window.
//
// Exported for the same reason Rust's is `pub(crate)`: the reader's tests need
// a tail with content in it, and the pump stays the only production writer.
func (t *StderrTail) Push(line string) {
	trimmed := strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.lines) >= StderrTailLines {
		t.lines = t.lines[1:]
	}
	t.lines = append(t.lines, trimmed)
}

// Lines returns the recorded lines, oldest first. Empty when the child wrote
// nothing — the normal case, and one that must leave the status message
// exactly as it read before this existed.
func (t *StderrTail) Lines() []string {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, len(t.lines))
	copy(out, t.lines)
	return out
}

// startStderrPump drains a child's stderr until EOF: forward every line to
// this backend's own log, and record it in the tail.
//
// The forwarding matters. stderr used to go to the terminal directly, so a
// backend run in a foreground shell showed alayacore's output live; piping it
// without re-logging would have taken that away to fix a problem on the other
// side. log.Printf keeps both.
//
// Port of alayacore.rs::spawn_stderr_pump.
func startStderrPump(stderr io.ReadCloser, tail *StderrTail) {
	go func() {
		defer stderr.Close()
		scanner := bufio.NewScanner(stderr)
		// A core that prints one enormous line (a stack dump, a base64 blob
		// on stderr) must not be able to out-grow the default 64 KiB token and
		// silently end the scan: 1 MiB is roomier than any real line and still
		// bounded.
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			line := scanner.Text()
			log.Printf("[alayacore] %s", line)
			tail.Push(line)
		}
		// scanner.Err() is deliberately not logged as an error: the pipe
		// closing when the child exits is the normal end of this loop.
		tail.Close()
	}()
}

// Spawn starts alayacore with --rawio and returns the process + pipes.
// If configPath is non-empty, passes --config-path <configPath>.
// If sessionPath is non-empty, passes --session <sessionPath>.
// If toolConfirm is non-empty, passes --tool-confirm=<toolConfirm>.
// If builtinTools is non-nil, passes --builtin-tools=<value> — a nil
// pointer means "don't pass the flag" (alayacore default: all tools),
// while a pointer to "" means NO builtin tools (alayacore treats an
// explicitly-empty flag as an empty list; Plan Sessions use this so the
// planner physically cannot execute tools).
// If systemPrompt is non-empty, passes --system=<text> (appended to the
// default system prompt; used by Plan Sessions).
// If reasoningLevel is in 0..2, passes --reasoning-level=<n> (AlayaCore's
// initial reasoning level for the session).
// If workDir is non-empty, the child's working directory is set to it
// (per-plan isolation for Plan Mode nodes; empty = inherit the backend's
// cwd, the pre-isolation behavior).
// stderr is piped and drained into a StderrTail by a goroutine this starts,
// and every line is forwarded to the backend's own log — see StderrTail.
func Spawn(binaryPath, configPath, sessionPath, toolConfirm string, builtinTools *string, systemPrompt string, reasoningLevel int, workDir string) (*CoreProcess, error) {
	args := []string{"--rawio"}
	if configPath != "" {
		args = append(args, "--config-path", configPath)
	}
	if sessionPath != "" {
		args = append(args, "--session", sessionPath)
	}
	if toolConfirm != "" {
		args = append(args, "--tool-confirm="+toolConfirm)
	}
	if builtinTools != nil {
		args = append(args, "--builtin-tools="+*builtinTools)
	}
	if systemPrompt != "" {
		args = append(args, "--system="+systemPrompt)
	}
	if reasoningLevel >= 0 && reasoningLevel <= 2 {
		args = append(args, "--reasoning-level="+strconv.Itoa(reasoningLevel))
	}

	cmd := exec.Command(binaryPath, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	// stderr is piped and drained, not inherited: a core that dies at startup
	// says why only there (a refused session file, a bad config), and a full
	// stderr buffer would otherwise block a chatty core on write — which reads
	// exactly like a hung session.
	//
	// An explicit os.Pipe rather than cmd.StderrPipe(), because cmd.Wait()
	// closes a pipe it created itself, and reaping happens on the reader's
	// disconnect path while this pump is still draining. Losing the last
	// lines is losing the whole point of the feature: the reason. With our own
	// descriptors, Wait cannot touch the read end, and EOF arrives when the
	// child's copy of the write end goes away with it.
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	cmd.Stderr = stderrWrite
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderrRead.Close()
		_ = stderrWrite.Close()
		return nil, err
	}
	// The parent's copy of the write end is not ours to keep: holding it open
	// would mean the pipe never reaches EOF after the child exits.
	_ = stderrWrite.Close()
	stderrTail := &StderrTail{}
	startStderrPump(stderrRead, stderrTail)
	return &CoreProcess{Cmd: cmd, Stdin: stdin, Stdout: stdout, StderrTail: stderrTail}, nil
}

// FindBinary detects the alayacore binary.
//
// Resolution order:
//  1. Bundled binary (next to the running executable). The
//     recommended install layout is alayacore adjacent to the
//     alayaface-server binary (drop-in place beside it, no install
//     step). The bundled copy wins by default so a packaged install
//     always uses the alayacore that ships with it; ALAYACORE_BIN or
//     a PATH hit is the override path.
//  2. ALAYACORE_BIN environment variable
//  3. which alayacore (Unix) or where alayacore (Windows)
//  4. Known relative/absolute paths
//  5. Fallback to "alayacore" (assume in PATH)
func FindBinary() string {
	// 1. Bundled binary (next to the running executable). A 0-byte
	//    stub from an install that failed to find alayacore must NOT
	//    be picked up — the spawn would fail with a confusing exec
	//    error. The caller will see the env-var / PATH fallback take
	//    over instead.
	if bundled, ok := bundledBinaryPath(); ok {
		if info, err := os.Stat(bundled); err == nil && info.Size() > 0 {
			return bundled
		}
	}

	// 2. Check env var
	if bin := os.Getenv("ALAYACORE_BIN"); bin != "" {
		if _, err := os.Stat(bin); err == nil {
			return bin
		}
	}

	// 3. PATH lookup. exec.LookPath is the same search `which`/`where`
	// perform, but it also applies the platform rules we would get wrong by
	// hand: PATHEXT on Windows (.exe), the current-directory restriction,
	// and the executability check. Shelling out also cost a fork per call
	// (check_alayacore probes this on every app start).
	if found, err := exec.LookPath("alayacore"); err == nil {
		if abs, aerr := filepath.Abs(found); aerr == nil {
			return abs
		}
		return found
	}

	// 4. Check common locations
	for _, candidate := range []string{
		"alayacore",
		"../alayacore/alayacore",
		"./alayacore",
		"/usr/local/bin/alayacore",
		"/usr/bin/alayacore",
	} {
		if _, err := os.Stat(candidate); err == nil {
			abs, _ := filepath.Abs(candidate)
			return abs
		}
	}

	// 5. Fallback
	return "alayacore"
}

// bundledBinaryPath returns the path to the alayacore binary that
// would be picked up if the user placed it next to the running
// alayaface-server binary. Returns ok=false only when the executable
// path itself cannot be determined (rare; os.Executable can fail on
// some platforms). The caller MUST still stat the result.
func bundledBinaryPath() (string, bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	binDir := filepath.Dir(exe)
	// filepath.Dir of a bare filename is "." — a relative path that
	// depends on the caller's cwd. We treat that as no bundled path
	// so the search falls back to env var / PATH.
	if binDir == "" || binDir == "." {
		return "", false
	}
	name := "alayacore"
	if runtime.GOOS == "windows" {
		name = "alayacore.exe"
	}
	return filepath.Join(binDir, name), true
}

// CheckMessageVersion spawns alayacore briefly and verifies its
// `message_version` matches SupportedMessageVersion. Used by
// CheckAlayacore to gate the home-screen banner: a wrong version is
// just as unusable as a missing binary (the wire format has drifted),
// so the same `ok=false` UX is surfaced.
//
// The probe spawns `alayacore --rawio`, reads frames until
// `SM {"type":"version",...}` arrives or VersionProbeTimeout
// elapses, then kills the child. Config path / session / tools are
// irrelevant for the version announcement, so the probe uses the
// minimal flag set (no config dir, no session). stderr is discarded
// to avoid polluting the caller's terminal with probe-only logs.
//
// Error messages are user-facing (the home screen shows them
// verbatim), so they name the offending version when known.
//
// Port of src-tauri/src/alayacore.rs::check_message_version.
func CheckMessageVersion(binaryPath string) error {
	if binaryPath == "" {
		return errors.New("alayacore binary path is empty")
	}
	cmd := exec.Command(binaryPath, "--rawio")
	cmd.Stdin = nil // closed → alayacore sees EOF immediately
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to capture alayacore stdout: %w", err)
	}
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("alayacore could not be started to verify its protocol version: %w", err)
	}
	defer KillChild(cmd)

	if err := readVersionFrame(stdout); err != nil {
		return err
	}
	return nil
}

// readVersionFrame reads frames from r until the boot
// `SM {"type":"version",...}` arrives or VersionProbeTimeout elapses.
// Returns nil if the version matches SupportedMessageVersion;
// otherwise an error naming the observed version (or the failure
// mode). Pulled out of CheckMessageVersion so unit tests can drive
// it with a synthetic io.Reader (a real alayacore is awkward to
// mock — its wire format requires running the actual binary).
//
// r should be the OS pipe from StdoutPipe (a *os.File on Unix). We
// use SetReadDeadline so a hung alayacore cannot block ReadFull
// forever — without it, a probe that emitted a partial frame would
// hang the loop's goroutine until KillChild fires, leaking the
// child in the worst case. The deadline is re-armed on every
// iteration so it always covers the remaining probe budget.
func readVersionFrame(r io.Reader) error {
	// Arm a read deadline so a hung alayacore can't block the read
	// loop forever. ReadFull blocks on the underlying pipe; without
	// a deadline a stuck binary would hang here until KillChild
	// fires.
	if rd, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = rd.SetReadDeadline(time.Now().Add(VersionProbeTimeout))
	}

	reader := bufio.NewReader(r)
	for {
		// Re-arm the deadline — the previous ReadFull consumed
		// some of the budget; subsequent reads must respect the
		// remaining time.
		if rd, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok {
			_ = rd.SetReadDeadline(time.Now().Add(VersionProbeTimeout))
		}

		frame, err := wire.ReadFrame(reader)
		if err != nil {
			return fmt.Errorf("failed to read alayacore's boot frames: %w", err)
		}
		if frame == nil {
			// Clean EOF (ReadFrame returns (nil, nil) when the
			// header read is short) — alayacore exited without
			// announcing itself.
			return errors.New("alayacore exited before announcing its protocol version")
		}
		if frame.Tag != "SM" {
			// The version SM is the very first boot frame;
			// anything else arriving before it means a broken
			// core. Report what we saw so the user can
			// diagnose.
			preview := frame.Value
			if len(preview) > 120 {
				preview = preview[:120]
			}
			return fmt.Errorf("unexpected boot frame before version announcement: tag=%s, value=%s", frame.Tag, preview)
		}

		var env struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(frame.Value), &env); err != nil {
			return fmt.Errorf("alayacore sent a malformed version frame: %w", err)
		}
		if env.Type != "version" {
			return fmt.Errorf("expected alayacore's first frame to be 'version', got '%s'", env.Type)
		}
		var data struct {
			MessageVersion *int64  `json:"message_version"`
			CoreVersion    *string `json:"core_version"`
		}
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return fmt.Errorf("alayacore's version frame data is malformed: %w", err)
		}
		if data.MessageVersion == nil {
			return errors.New("alayacore's version frame is missing message_version")
		}
		if *data.MessageVersion != SupportedMessageVersion {
			return fmt.Errorf("alayacore message version %d is incompatible with expected version %d. Please upgrade alayacore.",
				*data.MessageVersion, SupportedMessageVersion)
		}
		return nil
	}
}

// KillChild terminates an alayacore child and reaps it. It closes stdin
// first so the child sees EOF — alayacore drains the active task (auto-saving
// at task end) and exits — then sends kill as a fallback. Safe to call from
// multiple goroutines (Wait errors are ignored; callers that may race, e.g.
// the reader's disconnect path and closeGracefully, guard it with a
// sync.Once — os/exec forbids concurrent Waits).
func KillChild(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if stdin, ok := cmd.Stdin.(io.Closer); ok {
		_ = stdin.Close()
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}
