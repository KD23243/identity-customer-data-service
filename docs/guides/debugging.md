# Debugging

`bin/start.sh --debug <port>` runs CDD under [Delve](https://github.com/go-delve/delve), the Go
debugger, as `-debug <port>` does for the Identity Server. CDD logs at `DEBUG` level, and Delve
listens on the port for VS Code, GoLand or the `dlv` command line to attach. Breakpoints, the stack
and variables then work.

| Port | What |
|---|---|
| 2345 | Delve, on `127.0.0.1` only, when started with `--debug 2345`. The debugger attaches here. |
| 8900 | CDD |
| 9443 | Identity Server and the Console |

## Prerequisites

- Go, or Delve. The pack does not include Delve. `--debug <port>` looks for `dlv` on `PATH`, then
  in `<CDD_HOME>/tools`, then in Go's bin directory. If none has it and Go is installed, it builds
  the Delve version CDD pins into `<CDD_HOME>/tools`, once, and reuses it afterwards. Go fetches the
  source through the Go module proxy and checks it against the checksum database. Without Go,
  install Delve from a package manager, for example `brew install delve` on macOS.
- To run `dlv` yourself, for example `dlv connect`, it has to be on `PATH`. `go install` puts it in
  Go's bin directory, `~/go/bin` unless `GOBIN` or `GOPATH` say otherwise, and the Go installer does
  not add that directory to `PATH`:

  ```bash
  go install github.com/go-delve/delve/cmd/dlv@v1.27.2
  export PATH="$(go env GOPATH)/bin:$PATH"    # add this line to ~/.zshrc or ~/.bashrc to keep it
  ```

- The CDD source at the version of the pack, so that the lines match:
  `git checkout v<version>`, for example `v1.0.0-beta`.
- VS Code with the Go extension (`golang.go`), or GoLand.
- macOS: the Xcode Command Line Tools. If macOS asks for your password when Delve starts,
  `sudo DevToolsSecurity -enable` stops the prompt.

## Start CDD for debugging

```bash
bin/start.sh --debug 2345       # bin\start.bat --debug 2345 on Windows
```

- The first start may install Delve first, which takes up to a minute.
- CDD starts at once and does not wait for a debugger.
- It runs in the foreground, as usual. Ctrl+C stops Delve and CDD together, also while a debugger
  is attached or CDD is paused at a breakpoint. CDD does not go through its graceful shutdown.
- If CDD exits on its own, for example on a configuration error, Delve stops too, and `start.sh`
  exits with an error.
- `--debug` without a port only sets the log level and does not start Delve. See
  [Logging](logging.md).

## Connect a debugger

You can attach, detach and attach again while CDD runs.

### VS Code

The repository has `.vscode/launch.json`.

1. Open the CDD source in VS Code.
2. Open **Run and Debug** (Cmd+Shift+D on macOS, Ctrl+Shift+D on Windows and Linux).
3. Select a configuration and press F5:
   - **Attach to a CDD pack**, for a pack from the releases page. Those packs are built in GitHub
     Actions, and this configuration maps their source paths to your checkout.
   - **Attach to a CDD pack built here**, for a pack you built with `make dist`.
4. Click the gutter left of a line number to set a breakpoint.

F10 steps over, F11 steps into, and F5 continues. **Disconnect** (Shift+F5) leaves CDD running.

### GoLand

1. **Run > Edit Configurations > + > Go Remote**.
2. Set **Host** to `127.0.0.1` and **Port** to `2345`.
3. Run the configuration in **Debug** mode.

For a pack from the releases page, set breakpoints by function name if a line breakpoint does not
bind; the source paths in the pack are those of the build machine.

### Delve command line

```bash
dlv connect 127.0.0.1:2345      # not on PATH: ~/go/bin/dlv, or <CDD_HOME>/tools/dlv
```

```text
(dlv) break HandleHealth                 # a function name, or file:line
(dlv) continue
(dlv) args
(dlv) stack
(dlv) goroutines
(dlv) quit -c                            # detach and leave CDD running
```

A plain `quit` asks whether to stop CDD.

## Example: list the profiles of an organization

1. Start CDD with `bin/start.sh --debug 2345`, and attach the debugger.
2. Set breakpoints at the start of these functions:
   - `GetAllProfiles` in `internal/profile/handler/profile_handler.go`, the handler
   - `GetAllProfilesCursor` in `internal/profile/service/profile_service.go`, the service
   - `GetAllProfiles` in `internal/profile/store/profile_store.go`, the store
3. Open **Customer Data** in the Console at `https://localhost:9443/console`, or call the API with a
   token that has the `internal_cds_profile_view` scope:

   ```bash
   curl -sk -H "Authorization: Bearer $TOKEN" -H "X-Correlation-ID: debug-1" \
     https://localhost:8900/t/carbon.super/cds/api/v1/profiles
   ```

4. Step through the layers, and look at the rows the store returns.
5. Find the request in the log with its correlation ID, `debug-1`.

While CDD is stopped at a breakpoint, its callers wait. The Console and the Identity Server time
out after a while. That is expected; continue, and send the request again.

In the Console, the browser DevTools **Network** tab shows the `X-Correlation-ID` response header
of each call to CDD. Search the CDD log for that ID to find the server side of the call.

## What to expect from a release build

The pack's binary is optimized. Breakpoints and the stack work, but some variables show as
`optimized away`, and stepping can jump between lines or skip inlined functions.

## Security

Never expose the Delve port. Anyone who can connect to it can run code as CDD. `--debug <port>`
binds it to `127.0.0.1` only. Use it on a machine you control, not on a production server.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| `Delve, which is not installed, and Go is not installed to build it` | Install Go, or Delve. See [Prerequisites](#prerequisites). |
| `dlv: command not found` after `go install` | Go's bin directory is not on `PATH`. See [Prerequisites](#prerequisites). `--debug <port>` finds it there anyway. |
| `could not install Delve` | `go install` failed; Go's output after the message says why, often no access to the Go module proxy. Install Delve yourself, or set `GOPROXY`. |
| `something is already listening on 127.0.0.1:2345` | Another Delve. Stop it, or pass another port to `--debug`. |
| A line breakpoint never binds | The source paths do not match. Use **Attach to a CDD pack** for a release pack, or break on a function name. |
| A breakpoint binds but is never hit | Check that the request reaches this CDD: the access log, or the `X-Correlation-ID` in the log. |
| A variable shows as `optimized away` | A release build. See [What to expect from a release build](#what-to-expect-from-a-release-build). |
| `HTTP/2 stream … was not closed cleanly: INTERNAL_ERROR` after a breakpoint | CDD sends a response within 15 seconds or drops it, and the clock runs while the request is paused. The stepping was real; send the request again. |
| `CDD exited with status <n> under Delve` | CDD stopped on its own, for example on a configuration error, and Delve was stopped with it. The log above gives the reason. |
