# Tool card repair

Status: implemented and reviewed; deployment pending. Owner: shared conversation renderer in index.html.
Scope: Claude and Codex terminal output, MCP result formatting, disclosure interaction, replay/live identity.

1. Reproduce current adapter terminal metadata and MCP content in real browser tests. Existing TestToolReplayMessageFormat and TestToolOutputTextExtraction only check Go payloads, so distinct DOM regressions belong in tool_ui_test.go. TestReplayAnsweredPermissionDoesNotLookBusy remains the permission lifecycle guard; separate tool routing coverage checks replay, hidden history and unknown IDs.
2. Append terminal chunks to the latest output snapshot; retain exit metadata. Extract readable MCP content and preserve unknown structured results. Use a keyboard accessible header button with synchronized disclosure state and selectable output.
3. Register replay cards for exact ID updates; update hidden replay models before pagination and never route an explicit unknown ID to the last tool. Keep expanded IDs across same-conversation replay replacement.
4. Run focused browser regressions, full Go and Node suites, inspect phone/desktop screenshots, obtain independent review, and record validation. Preserve the private reader if releasing.

Validation: focused browser regressions failed before each fix and now pass. Full Go/browser suite passed (103.758s); all 70 Node tests passed. Independent review confirmed rendered identity, hidden multi-page chunks, snapshot precedence and MCP structured details. Phone and desktop screenshots inspected. Physical-device touch behavior remains unverified. Durable behavior and test commands are in README.md.
