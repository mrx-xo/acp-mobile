# Readable tool details

Status: implemented and reviewed; deployment pending. Owner: shared tool renderer in index.html.

User requirements: keep the approved card/disclosure; show all input/output content without truncation; render encoded newlines when their structured meaning is known; use readable grouping and syntax colors.

Design: labeled Input, Details and Output sections; recursively grouped object fields and array items, with wrapping, selectable multiline strings. Reuse the code reader's escaped-text highlighter and palette for recognized code fields. Retain original source for copy. Parse an entire JSON text only when a normalized round trip preserves its tokens, avoiding data loss from duplicate keys or large numbers. Never replace backslash escapes in arbitrary shell/code/plain text. Remove the old 2,000-character Write preview. Input metadata remains visible alongside diffs and plans.

1. Extend TestToolMCPResultsReadableAndSafe for structured output newlines, literal escapes, structured siblings and exact copy. Add TestToolInputsRemainCompleteReadable: the closest terminal test covers stream lifecycle/disclosure, while this distinct behavior is nested input formatting, all fields and long Write content. Preserve existing provider, pagination and keyboard cases.
2. Implement structured value rendering, full inputs, source-preserving copy and output parts while retaining outputText as the replay/terminal compatibility field. Ensure history reconciliation cannot reuse stale rendered parts.
3. Run focused regressions, inspect phone/desktop fixtures, run full Go/browser and Node suites, obtain independent review. Merge and deploy through the private reader release workflow; verify the installed build. Extract durable docs and retire this plan after completion.

Validation: focused browser tests failed before each behavioral fix and now pass. Full Go/browser suite passed in 105.649s; all 70 Node tests pass. Independent review findings were reproduced, fixed and rechecked with no remaining findings in the follow-up scope. Phone and desktop screenshots inspected; physical-device touch was not tested. Durable behavior and test commands are documented in README.md.
