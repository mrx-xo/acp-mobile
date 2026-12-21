# acp-mobile

Mobile web frontend for ACP (Agent Communication Protocol) sessions.

## Debugging

Start acp-mobile locally in test mode on a separate port:

```bash
go run . --test-mode 18091
```

`--test-mode` skips Origin header checks on WebSocket, so you can connect with curl/python/websocat.

### Fake replay server

To test replay scenarios, use a fake socket server that sends crafted messages:

1. Write a Go program that listens on a Unix socket in `$XDG_RUNTIME_DIR/acp-multiplex/<pid>.sock`
2. Send JSON-RPC messages matching the ACP protocol
3. acp-mobile discovers sockets by PID, so the socket filename must match the server's PID
4. Connect via WebSocket: `ws://127.0.0.1:18091/ws?sock=<pid>`

For the deterministic thought-rendering fixture, run these from the repository in two
terminals:

```bash
go run ./testdata/thought-fixture-server.go
go run . --test-mode 18091
```

Open the authenticated URL printed by `acp-mobile`, select `TEST: Thought Rendering`,
watch the split progress records stream in, and reload the page to exercise completed
replay. The fixture uses fixed IDs and payloads from `testdata/thought-replay.jsonl`; it
does not contact a live agent or external API.

### Connecting to replay via WebSocket

```python
import websocket, json
ws = websocket.create_connection("ws://127.0.0.1:18091/ws?sock=<pid>", timeout=3)
while True:
    msg = json.loads(ws.recv())
    print(json.dumps(msg, indent=2)[:200])
```

### Deploying changes on MrX

Production runs locally from `~/.local/bin/acp-mobile` under the launchd job
`com.marcosandrade.acp-mobile` on port 8090. Do not copy files to a separate host.

The main checkout uses public `dev` (`fork/dev`). The private production
worktree is `~/worktrees/acp-mobile/prod`, on `prod` (`forge/prod`). `master`
tracks upstream. Never push `prod` or its private reader to `fork`, and never
merge it back into `dev`. Use `prod` for releases instead of making a new
`release/*` branch for each change.

1. Commit reviewed public changes on `dev` and push to `fork/dev`.
2. Promote those changes into the `prod` worktree, preserving private features.
   Test the combined release, commit it, and push to `forge/prod`.
3. Update the public `ACP_MOBILE_COMMIT` and adjacent history comment in
   `~/.dotfiles/macos/syzygy/build-acp-tools.sh` to the pushed public commit.
   Set `acpMobileCommit` in `~/.config/syzygy/build-pins.json` to the exact
   pushed private `prod` commit; this override selects the production build.
   Keep private commit IDs out of the public build script.
4. Run `~/.dotfiles/macos/syzygy/build-acp-tools.sh`. It builds the pinned
   commits into `~/.local/bin` and kickstarts the launchd job when it is loaded.
5. Verify the installed binary revision and the live UI/API version. The build
   script leaves the main checkout detached at the pin; switch it back to `dev`.
   Rollback selects the previous verified commit in the private pin and reruns
   the helper. Neither branch changes nor a push alone redeploy the app.
