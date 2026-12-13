# Snappy conversation opening
Status: deployed 2026-12-12; retained as design rationale and verification constraints. Owner: acp-mobile replay bridge and chat UI.

Opening a recently visited chat should show its last visible transcript immediately, then replace it with authoritative current history. First opens should transfer recent exchanges rather than the whole transcript. Existing history remains accessible on demand. Permissions and sending remain disabled until replay confirms current state.

Use a bounded in-memory browser preview cache keyed by machine, session ID and process; keep scroll position, expire previews, and never persist transcript HTML to storage. Preview content is inert until replaced. Reconnection keeps the existing visible transcript.

An opt-in `history=recent` WebSocket mode spools the initial replay into a private temporary file for the connection lifetime. Send session metadata plus the last four complete user exchanges. Older pages of four exchanges travel through namespaced history frames on the same socket, never forwarded to the agent. Keep the existing unmodified full-replay path for older clients and older peers. Delete the spool when disconnected. Collect timing marks for opening, first visible content, and synchronized replay.

Approaches: browser cache alone hides repeated downloads but leaves cold opens slow; protocol-wide delta cursors remove more work but require multiplex changes. The selected approach combines immediate browser previews with bridge pagination, without changing multiplex. One unusually large exchange can still be large; preserving its tool and permission context takes precedence over arbitrarily truncating records.

Historical pages are parsed without changing live session metadata, pending permissions, generating state, or the active streamed message. Their nodes prepend in chronological order and preserve the visible scroll anchor.

Review refinements: preserve a content anchor by recovering older pages before replacing a scrolled preview; send pages on a serialized worker independent of inbound commands; allow metadata between prompt blocks; enforce one image budget across incoming pages and retained turns. Collapsed tool bodies are omitted from inert previews. Replay approvals require current protocol evidence, and keyboard sending waits for synchronization.
