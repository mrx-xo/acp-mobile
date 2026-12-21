# acp-mobile

> **WIP** — Functional and in daily use, but still under active development.
>
> **Security warning:** This exposes ACP agent sessions over HTTP/WebSocket. It has hardening measures (authkey cookies, CSRF via Sec-Fetch-Site, DNS rebinding protection, CSP nonces, rate-limited auth, localhost-only binding) and is designed for use over Tailscale, but it hasn't had a dedicated security review. Be cautious about exposing machines with sensitive data or credentials.

Mobile web UI for [ACP](https://github.com/zed-industries/agent-client-protocol) sessions running through [acp-multiplex](https://github.com/ElleNajt/acp-multiplex).

Discovers all live acp-multiplex sockets on the machine, groups them by project, and lets you chat with any session from your phone.

## Branches and releases

- `master` tracks the original upstream (`origin/master`).
- `dev` is public development and tracks `fork/dev`. The main checkout uses it.
- `prod` is the complete private production source, including the embedded
  reader, and tracks `forge/prod` in a separate worktree.

Make public changes on `dev` or a temporary feature branch based on it. Promote
reviewed changes into `prod`, preserving its private additions. Never merge
`prod` back into `dev` or push private source to the public `fork` remote.
Private-only changes belong on `prod` or a private feature branch based on it.

Deployment builds an exact reviewed commit from `prod`; the machine-local
`acpMobileCommit` pin records the installed version. A branch push alone does
not deploy. See `CLAUDE.md` for the build and verification procedure.
Older `release/*` branches are historical snapshots; new releases use `prod`.

## Features

- **Session discovery** — automatically finds all active acp-multiplex sockets, groups by project
- **Chat interface** — WebSocket bridge to any session with markdown rendering, streaming, tool call display
- **File browser** — browse and view files from session working directories
- **Diff review** — read-only, phone-first reader for what changed (see below)
- **Auth** — random 256-bit authkey (generated on first run, stored in `~/.acp-mobile/authkey`)
- **Security hardening** — CSRF protection, DNS rebinding protection, CSP headers, XSS-safe markdown

## Orrery views

Tap the Orrery title at the top to cycle through Projects, Sessions (most
recent first), and Machines. Machines groups live chats by their owning
machine, using fleet display names. Pinned chats stay first within each
group. Your selected view is remembered after reload.

## Tool details

Tool card repairs and complete input/output formatting were merged and deployed
on 2026-12-12; the private release retains the embedded reader.

Tool cards use the same renderer for Claude and Codex. Select the card header
(or focus it and press Enter/Space) to expand details; output remains selectable
without collapsing the card. Terminal streams include the command, accumulated
output and exit status. MCP text results are shown directly; unknown structured
results remain available as JSON.

Expanded cards show complete Input and Output sections with source-copy buttons.
Nested objects and arrays use labeled fields; multiline values keep real line
breaks, and recognized code uses syntax colors. File writes have no preview
cutoff. The detail area scrolls without shortening its content. JSON-encoded
output is unpacked only when doing so preserves its data; literal escapes in
ordinary text and commands remain literal. Copy retains the original text or
complete structured payload, independently of presentation.

Code output uses the existing syntax colors when a file-read path, explicit
language/path metadata, or a labeled code fence identifies a supported language.
Ordinary logs stay plain; a command mentioning a source file does not make its
output code. Coloring runs when a completed card is expanded, with a bounded
per-card cache. Active streams, values longer than 50,000 characters, and values
with lines longer than 500 characters stay plain, retaining their complete text
and original copy source. No highlighting
library or extra network request is required.

Tool code and diff syntax share the Emacs `mr-x-code-colors.el` palette:
declarations/config keys blue, references cream, property reads orange,
functions/operators aqua-green, keywords red, types yellow, strings green,
and literals purple. Code blocks use the darker inset background. Token roles
are recognized from local syntax, including common declarations, parameters,
destructuring and member access; this is a lightweight lexical highlighter,
not Emacs Tree-sitter or a language server. Ambiguous names retain the default
reference color; a diff row cannot infer context from lines outside that row.

Replay and live updates match by tool ID, including tools in earlier history.
Expanded cards stay open when the current conversation reconnects. The temporary
cached preview remains read-only while its conversation is syncing.

Run the deterministic browser regressions with
`go test -run 'TestTool(Terminal|ReplayRoutes|AcrossHistory|MCP|Inputs|OutputSyntax|HighlightingWork)' .`; they use synthetic
Claude/Codex payloads and never send prompts to a live agent.

## Conversation loading

Merged and deployed on 2026-12-12. The private production build preserves the
embedded reader; the Occult README owns its exact release pin and rollback.

The recent-history protocol is opt-in (`/ws?history=recent`). It sends session
metadata and the latest four user exchanges first; `Load earlier messages`
fetches older exchanges on the same connection. Old clients and fleet peers
that do not support this option continue to use the full replay. Tool records,
consecutive text/photo prompt blocks, and turn-completion records remain together.
A single exchange with large tool output can still be expensive to transfer.

Recently visited conversations have an immediate read-only preview while the
current replay syncs. Previews live only in page memory: up to five entries,
4 MiB of serialized HTML in total, 2 MiB per entry, expiring after ten minutes.
They are keyed by machine, session ID, and process ID. Reloading clears them;
sessions without a known ID and oversized previews use the normal recent replay.
Collapsed tool details are omitted from the inert preview. Cached permission
controls remain inert until replaced by current state. If the reader was in
older history, synchronization fetches enough older pages to restore the visible
message anchor before replacing the preview. This may take longer than a bottom-of-chat sync.

The bridge spools each connection's initial history to a private temporary file,
unlinked immediately on Unix and removed at disconnect on Windows. It does not
keep another full transcript in RAM. A reconnect creates a new snapshot and
resets older-page pagination. History downloads run separately from incoming
commands so a slow download does not hold up Stop or permission responses. A stalled older-page request reconnects after
30 seconds rather than retrying an ambiguous cursor. Troubleshooting: inspect
`conversationTiming` in the browser console for milliseconds from selection to
first content insertion and replay synchronization; these are not network-only
or painted-frame measurements. Look for `ws history:` in server logs for spool
failures. Omitting `history=recent` exercises the original full-replay bridge.

## Message spacing and copying

Sent and queued prompts retain their original line breaks, blank lines, tabs,
and spaces. Message bubbles preserve whitespace when displaying plain text;
agent replies still render Markdown. Whitespace-only prompts are not sent.

Swipe left on a message and choose `Copy text` to copy its original plain
text, including leading and trailing whitespace. Code-block copy buttons also
retain the source's whitespace. Native text selection follows browser rules
and may omit a final newline at a block boundary. Rich-text copying is not
provided. Whitespace already stripped from older sent messages cannot be
recovered.

History transcripts support native text selection and copying inside user
and agent messages, including highlighted search matches and rendered Markdown.

## New chat

New chat opens a Home, Project, Agent, Prompt stepper. Home remembers pinned
and recent launch combinations; reopening an unfinished draft resumes its step.
On Prompt, use the `+` button inside the message bubble at its top left to attach photos;
remove selected images with their thumbnail controls before starting. A
single touch on `Start` dismisses the keyboard and immediately opens an empty
conversation. Startup progress appears inside that conversation while the agent
starts and its session is discovered; the composer becomes available on connection.
If startup fails or discovery takes too long, use the retry icon to check the
created chat again, or the back icon beside it to return to the preserved draft.
Leaving during startup does not pull you back when the agent becomes available.
Photos are sent with the first message once the new chat connects. Photos
are held in page memory, so reloading before delivery loses the attachments
but preserves the text draft. If delivery times out, reopen New chat and use
`Open chat` to retry the existing chat. Failed launch settings leave the
message unsent for review.

Explicit settings, preset/default launches and clones all return the exact
created buffer, including when model, permissions or effort confirmation
fails. Clone opens that existing chat after a settings error; if discovery
is delayed, `Open clone` retries discovery without creating a second chat.
This recovery target stays in page memory. New chat's draft recovery is
persisted separately and is not overwritten by cloning.

Launch-fix verification (2026-10-01): the full Go/browser suite has two
unchanged baseline failures with the local headless Brave screen dimensions:
`TestStandaloneViewportRestoreAfterKeyboardDismiss` and
`TestStandaloneViewportNudgeOnPageshow` expect `874px` but observe `1440px`.
Both reproduce on the previous commit. Launch, clone and draft-recovery
checks pass; these viewport fixtures remain a separate test-harness issue.

## Diff review

A read-only diff reader with two scopes, opened from inside a chat. It
never touches the working tree, the index, or any ref.

- **This turn** shows the latest completed turn that was started from
  acp-mobile. The server stages the working tree into a temporary index
  and object directory before it forwards the prompt, does it again when
  the response arrives, and saves the diff of the two trees under
  `~/.acp-mobile/turn-diffs/<sessionId>.json`. That snapshot is
  immutable: later edits do not change it, and only the next completed
  phone turn replaces it. Turns started from Emacs or another client have
  no snapshot and the tab says `Snapshot unavailable`; the repository
  diff is never substituted. A cancelled or failed prompt, a disconnect
  mid-turn, or a server restart during a turn discards the capture.
- **Before commit** opens from the branch segment in the chat header or
  the git button on the pull-down toolbar, and is computed fresh from the
  session's repository on every open or `Refresh`: staged changes against `HEAD` (or the empty
  tree in a repository with no commits), unstaged changes against the
  index, and untracked files as additions from `/dev/null`. A partially
  staged file appears once under `Staged` and once under `Unstaged`.
  Directories that are not a Git repository get a labelled reason.

Binary files, renames without content changes, and output past the 2 MB
cap are labelled rather than rendered as code; a truncated response
says so in the summary. Rows carry one line-number column (old numbers
for removals, new numbers otherwise) and a `+` / `-` marker that stays
visible when `Hide numbers` is on; that preference is kept in
`localStorage`.

The endpoint is `GET /api/diff-review?scope=turn&sessionId=<id>` or
`GET /api/diff-review?scope=repository&pid=<multiplex pid>`; the pid
must belong to a live socket, an arbitrary path is never accepted.

## Setup

```bash
go build -o acp-mobile .
./acp-mobile [port]  # default 8090
```

The server binds to `127.0.0.1` only. On first run it generates an authkey and prints a URL with the key embedded — open that URL to authenticate.

Bundled Mermaid 11.12.2 lives in `assets/mermaid.min.js`, copied from
`~/.emacs.d/elpaca/repos/markdown-xwidget/resources/mermaid.min.js`.
Update this version note deliberately when replacing the bundle.

## Phone push (Web Push)

acp-mobile can send Web Push notifications to phones that installed it as a
home-screen web app. Requirements: an https origin (for example
`tailscale serve` in front of the port; when it proxies to this port the
link file switches to that https URL), the service worker at `/sw.js`, and
a tap on a chat's bell, which asks for notification permission and posts
the subscription to `/api/push-subscribe`. A local caller (Emacs) triggers
a push with:

```bash
curl -X POST -H "Cookie: authkey=$(cat ~/.acp-mobile/authkey)" \
  -H 'Content-Type: application/json' \
  -d '{"bufferName":"Claude Agent @ proj","title":"proj","message":"Finished"}' \
  http://127.0.0.1:8090/api/notify
```

State: `~/.acp-mobile/vapid.json` (signing keypair, generated once) and
`~/.acp-mobile/push-subscriptions.json`. Tapping a notification opens the
home-screen app on that chat.

## Session names

acp-mobile shows session names from acp-multiplex. To pass agent-shell buffer names through, set the `ACP_MULTIPLEX_NAME` environment variable when spawning the acp-multiplex process. In agent-shell, this requires injecting it into `:environment-variables` (not `process-environment`) because `acp.el` starts the process lazily:

```elisp
(advice-add 'agent-shell--make-acp-client :around
            (lambda (orig-fn &rest args)
              (let* ((buf (plist-get args :context-buffer))
                     (name-var (when buf
                                 (format "ACP_MULTIPLEX_NAME=%s" (buffer-name buf)))))
                (when name-var
                  (plist-put args :environment-variables
                             (cons name-var (plist-get args :environment-variables))))
                (apply orig-fn args))))
```

## Stopping acp-mobile

Don't use `pkill -f acp-mobile` — on macOS, `-f` can match unrelated processes (confirmed empirically: `pgrep -f acp-mobile` matches claude agent processes). Best guess is that node's `process.title` argv rewriting causes `pgrep -f` to search into environment variable data in `KERN_PROCARGS2`. Use `pkill -x acp-mobile` instead.

## Requirements

- Go 1.21+
- One or more [acp-multiplex](https://github.com/ElleNajt/acp-multiplex) proxies running

## File links to installed Occult

The `feat/file-handoff` change extends the optional PR companion handoff.
With an Occult origin configured, Markdown links to local files retain their
labels and become tappable. A tap queues the file in Occult and requests its
notification; tap the banner to open the installed app. Without notifications,
open Occult manually within the handoff expiry window. Relative links capture
the chat directory, and remote-machine file links are explicitly refused.
Code examples stay inert. No browser fallback is offered for file failures.

Deploy the matching Occult file-handoff build as well as this companion build;
existing PR handoff origin/CORS/push configuration is reused. Privately deployed
on 2026-12-12 as release `257299ed465ae9db6cafcae1b325db21e64070e7`, preserving
the embedded reader and targeting production Occult. A real file handoff was
accepted; Marcos confirmed the installed-app file-link flow on his iPhone on
2026-12-12.
The Occult README owns setup, read-root
permissions, troubleshooting and completed physical-phone acceptance.

## Stage preview links

The optional `SYZYGY_STAGE_ORIGIN` environment setting enables handoff to the
installed Stage app, independently of Occult. Use Stage's exact HTTPS origin
without a path, query or fragment (loopback HTTP with an explicit port is
accepted for isolated development).

An agent's Markdown Stage link, or a Stage address alone on a line, becomes
tappable. A tap queues the exact show revision and named view and requests a
Stage notification. Tap that banner to open the installed Stage app. If no
notification is delivered, the toast says to open Stage manually. Code examples
and modified clicks keep their existing behavior. Loopback Stage addresses on
port 8795 are translated to the configured origin so the phone never tries to
connect to its own loopback interface. Invalid or unrelated URLs are unchanged.

Stage must deploy its matching handoff implementation, allow Syzygy's origin,
and have notifications enabled on the intended phone. Its `RUNBOOK.md`,
"Preview handoff from Syzygy", owns server setup, the bell control, expiry,
storage, recovery, and physical-device acceptance. No new Syzygy notification
subscription is needed. Remove `SYZYGY_STAGE_ORIGIN` to disable this integration.

Status: deployed on 2026-12-18, preserving the private reader. Automated
handoff and regression checks pass; physical phone notification acceptance
is pending. The Stage runbook owns deployment and rollback details.
