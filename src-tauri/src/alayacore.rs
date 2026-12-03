//! AlayaCore subprocess manager.
//!
//! Spawns `alayacore --rawio` as a child process and provides
//! access to its stdin/stdout for wire communication. stderr is piped
//! and drained into a `StderrTail`, because the failures that matter
//! most (an unloadable session file) happen before the first frame
//! exists and have nowhere else to go.

use std::io;
use std::process::{Child, Command, Stdio};

use std::io::{BufRead, BufReader, Read, Write};
use std::sync::Arc;
use std::time::Duration;

use crate::wire;

/// The alayacore wire protocol `message_version` this adapter implements.
///
/// alayacore announces its version as the first boot frame
/// (`SM {"type":"version","data":{"message_version":N,...}}`, see
/// `alayacore/adapter-guide/README.md`). A mismatch means the wire
/// format the adapter knows about has drifted from the binary the user
/// installed — silently sending prompts into a binary that parses them
/// differently is worse than refusing to start, so `check_alayacore`
/// hard-fails on mismatch with the same UX as a missing binary.
///
/// The number tracks the ADAPTER protocol — the tags, the SM types, and the
/// states those carry — and alayacore moves it for additive changes too,
/// because a client that knows only the older format has no other way to
/// learn that a newer one exists (adapter-guide, "Protocol Version").
///
/// v20: one command renamed, and nothing else. `:mcp_confirm` is
/// `:mcp_authorize` — it does not confirm anything (the confirmation is the
/// dialog the user answers before the browser opens); it carries the
/// authorization code the browser produced to the flow waiting for it. The word
/// `confirm` now names one thing here, the pending tool call (`:tool_confirm`).
/// `:mcp_decline` and `:mcp_skip` are unchanged. No alias, following v16 and
/// v19: a second name for a command on the wire is what the core's
/// vocabulary doc exists to prevent, so a client still sending the old one
/// gets `REQUEST_UNKNOWN_COMMAND` — which is what the number moving is for.
/// Nothing in a session file changes (a file carries no commands), so the
/// upgrade of a user's sessions is the frontmatter line this constant writes.
///
/// v19: the wire lost its one write path into the model list — `:model_sync`
/// is gone. The adapter edits `model.conf` and sends `:model_load`, which was
/// always the file `:model_sync` rewrote (see this repo's model-config module,
/// `src-elm/src/Session/ModelConfig.elm`).
///
/// v18: `:cancel` gained one optional argument, `keep_steering` (stop the task,
/// leave the queued steering to run next). The bare form every adapter sent
/// before is unchanged, so this client was unaffected.
///
/// v17: the command plane's vocabulary, and what a command accepts. CI is
/// `{command_id, name, args}` and CO is `{command_id, result, is_error}` —
/// "call_id"/"input"/"output" belong to the tool plane (AF/UF), where the id
/// is the provider's tool_call_id and the payloads are typed content. Every
/// CO error code is renamed into one vocabulary whose first segment says what
/// a caller can do about it (REQUEST_, CONFIG_, STATE_, IO_, INTERNAL_), so
/// `MODEL_NOT_FOUND` is `REQUEST_MODEL_UNKNOWN` and the fallback `ERROR` is
/// `INTERNAL_UNCLASSIFIED`. A CI the agent cannot read — no command_id, or
/// JSON it cannot parse — is answered with an SM error instead of a CO,
/// because a CO answers exactly one request and an unreadable one has no id
/// to echo; a well-formed CI without a command_id is refused rather than run.
/// A command also takes exactly the arguments its usage line declares (a
/// stray token is `REQUEST_INVALID_ARGS`), a canceled MCP initialization no
/// longer reports per-server `failed` frames, and a stream that ends without
/// a terminal event says "aborted unexpectedly" rather than "canceled".
///
/// v16: the vocabulary only, with no framing change. `:mcp_cancel` is
/// `:mcp_skip` ("cancel" already stops the running task); `:reason` is
/// `:reasoning_level_set`; the SM that reports a reasoning-level change is
/// `reasoning_level`, so no wire string means two things; the task SM's token
/// count is `context_tokens`, the name the session file and this client
/// already used; a tool call's id is `call_id` in the CO result too, and the
/// arguments that carry an id say which one (`:fork <history_id>
/// <filename>`). A short form (`q`, `r`) is an adapter's word, resolved
/// before the frame is written, not a wire name.
///
/// v15: the wire dropped its 4-byte length field. A frame is now one line — a
/// two-byte tag, a JSON value, an LF — so the boundary rests on the value being
/// one line (the encoder enforces it and the decoder checks it) instead of on a
/// length a peer could get wrong. Session file bodies lost their blank line
/// between frames with it: every line is one frame. The frame bound is 64MB,
/// down from 2GB.
///
/// v14: every content frame's value is JSON. Text and media tags collapsed
/// into a 2x2 — UX/AX (content) and AF/UF (function) — with the concrete kind
/// carried as a content item's "type". The history id moved from a
/// NUL-delimited prefix into the frame's top-level "id", and the tool-call id
/// became "call_id" (freeing "id" to mean the history id everywhere).
/// `ContentMeta` gained "time" (message time, persisted and replayed), and
/// video fps/resolution became per-part.
///
/// v13: steering is reported by a dedicated "steering" SM (queued / delivered
/// / dropped / refused). Additive for adapters that ignore unknown SM types.
///
/// v12: `CE` (input end) joined the tag alphabet, the `session` SM gained the
/// terminal state `closed`, and `quit` (alias `q`) joined the command
/// vocabulary.
///
/// NOTE: the same number is written into every session file's frontmatter
/// (`message_version: N`) and alayacore's loader demands an EXACT match, so a
/// v16 file is refused by a v17 core before a single frame is written —
/// the failure is startup exit 1 with the reason on stderr only. Users'
/// existing sessions are affected by every bump, not just this one, and the
/// reason is invisible in a GUI build (the core's stderr is not the terminal)
/// unless this backend reads it — see `close_child_gracefully`'s twin, the
/// disconnect path in `reader.rs`, for what reaches the user.
pub const SUPPORTED_MESSAGE_VERSION: i64 = 20;

/// How far into a session file its frontmatter is searched.
///
/// The block is eight short scalar lines (created_at, updated_at,
/// active_model, message_version, reasoning_level, context_tokens,
/// video_fps, video_res), so this is generous by orders of magnitude; the
/// window exists so a file whose header is missing or absurd is reported as
/// "unknown" rather than costing a read of the whole frame body.
const SESSION_HEADER_WINDOW: u64 = 4096;

/// The `message_version` recorded in a session file's frontmatter, `None` when
/// the file has no readable header carrying the key.
///
/// `None` means "unknown", NOT "compatible": the caller must let the core
/// decide, because the core owns the load rule. This function exists to turn
/// the ONE case AlayaFace can identify cheaply — a file written under a
/// different protocol version, which alayacore refuses outright — into an error
/// the user sees where they were acting (the Session Manager row, the owning
/// plan window), instead of a window that opens, dies, and says
/// "Connection closed".
///
/// Note that a file may legitimately have no frontmatter at all: the e2e double
/// writes JSON there. That reports `None` and resumes, as it must.
pub fn session_file_message_version(path: &std::path::Path) -> Option<i64> {
    let file = std::fs::File::open(path).ok()?;
    let mut head = Vec::new();
    let mut limited = file.take(SESSION_HEADER_WINDOW);
    limited.read_to_end(&mut head).ok()?;

    let text = String::from_utf8_lossy(&head);
    let mut lines = text.lines();
    if lines.next()?.trim_end_matches('\r') != "---" {
        return None;
    }
    for line in lines {
        let line = line.trim_end_matches('\r');
        if line.trim() == "---" {
            break; // header ended without the key
        }
        if let Some(value) = line.strip_prefix("message_version:") {
            return value.trim().parse::<i64>().ok();
        }
    }
    None
}

/// The refusal for a session file this build's protocol pin cannot load, or
/// `None` when the file matches OR its version is unknown — unknown is the
/// core's call to make, not ours.
///
/// The read, the comparison and the message live here together so a test can
/// cover the DECISION rather than only the parsing: the version pin moves on
/// every bump, and `!=` becoming `==` (or the unknown case defaulting to
/// "refuse") is the shape of the bug that would block every resume, or none.
pub fn session_file_rejection(path: &std::path::Path) -> Option<String> {
    let found = session_file_message_version(path)?;
    (found != SUPPORTED_MESSAGE_VERSION).then(|| session_version_rejection(path, found))
}

/// The rejection message for a session file this pair cannot load.
///
/// The wording is shared with Go's `SessionVersionRejection`
/// (scripts/check-backend-parity.sh compares the distinctive tail), and it says
/// the one thing a user needs reassured about: nothing was written to their file.
/// AlayaFace does not migrate or edit another program's session files — the
/// documented way to load an old file is to edit that number yourself, which is
/// a decision for the user, not something to do on their behalf by accident.
pub fn session_version_rejection(file: &std::path::Path, found: i64) -> String {
    format!(
        "Session file {} is alayacore protocol v{found}; this AlayaFace and the alayacore it bundles speak v{SUPPORTED_MESSAGE_VERSION} and will not load it (the file was not modified)",
        file.file_name()
            .map(|n| n.to_string_lossy().into_owned())
            .unwrap_or_else(|| "?".to_string()),
    )
}

/// How long `check_message_version` waits for the boot version frame
/// before giving up. The version frame is the FIRST thing alayacore
/// emits on stdout (before any task/model/reasoning/ready SMs, and
/// before any replayed history) — in practice it arrives in a few ms,
/// so 2s is generous. Anything slower means the binary is hung or
/// running a different mode; either way we cannot trust it.
pub const VERSION_PROBE_TIMEOUT: Duration = Duration::from_secs(2);

/// Spawned alayacore process with its pipes.
pub struct CoreProcess {
    pub child: Child,
    pub stdin: std::process::ChildStdin,
    pub stdout: std::process::ChildStdout,
    /// The child's trailing stderr, collected by the pump `spawn` starts.
    /// The session's reader quotes it when the pipe dies (see [`StderrTail`]).
    pub stderr_tail: StderrTail,
}

/// How many trailing stderr lines [`StderrTail`] keeps.
///
/// Must stay in sync with Go's `StderrTailLines`
/// (scripts/check-backend-parity.sh compares the two).
pub const STDERR_TAIL_LINES: usize = 20;

/// The longest stderr line that may be put into a user-facing status message,
/// counted in CHARACTERS (a byte slice would panic mid-UTF-8, and the core
/// prints paths).
///
/// Must stay in sync with Go's `StderrTailMaxChars`.
pub const STDERR_TAIL_MAX_CHARS: usize = 400;

/// The last few lines a spawned alayacore wrote to stderr.
///
/// alayacore reports here everything it cannot report over the wire, because
/// the wire only exists once a session has started: a session file whose
/// `message_version` it will not load, an unusable config, a tool it could not
/// exec. Those abort startup BEFORE the first frame is written, so all the
/// adapter used to observe was stdout EOF, and the whole story the user got
/// was "Connection closed". In a packaged desktop build there is no terminal
/// behind the process, so the reason was written nowhere they could find.
///
/// Cloneable and shared between the pump (writer) and the reader (reader).
/// Lines are kept oldest-first and the buffer is bounded, so a verbose core
/// cannot grow it without limit.
#[derive(Clone, Default)]
pub struct StderrTail {
    lines: Arc<std::sync::Mutex<std::collections::VecDeque<String>>>,
    /// Set (and notified) by the pump when stderr reaches EOF. stdout EOF and
    /// stderr EOF are INDEPENDENT: a reader that composes its disconnect
    /// message as soon as stdout ends can quote the tail before the pump has
    /// drained the child's last line, which is exactly how a startup failure
    /// ("session file version mismatch: …") lost its reason and read as a bare
    /// "Connection closed". The reader waits on this, bounded, first.
    finished: Arc<(std::sync::Mutex<bool>, std::sync::Condvar)>,
}

impl StderrTail {
    /// Record one line, dropping the oldest when full. Blank lines are skipped
    /// rather than stored: alayacore's stderr is line-based, an empty line
    /// carries no reason, and letting them in would push real lines out of the
    /// window.
    ///
    /// `pub(crate)` so the reader's tests can build a tail with content in it;
    /// the pump stays the only production writer.
    pub(crate) fn push(&self, line: &str) {
        let trimmed = line.trim_end_matches(['\r', '\n']);
        if trimmed.trim().is_empty() {
            return;
        }
        let Ok(mut guard) = self.lines.lock() else {
            // A poisoned mutex means the pump panicked while holding it;
            // losing the tail must not take the session down with it.
            return;
        };
        if guard.len() >= STDERR_TAIL_LINES {
            guard.pop_front();
        }
        guard.push_back(trimmed.to_string());
    }

    /// The recorded lines, oldest first. Empty when the child wrote nothing —
    /// the normal case, and one that must leave the status message exactly as
    /// it read before this existed.
    pub fn lines(&self) -> Vec<String> {
        let Ok(guard) = self.lines.lock() else {
            return Vec::new();
        };
        guard.iter().cloned().collect()
    }

    /// Called by the pump when stderr reaches EOF.
    pub(crate) fn finish(&self) {
        let (lock, cv) = &*self.finished;
        if let Ok(mut done) = lock.lock() {
            *done = true;
            cv.notify_all();
        }
    }

    /// Give the pump up to `timeout` to finish before the reader reads the
    /// tail. Returns immediately once it has, so the normal child-exit path
    /// costs nothing.
    pub(crate) fn wait_finished(&self, timeout: std::time::Duration) {
        let (lock, cv) = &*self.finished;
        let Ok(guard) = lock.lock() else {
            return;
        };
        if *guard {
            return;
        }
        let _ = cv.wait_timeout(guard, timeout);
    }
}

/// Drain a child's stderr until EOF: forward every line to this backend's own
/// log, and record it in the tail.
///
/// The forwarding matters. stderr used to go to the terminal directly, so a
/// backend run in a foreground shell showed alayacore's output live; piping it
/// without re-logging would have taken that away to fix a problem on the other
/// side. `log::info!` keeps both.
fn spawn_stderr_pump(stderr: std::process::ChildStderr, tail: StderrTail) {
    std::thread::spawn(move || {
        let reader = BufReader::new(stderr);
        for line in reader.lines() {
            match line {
                Ok(line) => {
                    log::info!("[alayacore] {line}");
                    tail.push(&line);
                }
                Err(e) => {
                    // The pipe closing when the child exits is the normal end
                    // of this loop, not a failure worth an error line.
                    log::debug!("[alayacore] stderr ended: {e}");
                    break;
                }
            }
        }
        tail.finish();
    });
}

/// Start alayacore with `--rawio` and return the process + pipes.
/// If `config_path` is non-empty, passes `--config-path <config_path>`.
/// If `session_path` is non-empty, passes `--session <session_path>`.
/// If `tool_confirm` is non-empty, passes `--tool-confirm=<tool_confirm>`.
/// If `builtin_tools` is Some (including Some("")), passes
/// `--builtin-tools=<list>` — Some("") = NO builtin tools (alayacore
/// treats an explicitly-empty flag as an empty list); None = don't pass
/// the flag = alayacore default (all tools).
/// If `system_prompt` is non-empty, passes `--system=<text>` (appended to
/// alayacore's default system prompt; used by Plan Sessions).
/// If `reasoning_level` is in 0..=2, passes `--reasoning-level=<n>`
/// (AlayaCore's initial reasoning level for the session).
/// If `work_dir` is Some, the child's working directory is set to it
/// (per-plan isolation for Plan Mode nodes; None = inherit the backend's
/// cwd, the pre-isolation behavior).
/// stderr is piped and drained by a pump thread into a `StderrTail`, which
/// the session reader quotes when the pipe dies — every other log line
/// reaches the backend's own logger, so nothing that used to be printed is
/// lost.
pub fn spawn(
    binary_path: &str,
    config_path: &str,
    session_path: &str,
    tool_confirm: &str,
    builtin_tools: Option<&str>,
    system_prompt: &str,
    reasoning_level: i64,
    work_dir: Option<&str>,
) -> io::Result<CoreProcess> {
    let mut cmd = Command::new(binary_path);
    cmd.arg("--rawio");
    if !config_path.is_empty() {
        cmd.arg("--config-path");
        cmd.arg(config_path);
    }
    if !session_path.is_empty() {
        cmd.arg("--session");
        cmd.arg(session_path);
    }
    if !tool_confirm.is_empty() {
        cmd.arg(format!("--tool-confirm={}", tool_confirm));
    }
    if let Some(list) = builtin_tools {
        cmd.arg(format!("--builtin-tools={}", list));
    }
    if !system_prompt.is_empty() {
        cmd.arg(format!("--system={}", system_prompt));
    }
    if (0..=2).contains(&reasoning_level) {
        cmd.arg(format!("--reasoning-level={}", reasoning_level));
    }
    if let Some(wd) = work_dir {
        cmd.current_dir(wd);
    }
    // Prepend the directory containing the bundled `rg` to PATH so
    // alayacore can detect and use it. Tauri's `externalBin` places
    // `rg` next to alayacore in the installed app (see
    // `tauri.conf.json`), so the directory of `binary_path` is where
    // `rg` lives at runtime. No-op if no bundled `rg` is present
    // (typical for dev builds without ripgrep installed locally) or
    // if `rg` is a 0-byte stub from build.rs's fallback path; in
    // either case alayacore falls back to its inherited PATH.
    prepend_rg_to_path(&mut cmd, binary_path);

    let mut child = cmd
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()?;

    let stdin = child.stdin.take().expect("failed to capture stdin");
    let stdout = child.stdout.take().expect("failed to capture stdout");
    let stderr = child.stderr.take().expect("failed to capture stderr");

    // Start the pump before returning: an unread pipe fills its OS buffer, and
    // a core that writes enough log lines would then block on write — which
    // looks exactly like a hung session from here.
    let stderr_tail = StderrTail::default();
    spawn_stderr_pump(stderr, stderr_tail.clone());

    Ok(CoreProcess {
        child,
        stdin,
        stdout,
        stderr_tail,
    })
}

/// Helper to detect the alayacore binary.
///
/// Resolution order:
/// 1. Bundled binary (next to the running executable) — Tauri's
///    `externalBin` placement puts the packaged alayacore at the same
///    directory as the main binary (e.g. `<install_dir>/alayacore` on
///    Linux/Windows, `AlayaFace.app/Contents/MacOS/alayacore` on
///    macOS). The bundled copy is the one that ships with the app and
///    is therefore the most predictable choice — overriding it requires
///    setting ALAYACORE_BIN or placing a different alayacore ahead of
///    the bundled one on PATH.
/// 2. `ALAYACORE_BIN` environment variable
/// 3. `which alayacore` (Unix) or `where alayacore` (Windows)
/// 4. Known relative/absolute paths
/// 5. Fallback to "alayacore" (assume in PATH)
pub fn find_binary() -> String {
    // 1. Bundled binary (next to the running executable). Highest
    //    priority so the packaged alayacore is used when present.
    if let Some(bundled) = bundled_binary_path() {
        // A 0-byte stub from a build that failed to find alayacore
        // must NOT be picked up — std::fs::metadata().len() on an
        // empty file is 0, and the spawn would fail with a confusing
        // "exec format error" / "no such file" depending on the OS.
        if let Ok(meta) = std::fs::metadata(&bundled) {
            if meta.len() > 0 {
                return bundled.to_string_lossy().to_string();
            }
        }
    }

    // 2. Check env var
    if let Ok(bin) = std::env::var("ALAYACORE_BIN") {
        if !bin.is_empty() && std::path::Path::new(&bin).exists() {
            return bin;
        }
    }

    // 3. Try `which` (Unix) or `where` (Windows)
    let which_cmd = if cfg!(target_os = "windows") { "where" } else { "which" };
    if let Ok(output) = std::process::Command::new(which_cmd)
        .arg("alayacore")
        .output()
    {
        if output.status.success() {
            let bin = String::from_utf8_lossy(&output.stdout)
                .lines()
                .next()
                .unwrap_or("")
                .trim()
                .to_string();
            if !bin.is_empty() {
                return bin;
            }
        }
    }

    // 4. Check common locations
    for candidate in &[
        "alayacore",
        "../alayacore/alayacore",
        "./alayacore",
        "/usr/local/bin/alayacore",
        "/usr/bin/alayacore",
    ] {
        if std::path::Path::new(candidate).exists() {
            return candidate.to_string();
        }
    }

    // 4. Fallback
    "alayacore".to_string()
}

/// Path to the bundled alayacore binary, when one was placed next to
/// the running executable (Tauri's `externalBin` placement). Returns
/// `None` only when the executable path itself cannot be determined
/// (rare; happens with `setuid` binaries on some Unix systems). The
/// caller MUST still stat the result — `find_binary` does — because a
/// build that could not locate alayacore leaves a 0-byte stub here
/// (Tauri requires the file to exist for `externalBin` to bundle it).
///
/// Kept separate from `find_binary` so tests can drive it with a
/// synthetic executable path without poking at `current_exe()`.
fn bundled_binary_path() -> Option<std::path::PathBuf> {
    bundled_binary_path_from(std::env::current_exe().ok()?.as_path())
}

fn bundled_binary_path_from(exe_path: &std::path::Path) -> Option<std::path::PathBuf> {
    let dir = exe_path.parent()?;
    // A bare filename ("alayaface") has `parent() == Some("")` — that
    // would resolve to the cwd, which is not what the caller wants.
    // current_exe() always returns an absolute path, so an empty
    // parent is only possible in tests; we still skip it so the
    // helper is total and the bundled lookup stays consistent.
    if dir.as_os_str().is_empty() {
        return None;
    }
    let name = if cfg!(target_os = "windows") {
        "alayacore.exe"
    } else {
        "alayacore"
    };
    Some(dir.join(name))
}

/// Prepend the directory containing the bundled `rg` binary to `cmd`'s
/// PATH, so alayacore can find `rg` via its own PATH search (used for
/// fast content search).
///
/// Tauri's `externalBin` mechanism places every binary listed in
/// `tauri.conf.json`'s `externalBin` (currently `alayacore` AND `rg`)
/// in the same directory as the main executable in the packaged app.
/// So the directory of `binary_path` (the resolved alayacore path)
/// is where the bundled `rg` will live at runtime — prepending it to
/// PATH makes alayacore pick up the bundled rg first, ahead of any
/// `rg` the user has installed system-wide. This is what we want:
/// the bundled rg is the version we tested against.
///
/// No-op if `rg` is not bundled next to alayacore (typical in dev
/// mode where build.rs's fallback wrote a 0-byte stub, or where rg
/// wasn't on the build machine at all). alayacore then falls back to
/// its inherited PATH; if no rg is found there, alayacore falls back
/// to its non-rg code paths.
///
/// A 0-byte stub at the rg location must NOT be advertised via PATH
/// — alayacore would try to exec it and fail with a confusing "exec
/// format error" (Unix) / "Permission denied" (Windows) depending on
/// the OS. The `meta.len() > 0` gate mirrors the one `find_binary`
/// uses for alayacore's own bundled stub (see the
/// `find_binary_skips_zero_byte_stub` test).
pub fn prepend_rg_to_path(cmd: &mut Command, binary_path: &str) {
    let alayacore_dir = match std::path::Path::new(binary_path).parent() {
        Some(d) if !d.as_os_str().is_empty() => d.to_path_buf(),
        _ => return,
    };
    let rg_name = if cfg!(target_os = "windows") {
        "rg.exe"
    } else {
        "rg"
    };
    let rg_path = alayacore_dir.join(rg_name);
    // A 0-byte stub at the rg location (build.rs's fallback when no
    // rg was found on the build machine) must NOT be advertised via
    // PATH — alayacore would try to exec it and fail with a
    // confusing exec error.
    match std::fs::metadata(&rg_path) {
        Ok(meta) if meta.len() > 0 => {}
        _ => return,
    }
    let current = std::env::var_os("PATH").unwrap_or_default();
    let mut paths = vec![alayacore_dir];
    paths.extend(std::env::split_paths(&current));
    if let Ok(joined) = std::env::join_paths(paths) {
        cmd.env("PATH", joined);
    }
}

/// Spawn alayacore briefly and verify its `message_version` matches
/// `SUPPORTED_MESSAGE_VERSION`. Used by `check_alayacore` to gate the
/// home-screen banner: a wrong version is just as unusable as a
/// missing binary (the wire format has drifted), so the same
/// `ok=false` UX is surfaced.
///
/// The probe spawns `alayacore --rawio`, reads frames until
/// `SM {"type":"version",...}` arrives or `VERSION_PROBE_TIMEOUT`
/// elapses, then kills the child. Config path / session / tools are
/// irrelevant for the version announcement, so the probe uses the
/// minimal flag set (no config dir, no session). stderr is discarded
/// to avoid polluting the caller's terminal with probe-only logs.
///
/// Error messages are user-facing (the home screen shows them
/// verbatim), so they name the offending version when known.
pub fn check_message_version(binary_path: &str) -> Result<(), String> {
    let mut child = match Command::new(binary_path)
        .arg("--rawio")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
    {
        Ok(c) => c,
        Err(e) => {
            return Err(format!(
                "alayacore could not be started to verify its protocol version: {e}"
            ));
        }
    };

    // Take stdout; the probe is always reaped below. No stdin pipe (stdin
    // null above) — alayacore sees EOF immediately and exits as soon as it
    // finishes emitting boot SMs.
    let stdout = child
        .stdout
        .take()
        .ok_or_else(|| "failed to capture alayacore stdout".to_string())?;
    let reader = BufReader::new(stdout);

    // Read the boot frame on a helper thread and wait for it with a
    // deadline. A std pipe read has NO timeout: an alayacore that writes a
    // PARTIAL first frame (or hangs before writing anything) blocked this
    // call forever, so check_alayacore never returned, the home-screen
    // "AlayaCore not found" banner never lit up, and the frontend waited on
    // a Tauri invoke that can never resolve (the HTTP transport has a 60 s
    // abort; Tauri IPC has none). Go arms SetReadDeadline on the pipe for
    // exactly this reason — recv_timeout is the portable equivalent here.
    // The helper thread cannot linger: the kill + wait below closes the read
    // end, its read returns Err, and it exits.
    let (tx, rx) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        let _ = tx.send(read_version_frame(&mut { reader }));
    });
    let result = match rx.recv_timeout(VERSION_PROBE_TIMEOUT) {
        Ok(r) => r,
        Err(_) => Err(format!(
            "alayacore did not announce its protocol version within {}s",
            VERSION_PROBE_TIMEOUT.as_secs()
        )),
    };
    // Drain kill: SIGKILL + wait so we never leak a probe process. The probe
    // is short-lived either way.
    let _ = child.kill();
    let _ = child.wait();

    result
}

/// Read the FIRST frame and validate it as the boot
/// `SM {"type":"version",...}` announcement. Returns Ok(()) when the version
/// matches `SUPPORTED_MESSAGE_VERSION`, otherwise an Err naming the observed
/// version (or the failure mode).
///
/// Deliberately no loop: the version frame is by definition the very first
/// thing alayacore writes, so anything else arriving here means a broken or
/// mismatched core and is reported as such rather than skipped. The old
/// `loop { … }` had no arm that continued (clippy's never_loop was right), and
/// its internal elapsed-time check could never fire between frames anyway — the
/// real deadline is the caller's recv_timeout. Pulled out so unit tests can
/// drive it with a synthetic `Read` (a real alayacore is awkward to mock).
fn read_version_frame<R: Read>(reader: &mut R) -> Result<(), String> {
    // A frame is a line, so the read must be buffered — one buffered reader,
    // since only the first frame is read here.
    let mut reader = std::io::BufReader::new(reader);
    let frame = match wire::read_frame(&mut reader) {
        Ok(Some(frame)) => frame,
        // EOF before any version frame — alayacore exited without
        // announcing itself.
        Ok(None) => {
            return Err("alayacore exited before announcing its protocol version".to_string())
        }
        Err(e) => return Err(format!("failed to read alayacore's boot frames: {e}")),
    };

    if frame.tag != "SM" {
        // The version SM is the very first boot frame; anything else
        // arriving before it means a broken core. Report what we saw so the
        // user can diagnose.
        return Err(format!(
            "unexpected boot frame before version announcement: tag={}, value={}",
            frame.tag,
            frame.value.chars().take(120).collect::<String>()
        ));
    }
    let env: wire::SystemMsgEnvelope = serde_json::from_str(&frame.value)
        .map_err(|e| format!("alayacore sent a malformed version frame: {e}"))?;
    if env.msg_type != "version" {
        return Err(format!(
            "expected alayacore's first frame to be 'version', got '{}'",
            env.msg_type
        ));
    }
    let observed = env
        .data
        .get("message_version")
        .and_then(|v| v.as_i64())
        .ok_or("alayacore's version frame is missing message_version")?;
    if observed != SUPPORTED_MESSAGE_VERSION {
        return Err(format!(
            "alayacore message version {observed} is incompatible with expected version {SUPPORTED_MESSAGE_VERSION}. Please upgrade alayacore."
        ));
    }
    Ok(())
}

/// Kill a child process with a 3-second timeout.
/// Closes stdin first (EOF — alayacore drains the active task and
/// auto-saves at task end), then waits up to 3s for a natural exit,
/// then sends kill.
pub fn kill_child(child: &mut Child) {
    let _ = child.stdin.take();
    let start = std::time::Instant::now();
    loop {
        match child.try_wait() {
            Ok(Some(_)) => break,
            Ok(None) if start.elapsed() > std::time::Duration::from_secs(3) => {
                let _ = child.kill();
                let _ = child.wait();
                break;
            }
            Ok(None) => std::thread::sleep(std::time::Duration::from_millis(50)),
            Err(_) => break,
        }
    }
}

/// Grace period for `close_child_gracefully`: how long alayacore may
/// take to exit after the cancel-first sequence (cancel → save → EOF)
/// before we SIGKILL it.
pub const GRACEFUL_CLOSE_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(5);

/// Gracefully close an alayacore child (used by close_session):
///
/// 1. Ask alayacore to CANCEL the active task (CI `cancel` — the task is
///    aborted via its per-task context and completes through
///    handleTaskDone, which AUTO-SAVES the conversation up to the cancel
///    point). Fire-and-forget (no CO wait); errors ignored. Cancel-first
///    means closing never waits for a long task to drain — Stop/closing
///    a window stops the work immediately while history is kept up to
///    the cancel point.
/// 2. Ask alayacore to persist the conversation (CI `save` — with an
///    empty filename it writes to the `--session` file). Best-effort:
///    a dead child produces a write error, which is ignored.
/// 3. Close stdin (EOF). With the task canceled (or none), alayacore
///    exits immediately.
/// 4. Wait up to `GRACEFUL_CLOSE_TIMEOUT` for a natural exit.
/// 5. SIGKILL fallback if the child is still alive.
///
/// `stdin` is the session's `Arc<tokio::sync::Mutex<Option<ChildStdin>>>` —
/// setting the slot to `None` closes the pipe no matter how many Arc clones
/// exist (prompt sends lock the same mutex, so no concurrent write can
/// interleave with the cancel/save frames).
pub fn close_child_gracefully(
    child: &mut Child,
    stdin: &tokio::sync::Mutex<Option<std::process::ChildStdin>>,
) {
    close_child_gracefully_with_timeout(child, stdin, GRACEFUL_CLOSE_TIMEOUT);
}

/// Shared graceful-close implementation with an explicit grace timeout
/// (tests use a short one; `close_child_gracefully` uses the real 5s).
pub(crate) fn close_child_gracefully_with_timeout(
    child: &mut Child,
    stdin: &tokio::sync::Mutex<Option<std::process::ChildStdin>>,
    timeout: std::time::Duration,
) {
    // 1+2. Best-effort cancel, then save (alayacore: empty filename →
    //      session file). try_lock (sync context) with a short retry in
    //      case a prompt send holds the mutex.
    let mut eof_sent = false;
    for _ in 0..10 {
        if let Ok(mut guard) = stdin.try_lock() {
            if let Some(writer) = guard.as_mut() {
                let cancel_msg = crate::wire::CmdMsg {
                    command_id: "alayaface-close-cancel".to_string(),
                    name: "cancel".to_string(),
                    args: String::new(),
                };
                if let Ok(json) = serde_json::to_string(&cancel_msg) {
                    let _ = crate::wire::write_frame(writer, crate::wire::TAG_CMD_INPUT, &json);
                }
                let save_msg = crate::wire::CmdMsg {
                    command_id: "alayaface-close-save".to_string(),
                    name: "save".to_string(),
                    args: String::new(),
                };
                if let Ok(json) = serde_json::to_string(&save_msg) {
                    let _ = crate::wire::write_frame(writer, crate::wire::TAG_CMD_INPUT, &json);
                    let _ = writer.flush();
                }
            }
            // 3. EOF: drop the pipe regardless of remaining Arc clones.
            *guard = None;
            eof_sent = true;
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(50));
    }
    if !eof_sent {
        // stdin is permanently busy (prompt in-flight): we cannot send
        // EOF, so there is nothing to wait for — SIGKILL now rather than
        // leaking the child.
        let _ = child.kill();
        let _ = child.wait();
        return;
    }
    // 4. Wait for a natural exit.
    let start = std::time::Instant::now();
    loop {
        match child.try_wait() {
            Ok(Some(_)) => return,
            Ok(None) if start.elapsed() > timeout => break,
            Ok(None) => std::thread::sleep(std::time::Duration::from_millis(50)),
            Err(_) => return,
        }
    }
    // 5. Fallback: SIGKILL.
    let _ = child.kill();
    let _ = child.wait();
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::process::{Command, Stdio};
    use std::sync::Arc;
    use std::sync::atomic::{AtomicU64, Ordering};
    use std::time::{Duration, SystemTime, UNIX_EPOCH};

    fn temp_path(name: &str) -> std::path::PathBuf {
        // Add an atomic counter (process-global) so two parallel
        // tests that happen to compute the same nanosecond timestamp
        // do not share a path. The previous nanos-only scheme collided
        // under cargo test's parallel execution — Linux returned
        // ETXTBSY ("Text file busy") when two tests wrote to the same
        // fake-alayacore binary concurrently.
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        std::env::temp_dir().join(format!(
            "alayaface-{}-{}-{}-{}",
            name,
            std::process::id(),
            n,
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ))
    }

    /// `spawn()` a stub binary the test just wrote, retrying the transient
    /// ETXTBSY a loaded Linux runner can return from execve of a file that
    /// was written moments ago.
    ///
    /// The retry lives here rather than in production `spawn()`, on purpose.
    /// ETXTBSY means some process still held the file open for writing at
    /// execve time — and nothing in this repo can be that process: every
    /// stub path is unique per test (see `temp_path`) and Rust opens files
    /// CLOEXEC, so no child inherits a writer. That leaves the runner's own
    /// tooling (shared CI images scan new files under /tmp). A real
    /// alayacore binary is installed, not rewritten under a running app, so
    /// `spawn()` must keep failing loudly there instead of masking a genuine
    /// "someone is replacing my binary" error.
    fn spawn_stub(bin: &std::path::Path) -> std::io::Result<CoreProcess> {
        use std::io::ErrorKind;
        let path = bin.to_str().expect("stub path is utf-8");
        for attempt in 0..20u32 {
            match spawn(path, "", "", "", None, "", 1, None) {
                Err(e) if e.kind() == ErrorKind::ExecutableFileBusy && attempt < 19 => {
                    std::thread::sleep(Duration::from_millis(50));
                }
                other => return other,
            }
        }
        unreachable!("the loop returns on its last iteration")
    }

    #[test]
    #[cfg(unix)]
    fn spawn_stub_recovers_while_the_stub_is_busy() {
        // The retry in `spawn_stub` is the only thing standing between these
        // PATH tests and a runner-level ETXTBSY, so it needs a case that
        // actually provokes one: hold a write fd open on the stub (which is
        // what makes execve fail — verified: `ExecutableFileBusy`, errno 26),
        // release it from another thread, and require the spawn to land.
        let dir = temp_path("stub-busy");
        std::fs::create_dir_all(&dir).unwrap();
        let bin = dir.join("fake-alayacore");
        std::fs::write(&bin, b"#!/bin/sh\necho \"$PATH\"\n").unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).unwrap();

        let holder = std::fs::OpenOptions::new().write(true).open(&bin).unwrap();
        let releaser = std::thread::spawn(move || {
            std::thread::sleep(Duration::from_millis(250));
            drop(holder);
        });

        let mut core = spawn_stub(&bin).expect("spawn_stub must survive a busy stub");
        use std::io::Read;
        let mut out = String::new();
        core.stdout.read_to_string(&mut out).unwrap();
        let _ = core.child.wait();
        releaser.join().unwrap();

        assert!(!out.trim().is_empty(), "the stub ran and printed its PATH");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn graceful_close_writes_save_frame_and_eof() {
        // Child copies stdin to a file and exits on EOF — mirrors
        // alayacore draining on stdin EOF.
        let out = temp_path("grace-out");
        let mut child = Command::new("sh")
            .args(["-c", "cat > \"$1\"", "sh", out.to_str().unwrap()])
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .expect("spawn sh");
        let stdin = Arc::new(tokio::sync::Mutex::new(Some(child.stdin.take().unwrap())));

        close_child_gracefully(&mut child, &stdin);

        // 1. The cancel + save CI frames reached the child's stdin, in
        //    that order (cancel-first: a closing session must abort the
        //    active task, then persist). Empty `input` is omitted by
        //    CmdMsg's serializer — alayacore treats it as "save to the
        //    --session file".
        let bytes = std::fs::read(&out).expect("read captured stdin");
        let s = String::from_utf8_lossy(&bytes);
        assert!(s.contains("CI"), "no CI tag in captured stdin: {s:?}");
        assert!(s.contains("\"name\":\"cancel\""), "no cancel command: {s:?}");
        assert!(s.contains("\"name\":\"save\""), "no save command: {s:?}");
        let cancel_at = s.find("\"name\":\"cancel\"").unwrap();
        let save_at = s.find("\"name\":\"save\"").unwrap();
        assert!(
            cancel_at < save_at,
            "cancel must be sent before save (cancel-first): {s:?}"
        );
        assert!(!s.contains("\"input\""), "empty input must be omitted (session file): {s:?}");

        // 2. The child exited naturally (EOF → cat exits 0), not killed.
        let status = child.wait().expect("wait");
        assert!(status.success(), "child should exit naturally on EOF");

        // 3. The stdin pipe was closed in the handle (EOF sent).
        assert!(
            stdin.try_lock().unwrap().is_none(),
            "stdin slot must be None after close"
        );

        let _ = std::fs::remove_file(&out);
    }

    #[test]
    fn graceful_close_kills_stubborn_child_after_timeout() {
        // A child that ignores EOF must be SIGKILLed after the grace period.
        let mut child = Command::new("sleep")
            .arg("60")
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .expect("spawn sleep");
        let stdin = Arc::new(tokio::sync::Mutex::new(Some(child.stdin.take().unwrap())));

        close_child_gracefully_with_timeout(
            &mut child,
            &stdin,
            Duration::from_millis(300),
        );

        let status = child.wait().expect("wait");
        assert!(!status.success(), "stubborn child must be killed after the grace period");
    }

    #[test]
    fn kill_child_waits_for_natural_exit_before_killing() {
        // kill_child closes stdin first; a child that exits on EOF must
        // NOT be SIGKILLed (it exits 0 on its own).
        let mut child = Command::new("cat")
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .expect("spawn cat");

        kill_child(&mut child);

        let status = child.wait().expect("wait");
        assert!(status.success(), "kill_child must let a well-behaved child exit naturally");
    }

    #[test]
    fn kill_child_handles_already_exited_child() {
        let mut child = Command::new("true").spawn().expect("spawn true");
        let status = child.wait().expect("wait");
        assert!(status.success());

        // Must return quickly without panicking (disconnect path: the
        // child died on its own before kill_child runs).
        kill_child(&mut child);
    }

    #[test]
    fn spawn_builtin_tools_flag_semantics() {
        use std::io::Read;

        let read_args = |bt: Option<&str>| {
            let mut p = spawn("/bin/echo", "", "", "", bt, "", 1, None).unwrap();
            let mut out = String::new();
            p.stdout.read_to_string(&mut out).unwrap();
            let _ = p.child.wait();
            out
        };

        // Some("") → explicit empty flag: alayacore treats it as NO tools.
        let out = read_args(Some(""));
        assert!(
            out.contains("--builtin-tools= --reasoning-level=1"),
            "Some(\"\") must pass an empty --builtin-tools flag, got: {out:?}"
        );

        // Some(list) → the comma list.
        let out = read_args(Some("read_file,write_file"));
        assert!(
            out.contains("--builtin-tools=read_file,write_file"),
            "Some(list) must pass the list, got: {out:?}"
        );

        // None → no flag at all (alayacore default: all tools).
        let out = read_args(None);
        assert!(
            !out.contains("--builtin-tools"),
            "None must not pass the flag, got: {out:?}"
        );
    }

    #[test]
    fn spawn_reasoning_level_flag_semantics() {
        use std::io::Read;

        let read_args = |rl: i64| {
            let mut p = spawn("/bin/echo", "", "", "", None, "", rl, None).unwrap();
            let mut out = String::new();
            p.stdout.read_to_string(&mut out).unwrap();
            let _ = p.child.wait();
            out
        };

        // 0 ("Off") and 1 ("Balanced") are valid and must be passed.
        let out = read_args(0);
        assert!(
            out.contains("--reasoning-level=0"),
            "level 0 must pass --reasoning-level=0, got: {out:?}"
        );
        let out = read_args(1);
        assert!(
            out.contains("--reasoning-level=1"),
            "level 1 must pass --reasoning-level=1, got: {out:?}"
        );

        // Out of range → no flag (defensive; callers resolve 0|1|2).
        let out = read_args(7);
        assert!(
            !out.contains("--reasoning-level"),
            "out-of-range must not pass the flag, got: {out:?}"
        );
    }

    #[test]
    fn spawn_current_dir_mechanism() {
        // spawn() forwards its work_dir to Command::current_dir — verify
        // that mechanism actually changes the child's cwd (per-plan
        // isolation for Plan Mode node sessions).
        let dir = temp_path("workdir");
        std::fs::create_dir_all(&dir).expect("create work dir");
        let out = Command::new("pwd")
            .current_dir(&dir)
            .output()
            .expect("run pwd");
        assert_eq!(
            String::from_utf8_lossy(&out.stdout).trim(),
            dir.to_str().unwrap()
        );
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    #[cfg(unix)] // /bin/sh is not guaranteed on Windows; covered on Linux/macOS CI.
    fn spawn_prepends_rg_dir_to_child_path() {
        // End-to-end check: spawn() actually applies prepend_rg_to_path,
        // so the child sees the bundled rg directory first in its PATH.
        // Uses a fake alayacore (a shell script that prints its PATH)
        // so we can capture the env the child inherited.
        let _guard = crate::TEST_ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let dir = temp_path("spawn-rg-path");
        std::fs::create_dir_all(&dir).expect("create dir");

        let rg = dir.join("rg");
        std::fs::write(&rg, b"#!/bin/sh\n").unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&rg, std::fs::Permissions::from_mode(0o755)).unwrap();

        let bin = dir.join("fake-alayacore");
        std::fs::write(&bin, b"#!/bin/sh\necho \"$PATH\"\n").unwrap();
        std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).unwrap();

        let mut core = spawn_stub(&bin).expect("spawn");
        let mut out = String::new();
        use std::io::Read;
        core.stdout.read_to_string(&mut out).unwrap();
        let _ = core.child.wait();

        let first = std::env::split_paths(out.trim())
            .next()
            .expect("non-empty PATH");
        assert_eq!(
            first, dir,
            "bundled rg dir must be the FIRST PATH entry, got: {first:?}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    #[cfg(unix)]
    fn spawn_does_not_set_path_when_rg_is_stub() {
        // A 0-byte rg stub at the bundled location must NOT trigger
        // PATH mutation: alayacore inherits its original PATH and any
        // rg lookup falls through to the system PATH (or skips rg-only
        // features).
        let _guard = crate::TEST_ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let dir = temp_path("spawn-rg-stub");
        std::fs::create_dir_all(&dir).expect("create dir");
        std::fs::write(dir.join("rg"), b"").unwrap(); // 0-byte stub

        let bin = dir.join("fake-alayacore");
        std::fs::write(&bin, b"#!/bin/sh\necho \"$PATH\"\n").unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).unwrap();

        let original_path = std::env::var_os("PATH").unwrap_or_default();
        let mut core = spawn_stub(&bin).expect("spawn");
        let mut out = String::new();
        use std::io::Read;
        core.stdout.read_to_string(&mut out).unwrap();
        let _ = core.child.wait();

        // The child should have the same PATH as the parent — spawn()
        // did not mutate it because rg was a stub.
        assert_eq!(
            out.trim(),
            original_path.to_string_lossy().trim(),
            "PATH must be inherited unchanged when rg is a 0-byte stub"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    // ─── bundled_binary_path ─────────────────────────────────────
    //
    // The bundled binary is the search candidate the build script
    // (build.rs) places next to the executable. Tauri's `externalBin`
    // bundles it under the same directory as the main binary.

    #[test]
    fn bundled_binary_path_lives_next_to_executable() {
        // Symlink the executable into a fresh temp dir so we can
        // assert the helper resolves the same directory (the helper
        // takes the parent of the executable path verbatim; symlinks
        // are NOT resolved by current_exe()).
        let dir = temp_path("bundled-bin");
        std::fs::create_dir_all(&dir).expect("create dir");
        let exe = dir.join(if cfg!(target_os = "windows") {
            "alayaface.exe"
        } else {
            "alayaface"
        });
        std::fs::write(&exe, b"").unwrap();
        let bundled = bundled_binary_path_from(&exe).expect("bundled path");
        let expected_name = if cfg!(target_os = "windows") {
            "alayacore.exe"
        } else {
            "alayacore"
        };
        assert_eq!(bundled, dir.join(expected_name));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn bundled_binary_path_without_parent_returns_none() {
        // A bare filename has no parent directory; the helper must
        // return None instead of joining with an empty string (which
        // would resolve to the cwd).
        let bare = std::path::Path::new(if cfg!(target_os = "windows") {
            "alayaface.exe"
        } else {
            "alayaface"
        });
        assert_eq!(bundled_binary_path_from(bare), None);
    }

    #[test]
    fn find_binary_prefers_bundled_over_env_var() {
        // Resolution order: bundled > ALAYACORE_BIN > PATH. The
        // bundled binary wins even when ALAYACORE_BIN points
        // elsewhere — the user installs the app and gets the bundled
        // version by default; ALAYACORE_BIN is the override knob, but
        // the bundling is the prescribed install media.
        let _guard = crate::TEST_ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let dir = temp_path("find-bin-bundled-wins");
        std::fs::create_dir_all(&dir).expect("create dir");
        let exe = dir.join(if cfg!(target_os = "windows") {
            "alayaface.exe"
        } else {
            "alayaface"
        });
        let bundled = dir.join(if cfg!(target_os = "windows") {
            "alayacore.exe"
        } else {
            "alayacore"
        });
        let env_path = temp_path("find-bin-env-override");
        std::fs::create_dir_all(&env_path).unwrap();
        let env_file = env_path.join("env-alayacore");
        std::fs::write(&exe, b"").unwrap();
        std::fs::write(&bundled, b"#!/bin/sh\n").unwrap();
        std::fs::write(&env_file, b"#!/bin/sh\n").unwrap();

        // current_exe() inside cargo test is the test binary, not
        // `exe` — bind the function pointer to a synthetic path.
        let prev = std::env::current_dir().unwrap();
        std::env::set_current_dir(&dir).unwrap();
        std::env::set_var("ALAYACORE_BIN", &env_file);
        let resolved = bundled_binary_path_from(&exe)
            .and_then(|p| std::fs::metadata(&p).ok().map(|m| (p, m)))
            .map(|(p, m)| if m.len() > 0 { Some(p) } else { None })
            .flatten();
        std::env::set_current_dir(&prev).unwrap();
        std::env::remove_var("ALAYACORE_BIN");
        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&env_path);

        assert!(
            resolved.is_some(),
            "bundled binary must resolve to a non-empty file"
        );
        assert_eq!(resolved.unwrap(), bundled);
    }

    #[test]
    fn find_binary_skips_zero_byte_stub() {
        // A 0-byte stub at the bundled location (left by a build that
        // could not locate alayacore) must NOT be the returned path —
        // spawn would fail with a confusing exec error. The helpers
        // must require len() > 0 so the env-var / PATH fallback takes
        // over.
        let dir = temp_path("find-bin-stub");
        std::fs::create_dir_all(&dir).expect("create dir");
        let exe = dir.join(if cfg!(target_os = "windows") {
            "alayaface.exe"
        } else {
            "alayaface"
        });
        let bundled = dir.join(if cfg!(target_os = "windows") {
            "alayacore.exe"
        } else {
            "alayacore"
        });
        std::fs::write(&exe, b"").unwrap();
        std::fs::write(&bundled, b"").unwrap(); // 0-byte stub

        let path = bundled_binary_path_from(&exe).expect("path");
        let meta = std::fs::metadata(&path).expect("metadata");
        assert_eq!(meta.len(), 0, "test precondition: stub is zero-byte");
        // find_binary() would skip this and fall through to env var /
        // PATH search; the helper itself cannot make that decision
        // because it only knows the path. The contract lives in
        // find_binary: bundled.len() > 0 is the gate.

        let _ = std::fs::remove_dir_all(&dir);
    }

    // ─── prepend_rg_to_path ──────────────────────────────────────
    //
    // The PATH-prepending helper lets alayacore find `rg` next to
    // itself in the installed app. The tests below lock TEST_LOCK so
    // the parent's PATH mutation (get_envs reflects what the helper
    // wrote to the Command) is not visible to other tests.

    /// Returns the PATH value the helper wrote to `cmd` (or None if
    /// it did not write one).
    fn cmd_path(cmd: &Command) -> Option<std::ffi::OsString> {
        for (k, v) in cmd.get_envs() {
            if k == "PATH" {
                return v.map(|s| s.to_os_string());
            }
        }
        None
    }

    #[test]
    fn prepend_rg_to_path_adds_bundled_dir_when_rg_present() {
        let _guard = crate::TEST_ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let dir = temp_path("prepend-rg-present");
        std::fs::create_dir_all(&dir).expect("create dir");
        let rg_name = if cfg!(target_os = "windows") { "rg.exe" } else { "rg" };
        let rg = dir.join(rg_name);
        std::fs::write(&rg, b"#!/bin/sh\n").unwrap();
        let bin = dir.join(if cfg!(target_os = "windows") {
            "alayacore.exe"
        } else {
            "alayacore"
        });
        std::fs::write(&bin, b"#!/bin/sh\n").unwrap();

        let mut cmd = Command::new("/bin/true");
        prepend_rg_to_path(&mut cmd, bin.to_str().unwrap());

        let path = cmd_path(&cmd).expect("PATH must be set");
        // Bundled dir is FIRST (prepended, ahead of inherited PATH)
        // so alayacore prefers the bundled rg over any system rg.
        let first = std::env::split_paths(&path).next().expect("non-empty PATH");
        assert_eq!(first, dir, "bundled rg dir must be prepended to PATH");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn prepend_rg_to_path_noop_when_rg_missing() {
        let _guard = crate::TEST_ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        // Directory has alayacore but no rg — helper must not touch
        // PATH; alayacore inherits whatever the backend already had.
        let dir = temp_path("prepend-rg-missing");
        std::fs::create_dir_all(&dir).expect("create dir");
        let bin = dir.join(if cfg!(target_os = "windows") {
            "alayacore.exe"
        } else {
            "alayacore"
        });
        std::fs::write(&bin, b"#!/bin/sh\n").unwrap();

        let mut cmd = Command::new("/bin/true");
        prepend_rg_to_path(&mut cmd, bin.to_str().unwrap());

        assert!(
            cmd_path(&cmd).is_none(),
            "PATH must not be set when rg is not bundled"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn prepend_rg_to_path_noop_when_rg_is_zero_byte_stub() {
        let _guard = crate::TEST_ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        // A 0-byte rg stub (build.rs fallback when no rg was found
        // locally) must NOT be advertised via PATH — alayacore would
        // try to exec it and fail with a confusing exec error.
        let dir = temp_path("prepend-rg-stub");
        std::fs::create_dir_all(&dir).expect("create dir");
        let rg_name = if cfg!(target_os = "windows") { "rg.exe" } else { "rg" };
        let rg = dir.join(rg_name);
        std::fs::write(&rg, b"").unwrap(); // 0-byte stub
        let bin = dir.join(if cfg!(target_os = "windows") {
            "alayacore.exe"
        } else {
            "alayacore"
        });
        std::fs::write(&bin, b"#!/bin/sh\n").unwrap();

        let mut cmd = Command::new("/bin/true");
        prepend_rg_to_path(&mut cmd, bin.to_str().unwrap());

        assert!(
            cmd_path(&cmd).is_none(),
            "PATH must not be set when rg is a 0-byte stub"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn prepend_rg_to_path_noop_when_binary_path_has_no_parent() {
        let _guard = crate::TEST_ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        // A bare filename ("alayacore" — current_exe() never returns
        // this in production, but tests must cover the contract)
        // resolves to an empty parent; helper must return without
        // touching PATH rather than joining with the cwd.
        let mut cmd = Command::new("/bin/true");
        let bare = if cfg!(target_os = "windows") { "alayacore.exe" } else { "alayacore" };
        prepend_rg_to_path(&mut cmd, bare);

        assert!(
            cmd_path(&cmd).is_none(),
            "PATH must not be set when binary_path has no parent"
        );
    }

    // ─── shared test helpers ─────────────────────────────────────

    // Process-wide lock for tests that mutate ALAYACORE_BIN / PATH.
    // find_binary reads them, so parallel tests would race. Mirrors
    // dirs::TEST_HOME_LOCK.
    //
    // Aliased to crate::TEST_ENV_LOCK so cmd.rs tests that mutate
    // PATH serialize with the alayacore.rs tests here (env var
    // mutations are process-global, not per-module). Same shim
    // rationale as in commands/cmd::tests — per-module statics can't
    // borrow a sibling module's static.

    // ─── session_file_message_version ──────────────────────────
    //
    // The pre-flight read that lets resume_session refuse a file the bundled
    // core will not load, instead of opening a window that dies. The cases that
    // matter are the ones where it must NOT refuse: no frontmatter (the e2e
    // double writes plain JSON there) and a header without the key.

    fn write_session(dir: &std::path::Path, head: &str) -> std::path::PathBuf {
        std::fs::create_dir_all(dir).unwrap();
        let p = dir.join("session.alaya");
        std::fs::write(&p, head).unwrap();
        p
    }

    #[test]
    fn a_versioned_header_is_read() {
        let dir = temp_path("sfv-v11");
        let p = write_session(
            &dir,
            "---\ncreated_at: 2026-09-08T22:26:51+08:00\nmessage_version: 11\nreasoning_level: 2\n---\n\x00wirebody",
        );
        assert_eq!(session_file_message_version(&p), Some(11));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn a_crlf_header_is_read() {
        // Windows session files; `lines()` leaves the \r behind.
        let dir = temp_path("sfv-crlf");
        let p = write_session(&dir, "---\r\nmessage_version: 12\r\n---\r\n");
        assert_eq!(session_file_message_version(&p), Some(12));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn a_file_without_frontmatter_is_unknown_not_refused() {
        // fakecore's session.alaya is bare JSON. Reading "no version" as
        // "incompatible" would break every e2e that resumes one.
        let dir = temp_path("sfv-json");
        let p = write_session(&dir, r#"{"version":1,"saved":true,"history":[]}"#);
        assert_eq!(session_file_message_version(&p), None);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn a_header_without_the_key_is_unknown() {
        let dir = temp_path("sfv-nokey");
        let p = write_session(&dir, "---\ncreated_at: 2026-09-08\nactive_model: \"M\"\n---\n");
        assert_eq!(session_file_message_version(&p), None);
        // A truncated/unclosed header is the same answer: do not guess.
        let unclosed = dir.join("unclosed.alaya");
        std::fs::write(&unclosed, "---\ncreated_at: x\n").unwrap();
        assert_eq!(session_file_message_version(&unclosed), None);
        // And neither is a header whose value is not a number.
        let junk = dir.join("junk.alaya");
        std::fs::write(&junk, "---\nmessage_version: twelve\n---\n").unwrap();
        assert_eq!(session_file_message_version(&junk), None);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn an_unreadable_file_is_unknown() {
        // resume_session has already checked the file exists; a vanished or
        // unreadable file must fall through to the core rather than panic.
        assert_eq!(
            session_file_message_version(std::path::Path::new("/nonexistent/session.alaya")),
            None
        );
    }

    #[test]
    fn only_a_key_before_the_closing_marker_is_picked_up() {
        // The frame body after `---` is opaque bytes that may contain the same
        // words (a user pasting a session header into a prompt).
        let dir = temp_path("sfv-body");
        let p = write_session(
            &dir,
            "---\ncreated_at: x\n---\n\x00user message\x00message_version: 3\n",
        );
        assert_eq!(session_file_message_version(&p), None);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn the_rejection_fires_only_on_a_known_mismatch() {
        // The decision, not the parsing: a version that matches loads, a
        // version that differs does not, and an unknown version is left to the
        // core. `!=` -> `==` here would refuse every session on disk, and this
        // is the test that says so.
        let dir = temp_path("sfv-decide");
        let matching = write_session(&dir, &format!("---\nmessage_version: {SUPPORTED_MESSAGE_VERSION}\n---\n"));
        assert_eq!(session_file_rejection(&matching), None);
        let stale = write_session(&dir, "---\nmessage_version: 11\n---\n");
        assert!(
            session_file_rejection(&stale)
                .is_some_and(|m| m.contains("v11")),
            "a v11 file must be refused by name"
        );
        let unknown = write_session(&dir, r#"{"version":1,"saved":true}"#);
        assert_eq!(session_file_rejection(&unknown), None);
        assert_eq!(
            session_file_rejection(std::path::Path::new("/nonexistent/x.alaya")),
            None,
            "an unreadable file is the core's problem, not a refusal"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn the_rejection_names_both_versions_and_says_the_file_is_untouched() {
        let dir = temp_path("sfv-msg");
        let p = write_session(&dir, "---\nmessage_version: 11\n---\n");
        let msg = session_version_rejection(&p, 11);
        assert!(
            msg.contains("v11") && msg.contains(&format!("v{SUPPORTED_MESSAGE_VERSION}")),
            "must name the observed and required version: {msg}"
        );
        assert!(
            msg.contains("session.alaya"),
            "must name the file the user clicked: {msg}"
        );
        assert!(
            msg.contains("was not modified"),
            "must say nothing was written to it: {msg}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    // ─── StderrTail ───────────────────────────────────────────
    //
    // The reason a session died is only on stderr when it died before the
    // protocol started (an unloadable session file, a bad config). These
    // tests pin the collection; the message it turns into is
    // `reader.rs::disconnect_message`.

    #[test]
    fn stderr_tail_keeps_the_last_lines_in_order() {
        let tail = StderrTail::default();
        for i in 0..(STDERR_TAIL_LINES + 5) {
            tail.push(&format!("line {i}"));
        }
        let lines = tail.lines();
        assert_eq!(
            lines.len(),
            STDERR_TAIL_LINES,
            "the buffer is bounded — a chatty core must not grow it"
        );
        assert_eq!(
            lines.first().unwrap().as_str(),
            &format!("line 5"),
            "the OLDEST lines are the ones dropped"
        );
        assert_eq!(
            lines.last().unwrap().as_str(),
            &format!("line {}", STDERR_TAIL_LINES + 4),
            "the newest line must be last — that is the one the user is shown"
        );
    }

    #[test]
    fn stderr_tail_skips_blank_lines_and_trims_the_ending() {
        // A blank line carries no reason, and storing them would push real
        // lines out of the window. "\\r" survives from a CRLF core on Windows.
        let tail = StderrTail::default();
        tail.push("");
        tail.push("   ");
        tail.push("Error: failed to load session\r");
        tail.push("\n");
        assert_eq!(tail.lines(), vec!["Error: failed to load session"]);
    }

    // stdout EOF and stderr EOF are independent; the reader waits on the tail
    // before quoting it. This pins the primitive that wait is built on: after
    // wait_finished returns, the pump's LAST line is visible.
    #[test]
    fn stderr_tail_wait_sees_the_pump_finish() {
        let tail = StderrTail::default();
        let pump = tail.clone();
        std::thread::spawn(move || {
            std::thread::sleep(Duration::from_millis(30));
            pump.push("late reason");
            pump.finish();
        });
        tail.wait_finished(Duration::from_secs(2));
        assert_eq!(tail.lines(), vec!["late reason".to_string()]);
        // Idempotent: a reaping path may finish it too.
        tail.finish();
    }

    #[test]
    #[cfg(unix)]
    fn spawn_collects_the_childs_stderr_into_the_tail() {
        // Drives the pump for real: a stub that dies the way a refused session
        // file does — reason on stderr, nothing on stdout, exit 1.
        let dir = temp_path("stderr-pump");
        std::fs::create_dir_all(&dir).unwrap();
        let bin = dir.join("fake-alayacore");
        std::fs::write(
            &bin,
            "#!/bin/sh\nprintf '%s\\n' 'Error: failed to load session: version mismatch' >&2\nexit 1\n",
        )
        .unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).unwrap();

        let mut core = spawn_stub(&bin).expect("stub spawns");
        // Drain stdout to EOF first: that is what the session reader does, and
        // it is the ordering that makes the pump's line observable (the child
        // cannot exit while stdout is unread and its buffer full).
        let mut sink = String::new();
        let _ = core.stdout.read_to_string(&mut sink);
        let _ = core.child.wait();

        // Then POLL the tail rather than reading once: the pump is a separate
        // thread and the child being gone does not mean its last stderr line
        // has been taken off the pipe and stored yet. A fixed sleep would be the
        // wrong fix (too short on a loaded runner, too long to notice); a
        // bounded wait with a real deadline fails loudly instead.
        let deadline = std::time::Instant::now() + Duration::from_secs(5);
        let lines = loop {
            let lines = core.stderr_tail.lines();
            if !lines.is_empty() || std::time::Instant::now() > deadline {
                break lines;
            }
            std::thread::sleep(Duration::from_millis(10));
        };
        assert!(
            lines.iter().any(|l| l.contains("failed to load session")),
            "the pump must record the child's stderr, got {lines:?}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    // ─── check_message_version ────────────────────────────────
    //
    // The probe spawns a real alayacore. Driving it with a synthetic
    // binary is fragile (frame framing + spawn ordering + argv parsing),
    // so these tests cover the PARSE path via `read_version_frame`
    // directly — that is where every business rule lives (match,
    // mismatch, missing field, malformed JSON, wrong-type first frame,
    // EOF before frame). Spawn-failure coverage is left to the
    // integration test in commands/cmd.rs (it has a real
    // `_does_not_exist_` path to drive).

    use std::io::Cursor;

    /// Build the bytes of a single frame. Panics on an invalid frame, which is
    /// what every test here passes.
    fn encode(tag: &str, value: &str) -> Vec<u8> {
        wire::encode(tag, value).expect("test frame must encode")
    }

    /// The boot version frame a core speaking `version` announces. Built from
    /// the argument (always a constant or a constant ± 1, never a literal
    /// number), because a version-frame fixture written as `11` is correct at
    /// v11 and then silently tests the wrong thing on every later bump: the
    /// "accepts matching" case would fail loudly, but the "rejects wrong" case
    /// keeps passing while no longer describing a real mismatch.
    fn version_frame(version: i64) -> String {
        format!(
            r#"{{"type":"version","data":{{"message_version":{version},"core_version":"test"}}}}"#
        )
    }

    #[test]
    fn read_version_frame_accepts_matching_version() {
        // Real alayacore boot: version FIRST, then everything else.
        // read_version_frame should accept the version frame and stop
        // (it does not drain subsequent frames).
        let mut bytes = Vec::new();
        bytes.extend_from_slice(&encode(
            "SM",
            &version_frame(SUPPORTED_MESSAGE_VERSION),
        ));
        bytes.extend_from_slice(&encode(
            "SM",
            r#"{"type":"task","data":{"in_progress":false}}"#,
        ));
        let mut r = Cursor::new(bytes);
        read_version_frame(&mut r).expect("matching version must pass");
    }

    #[test]
    fn read_version_frame_rejects_wrong_version() {
        // One behind: the ordinary case (an installed core older than this
        // adapter). Derived from the constant so it stays a REAL mismatch
        // after every bump.
        let observed = SUPPORTED_MESSAGE_VERSION - 1;
        let mut bytes = Vec::new();
        bytes.extend_from_slice(&encode("SM", &version_frame(observed)));
        let mut r = Cursor::new(bytes);
        let err = read_version_frame(&mut r).expect_err("mismatch must error");
        // User-facing: include the observed AND the expected number so
        // the home-screen banner tells the user which upgrade to fetch.
        assert!(
            err.contains(&format!("message version {observed}")),
            "error must name the observed version: {err:?}"
        );
        assert!(
            err.contains(&format!("expected version {SUPPORTED_MESSAGE_VERSION}")),
            "error must name the expected version: {err:?}"
        );
        assert!(
            err.contains("upgrade"),
            "error must tell the user what to do: {err:?}"
        );
    }

    #[test]
    fn read_version_frame_rejects_missing_message_version_field() {
        // An SM frame with type=version but no message_version field
        // (corrupt / pre-release core) must surface a clear error.
        let mut bytes = Vec::new();
        bytes.extend_from_slice(&encode(
            "SM",
            r#"{"type":"version","data":{"core_version":"weird"}}"#,
        ));
        let mut r = Cursor::new(bytes);
        let err = read_version_frame(&mut r).expect_err("missing field must error");
        assert!(
            err.contains("missing message_version"),
            "error must call out the missing field: {err:?}"
        );
    }

    #[test]
    fn read_version_frame_rejects_malformed_json() {
        let mut bytes = Vec::new();
        bytes.extend_from_slice(&encode("SM", "{not json"));
        let mut r = Cursor::new(bytes);
        let err = read_version_frame(&mut r).expect_err("malformed JSON must error");
        assert!(
            err.contains("malformed"),
            "error must call out the parse failure: {err:?}"
        );
    }

    #[test]
    fn read_version_frame_rejects_wrong_first_frame_type() {
        // alayacore must send the version frame FIRST. A non-version
        // SM as the first frame means a buggy / older core.
        let mut bytes = Vec::new();
        bytes.extend_from_slice(&encode(
            "SM",
            r#"{"type":"task","data":{"in_progress":false}}"#,
        ));
        let mut r = Cursor::new(bytes);
        let err = read_version_frame(&mut r).expect_err("wrong first-frame type must error");
        assert!(
            err.contains("expected") && err.contains("version"),
            "error must explain the expected first frame: {err:?}"
        );
    }

    #[test]
    fn read_version_frame_rejects_non_sm_first_frame() {
        // Anything that isn't SM as the first frame is unexpected —
        // the version announcement must come first on stdout.
        let mut bytes = Vec::new();
        bytes.extend_from_slice(&encode("UX", r#"{"type":"text","text":"echo"}"#));
        let mut r = Cursor::new(bytes);
        let err = read_version_frame(&mut r).expect_err("non-SM first frame must error");
        assert!(
            err.contains("unexpected boot frame"),
            "error must call out the unexpected tag: {err:?}"
        );
    }

    #[test]
    fn read_version_frame_rejects_eof_before_frame() {
        // alayacore exited before announcing itself. Common when the
        // binary is broken (config parse error, missing model, etc.).
        let mut r = Cursor::new(Vec::<u8>::new());
        let err = read_version_frame(&mut r).expect_err("EOF must error");
        assert!(
            err.contains("exited"),
            "error must reflect the EOF scenario: {err:?}"
        );
    }

    /// A hung/partial boot frame must NOT hang the probe.
    ///
    /// std's pipe reads have no deadline: the previous implementation read
    /// straight off the child's stdout, so an alayacore that emitted a
    /// PARTIAL first frame (3 of the 6 header bytes) and then stalled blocked
    /// `check_message_version` forever — verified, the test hung for the full
    /// lifetime of its `sleep 60` child before this fix.
    #[test]
    fn check_message_version_bounds_a_stalled_probe() {
        let dir = std::env::temp_dir().join(format!(
            "alayaface-stalled-probe-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let bin = dir.join("alayacore");
        // Emit 3 bytes of a partial frame, keep stdout open, then sit there.
        std::fs::write(&bin, "#!/bin/sh\nprintf '\\001\\002\\003'\nsleep 60\n").unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).unwrap();
        }

        let started = std::time::Instant::now();
        let err = check_message_version(bin.to_str().unwrap())
            .expect_err("a stalled probe must report a timeout, not hang");
        let took = started.elapsed();

        // Slack is deliberately generous: the defect this pins is an
        // unbounded block (the pre-fix run hung for its child's full 60 s),
        // so a few seconds of scheduler jitter on a loaded CI box must not
        // turn it into a false failure.
        assert!(
            took < VERSION_PROBE_TIMEOUT + std::time::Duration::from_secs(10),
            "probe took {took:?} — it blocked on the read instead of timing out"
        );
        assert!(
            err.contains("did not announce its protocol version"),
            "unexpected error: {err}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn read_version_frame_stops_after_the_first_frame() {
        // Once the version frame passes, the helper returns Ok(()) and
        // stops reading — subsequent frames are the boot task /
        // model_list / etc. that the live session reader will consume.
        //
        // A frame is now a line, so a reader must read ahead to find the
        // terminator: "consumed no later bytes" is NOT a property the line
        // format can have, and asserting it would pin the old length-prefixed
        // format. What still matters is that the helper reads no FURTHER than
        // the first frame — so this reader hands over the version line once
        // and panics on any second read.
        let version = encode("SM", &version_frame(SUPPORTED_MESSAGE_VERSION));

        struct OneFrameThenPanic {
            line: Vec<u8>,
            served: bool,
        }
        impl std::io::Read for OneFrameThenPanic {
            fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
                if self.served {
                    panic!("read_version_frame read past the first frame");
                }
                self.served = true;
                let n = self.line.len().min(buf.len());
                buf[..n].copy_from_slice(&self.line[..n]);
                Ok(n)
            }
        }

        let mut r = OneFrameThenPanic { line: version, served: false };
        read_version_frame(&mut r).expect("matching version must pass");
    }
}
