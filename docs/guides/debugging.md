# Debugging

You debug CDD by running it from source under [Delve](https://github.com/go-delve/delve), the Go
debugger, and attaching an IDE to it. Delve listens on a port, as the JVM does when the Identity
Server starts with `-debug`. Breakpoints, stepping and variables then work in VS Code, GoLand or
the `dlv` command line.

| Port | What |
|---|---|
| 2345 | Delve, on `127.0.0.1` only. The debugger attaches here. |
| 8900 | CDD |
| 9443 | Identity Server and the Console |

## Prerequisites

- Go, at the version in `go.mod`.
- Delve. `make dlv` installs the version the repository pins into `bin/tools/dlv`. `make debug` and
  the local setup script install it on first use.
- VS Code with the Go extension (`golang.go`), or GoLand.
- macOS: the Xcode Command Line Tools. If macOS asks for your password when Delve starts,
  `sudo DevToolsSecurity -enable` stops the prompt.
- Optional: `sqlite3` or a database viewer such as DBeaver, to look at the tables.

## Start CDD for debugging

### With an Identity Server

This is the usual setup. Add `--debug` to the local setup script. See
[Local Development Setup](local-development.md) for the first `up`.

```bash
./scripts/local-setup/script.sh up --debug       # provision, then start CDD under Delve
./scripts/local-setup/script.sh start --debug    # an existing setup
./scripts/local-setup/script.sh restart --debug  # after a code change
```

- Delve builds CDD from your working tree, without optimizations, and starts it at once. CDD does
  not wait for a debugger.
- The summary has a `Debugger` line with the Delve address. `--debug-port PORT` changes the port.
- `--debug` is not recorded. A later `start` without it runs the normal binary.
- `down` stops Delve and CDD together.
- If CDD exits under Delve, for example on a configuration error, the script stops Delve and prints
  the end of `logs/cds.log`.

`restart --debug` rebuilds from the working tree, so it picks up a code change without `up`.

### CDD alone

```bash
make debug                                  # Delve on 127.0.0.1:2345
make debug DEBUG_PORT=2346                  # another port
CDS_HOME=/path/to/cds-home make debug       # another CDD home
```

The CDD home is `config/` unless `CDS_HOME` is set. `config/repository/conf/deployment.yaml` expects
PostgreSQL and certificates in `/etc/certs`, so point `CDS_HOME` at a home of your own, or edit a
copy. CDD reads the `${...}` values from the environment and from `config/*.env`, as for any run
from source.

## Connect a debugger

You can attach, detach and attach again while CDD runs.

### VS Code

The repository has `.vscode/launch.json`.

1. Open the repository in VS Code.
2. Open **Run and Debug** (Cmd+Shift+D on macOS, Ctrl+Shift+D on Windows and Linux).
3. Select **Attach to CDD** and press F5.
4. Click the gutter left of a line number to set a breakpoint.

F10 steps over, F11 steps into, and F5 continues. **Disconnect** (Shift+F5) leaves CDD running.

### GoLand

1. **Run > Edit Configurations > + > Go Remote**.
2. Set **Host** to `127.0.0.1` and **Port** to `2345`.
3. Run the configuration in **Debug** mode.

### Delve command line

```bash
bin/tools/dlv connect 127.0.0.1:2345
```

```text
(dlv) break HandleHealth                 # or file:line
(dlv) continue
(dlv) print r.URL.Path
(dlv) stack
(dlv) goroutines
(dlv) quit -c                            # detach and leave CDD running
```

A plain `quit` asks whether to stop CDD.

## Example: list the profiles of an organization

1. Start CDD with an Identity Server: `./scripts/local-setup/script.sh start --debug`.
2. Attach the debugger.
3. Set breakpoints at the start of these functions:
   - `GetAllProfiles` in `internal/profile/handler/profile_handler.go`, the handler
   - `GetAllProfilesCursor` in `internal/profile/service/profile_service.go`, the service
   - `GetAllProfiles` in `internal/profile/store/profile_store.go`, the store
4. Send the request. Open **Customer Data** in the Console at `https://localhost:9443/console`, or
   call the API with the client application the script registered:

   ```bash
   source .local-dev/state.env
   TOKEN=$(curl -sk -u "$CLIENT_ID:$CLIENT_SECRET" \
     https://localhost:9443/t/carbon.super/oauth2/token \
     -d grant_type=client_credentials -d scope=internal_cds_profile_view | jq -r .access_token)
   curl -sk -H "Authorization: Bearer $TOKEN" -H "X-Correlation-ID: debug-1" \
     https://localhost:8900/t/carbon.super/cds/api/v1/profiles
   ```

5. Step through the layers. Look at `org.ID`, `limit` and `cursor` in the handler, and at the rows
   the store returns.
6. Find the request in the logs with its correlation ID: `grep debug-1 .local-dev/logs/cds.log`.

While CDD is stopped at a breakpoint, its callers wait. The Console and the Identity Server time
out after a while. That is expected; continue, and send the request again.

## Debug a test

Unit tests:

- VS Code: open a test file, select **Debug tests in this package**, and press F5. You can also
  click **debug test** above a test function.
- Command line: `bin/tools/dlv test ./internal/profile/service -- -test.run TestName`.

Integration tests, on the inbuilt database, need no Docker:

- VS Code: select **Debug an integration test (SQLite)**, press F5, and enter the test name.
- Command line: `CDS_TEST_DB=sqlite bin/tools/dlv test ./test/integration -- -test.run TestName`.

## Look at the database

- SQLite, the default of the local setup: `.local-dev/cds-home/repository/database/cds.db`. Open it
  read-only while CDD runs, for example `sqlite3 -readonly <path>`, or as a SQLite connection in
  DBeaver.
- PostgreSQL with `--db postgres`: `docker exec -it cds-postgres psql -U cds cds_db`.

## The Console

The Console is a separate application in `wso2/identity-apps`. Debug it in the browser DevTools.
In the **Network** tab, a call to CDD has an `X-Correlation-ID` response header. Search the CDD
logs for that ID to find the server side of the call.

## An installed pack

A pack has no debug port, and attaching Delve to it is not useful:

- Release binaries are optimized. Functions are inlined and most variables cannot be read.
- Stopping a Delve that attached to a process also stops the process.

For a problem in a pack:

1. Start it with `bin/start.sh --debug`, which logs at `DEBUG` level, and send the request with an
   `X-Correlation-ID` header. See [Logging](logging.md).
2. Reproduce from source at the version of the pack, under Delve:

   ```bash
   git checkout v<version>        # for example v1.0.0-beta
   ./scripts/local-setup/script.sh restart --debug
   ```

Never expose the Delve port. Anyone who can connect to it can run code as CDD. The script and
`make debug` bind it to `127.0.0.1`.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| `port 2345 is already in use` | Another Delve, or another setup. Use `--debug-port`, or `DEBUG_PORT` with `make debug`. |
| A breakpoint is never hit, or `Warning: debugging optimized function` | The process is not the one Delve built. Restart with `--debug` or `make debug`. |
| A variable shows as `optimized away` | The same: an optimized binary. |
| The debugger connects but nothing stops | Check that the request reaches this CDD: the access log, or the `X-Correlation-ID` in `cds.log`. |
| `Stop reason: exited` in `cds.log` | CDD exited under Delve. The lines before it give the reason. |
