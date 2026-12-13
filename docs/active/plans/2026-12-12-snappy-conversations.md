# Snappy conversations implementation plan
> Execute with superpowers:executing-plans, inline, followed by one fresh review.

Status: implementation complete; retained for integration review. Owner: acp-mobile replay bridge and chat UI.
Goal: immediate cached previews and recent-first replay with older history available.
Architecture: connection-owned disk spool, opt-in paged replay, browser preview cache; older peers retain full-replay compatibility.
Tech Stack: Go, inline JavaScript, Go browser tests and node:test.
Spec: docs/active/specs/2026-12-12-snappy-conversations-design.md

## Global constraints
No daemon restart. No deployment without completing review and verification. Preserve private production reader integration. Work in the isolated feature worktree. No transcript persistence in browser storage.

## Review focus
Live records during older-page loading; permission cards must never become actionable from history/cache; incomplete exchanges and split user image blocks; fleet proxy forwarding of opt-in query; cleanup on connection failure and stale callbacks.

## Test coverage
Existing TestReplayBridgePreservesBoundariesAndRecordOrder protects the legacy stream; retain it. New paged bridge tests are distinct protocol behavior and cover the initial recent window, metadata, ordered older pages, and interception of local requests. Existing TestHistoryLoadingWaitsForCompleteMarker and TestReconnectKeepsTranscriptAndShowsGraceState protect replay readiness and reconnection; reuse. New browser tests cover cross-chat cached preview/inertness and older page loading during live traffic, which those same-session tests do not exercise. Existing thought/tool/image/permission tests protect parser behavior during its extraction. Extend fleet proxy coverage for the recent query.

## Task 1: Recent replay transport
Files: replay_history.go, replay_test.go, main.go, wsproxy.go, wsproxy_test.go.
Interfaces: history=recent opt-in; acp-mobile/history request; history_state {more}, history_record {message}, history_end {more,error?} responses. Disk spool pages contain four user exchanges; bootstrap records carry session identity and current settings.
- [x] Add failing bridge paging test and run it.
- [x] Implement spool, page delivery, request interception and proxy query forwarding.
- [x] Run bridge/proxy tests and commit.

## Task 2: Cached preview and older pages
Files: index.html, ui_replay_test.go, index_test.mjs.
Interfaces: parser returns turns plus replay state; historical parsing does not apply live state. Cache uses stable session identity and bounded cloned inert DOM. Socket frames load earlier messages without blocking live traffic.
- [x] Add failing browser cache/history cases.
- [x] Extract parser using existing replay coverage, implement preview cache and page handling, timing marks.
- [x] Run node and targeted browser tests, then full Go suite.
- [x] Update README, record verification and review, commit and prepare local review handoff.

## Review and verification
The fresh review identified lost reading anchors, blocked outbound controls during page downloads, metadata splitting a prompt, and per-page rather than aggregate image limits. Each was reproduced before fixing. Existing approval coverage now also rejects permissions followed by completion and plans from finished turns. A keyboard-send regression keeps drafts intact during synchronization.

Transport tests pass under the race detector. The full Go/browser suite and all 70 Node tests passed after the main fixes; the final full-suite rerun including the keyboard guard passed in 100.045 seconds. Local live-data measurements: 4.79 MB to 0.59 MB and 32.8 MB to 19.2 MB for initial transfer. One large recent exchange can still dominate cold loading. Physical phone latency and delayed-image scroll anchoring were not measured.

Implementation is kept as one cohesive feature commit after review, rather than separate transport/UI commits. Integration must preserve the private production reader. Nothing has been deployed. This plan remains active solely for integration review; operational behavior and recovery are documented in README.md.
