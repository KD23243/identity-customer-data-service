# Local Development Setup

Run CDD from source beside an Identity Server on the same machine. The setup is
the same as an [on-premises installation](on-prem-installation.md), with a pack
built from your checkout.

## Build a pack for your machine

```bash
make dist PLATFORMS="$(go env GOOS)/$(go env GOARCH)"
unzip -q target/dist/cdd-*.zip -d ../cdd-local
cd ../cdd-local/cdd-*/
```

## Configure CDD

The pack's `repository/conf/deployment.yaml` already matches a default Identity
Server on `localhost:9443`, and its certificate is the one a default Identity
Server 7.3.0 trusts, so no certificate set up is needed on one host.

Fill in `repository/conf/secrets.env`:

```text
SERVICE_CREDENTIALS_ENCRYPTION_KEY=<openssl rand -base64 32>
AUTH_SERVER_ADMIN_PASSWORD=<the admin_password you give the Identity Server>
```

The inbuilt database needs nothing else. For another datasource, see
[Database](../../README.md#-database) in the README.

## Switch CDD on in the Identity Server

Use an Identity Server release that carries the CDD integration, add the
`[customer_data_service]` block to its `deployment.toml` and restart it, as in
[Switching CDD on in the Identity Server](on-prem-installation.md#switching-cdd-on-in-the-identity-server).
Then enable CDD for the organization from the Console.

## Run

```bash
bin/start.sh --debug
```

To step through the code in a debugger, add a port: `bin/start.sh --debug 2345`. A pack built from
your checkout needs no path mapping; see [Debugging](debugging.md).

## Pick up a code change

From the repository root, rebuild the binary into the pack and start it again.
The configuration, secrets and database stay as they are:

```bash
go build -o ../cdd-local/cdd-<platform>-<version>/bin/cdd ./cmd/cdd
```

## Tests

```bash
make unit-test
make integration-test-sqlite
```

The integration tests run CDD alone. The Identity Server side is not covered,
so check a change that touches it against a running Identity Server.
