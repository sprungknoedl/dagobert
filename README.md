<div align="center">
<img src="docs/medallion.png" width="120" height="120" alt="Dagobert">

# [dagobert]
</div>

**A collaborative platform for incident response**

Dagobert gives incident response teams a shared workspace for forensic
investigations: technical findings, timelines, tasks, and notes live in one
place, and reports are generated from your own document templates instead of
being written by hand at 2am.

It is inspired by [IRIS](https://github.com/dfir-iris/iris-web) and
[Aurora Incident Response](https://github.com/cyb3rfox/Aurora-Incident-Response),
but takes a deliberately lighter approach: where IRIS runs as a multi-container
Python stack with PostgreSQL, Dagobert is a single Go binary backed by SQLite —
one container, no external database, and a backup is a file copy. Unlike
Aurora's desktop, file-locking model, Dagobert is web-based, so the whole team
can work on a case concurrently.

![Case timeline](docs/screenshot-timeline.png)

| Lateral movement graph | Assets | Indicators |
|---|---|---|
| [![Lateral movement graph](docs/screenshot-graph.png)](docs/screenshot-graph.png) | [![Assets](docs/screenshot-assets.png)](docs/screenshot-assets.png) | [![Indicators](docs/screenshot-indicators.png)](docs/screenshot-indicators.png) |

## Features

- **Multi-case management** — separate workspaces per investigation, with
  per-case access control (role-based, managed in the UI).
- **Cross-case dashboard** — an overview across all cases, including a MITRE
  ATT&CK heatmap of observed techniques.
- **Timeline** — a unified chronology of attacker activity and investigative
  actions, with MITRE ATT&CK technique mapping.
- **Evidence, indicators & malware tracking** — structured records for assets,
  IOCs, collected evidence, and malware samples, with CSV import/export.
- **Lateral movement graph** — visualize the relationships between
  compromised hosts, accounts, and indicators as the attack unfolds.
- **Tasks** — assign work to team members with owners and due dates.
- **Notes & comments** — document findings as you go, visible to the whole team.
- **Report generation** — render Word, Excel/Calc, Writer, and Impress templates
  (`.docx`, `.ods`, `.odt`, `.odp`) from case data; bring your own corporate template.
- **Evidence processing** — run [Hayabusa](https://github.com/Yamato-Security/hayabusa)
  (EVTX triage), [Zircolite](https://github.com/wagga40/Zircolite) (EVTX Sigma
  detection), [Chainsaw](https://github.com/WithSecureLabs/chainsaw) (EVTX Sigma
  and native-rule hunting), [Plaso](https://github.com/log2timeline/plaso)
  (super-timelines), and [Dissect](https://github.com/fox-it/dissect) (disk & VM
  image triage) against uploaded evidence as background jobs.
- **Indicator enrichment** — look up hashes, IPs, and domains against
  [VirusTotal](https://www.virustotal.com/), [AbuseIPDB](https://www.abuseipdb.com/),
  and [Hybrid Analysis](https://www.hybrid-analysis.com/) directly from an indicator.
- **Timesketch integration** — upload timelines to
  [Timesketch](https://github.com/google/timesketch) or import events back for
  analysis.
- **Hooks** — trigger automations when records are created or updated,
  with conditions written as [expr](https://expr-lang.org/) expressions.
- **MCP server** — let AI agents read, create and update case data over an
  authenticated HTTP endpoint, with exactly the permissions of the user.
- **Authentication** — local users or any OIDC provider (tested with
  Azure AD), with optional auto-provisioning.

## Getting Started

### Prerequisites

- Docker

### Installation

1. Configure the environment:

   ```sh
   curl -o dagobert.env https://raw.githubusercontent.com/sprungknoedl/dagobert/main/dagobert.env.example
   $EDITOR dagobert.env
   ```

2. Start the container:

   ```sh
   docker run -d --name dagobert --restart unless-stopped \
     --env-file dagobert.env -v data:/home/dagobert/data -p 8080:8080 \
     sprungknoedl/dagobert
   ```

   On first run the (empty) data volume is bootstrapped automatically: the
   database is created and migrated, and the MITRE ATT&CK data is already
   bundled in the image. No separate migration step is needed.

4. Create the first user:

   ```sh
   docker exec -it dagobert dagobert create-user <USERNAME>
   ```

   You will be prompted for a password. This can be run at any time, including
   against a running server.

Dagobert is now available at <http://localhost:8080>.

> [!NOTE]
> The automatic bootstrap only happens on a fresh, empty volume. After pulling a
> newer image, apply any pending database migrations explicitly with
> `docker run --rm --env-file dagobert.env -v data:/home/dagobert/data
> sprungknoedl/dagobert update` (the server refuses to start against an
> out-of-date schema rather than migrating your case data silently). The same
> command also refreshes the MITRE data when a release bumps it. Then recreate
> the running container with the new image.

The published `sprungknoedl/dagobert` image bundles Plaso, Hayabusa, Dissect,
Zircolite, and Chainsaw, so evidence processing works out of the box. Jobs run
in-process, with the tool commands configured via the `MODULE_*` environment
variables — the image presets these to the bundled tools, so leave them unset
in `dagobert.env` unless you want to override them. The Timesketch importer is
built into the app itself and configured solely via the `TIMESKETCH_*`
variables.

> [!WARNING]
> Do not expose Dagobert directly to the internet. Always deploy it behind an
> HTTPS reverse proxy (nginx, Apache, traefik, caddy, ...) and restrict access
> to your team.

## Configuration

All runtime configuration is done through environment variables — see
`dagobert.env.example` for an annotated starting point and the
[Configuration reference](docs/Configuration.md) for the complete list.
For how evidence is processed and how to supply the Hayabusa and Plaso tools,
see [Evidence Processing](docs/Evidence%20Processing.md).

### MCP access

Dagobert serves an [MCP](https://modelcontextprotocol.io/) endpoint at `/mcp`.
Open the profile menu at the bottom of the sidebar, choose *MCP Keys* and create
a key. The key acts with your permissions: an agent using it can read and, if
you can, create and update records of your cases. Keys of Administrators and
Case Managers can also create cases. See the [API guide](docs/API.md#mcp) for the list of tools. Then
point an MCP client at the endpoint. For Claude Code:

```sh
claude mcp add --transport http dagobert https://<dagobert>/mcp --header "X-API-Key: <API KEY>"
```

## Development

You need Go 1.26+. TailwindCSS is built with the standalone CLI — `make
build-web` downloads the pinned binary and daisyUI plugin files automatically, no Node.js required.

```sh
make build   # build CSS + templ templates + Go binary
make run     # dev server with hot reload (air)
make check   # templ generate + build + vet + test + gofmt — run before committing
```

To run the binary directly against a fresh checkout:

```sh
make                          # build the binary
./dagobert update             # create + migrate the database, download MITRE data
./dagobert create-user <NAME> # create the first (Administrator) user
./dagobert server             # start the web server on :8080
```

`dagobert update` is the canonical "bring this instance current" command: it
creates the database if missing, applies pending migrations, and downloads or
refreshes the MITRE ATT&CK data. It is idempotent — re-run it after pulling a
new build to apply any new migrations and data.

HTML templates are [templ](https://templ.guide/) files in `internal/views/`;
run `go tool templ generate` (included in `make build-go` and `make check`)
after editing them. Database migrations are plain SQL files in
`internal/model/migrations/`, applied with `dagobert update`.

## Contributing

Contributions of any kind — code, documentation, design, bug reports — are
welcome. See [CONTRIBUTING.md](CONTRIBUTING.md) for how to get started.

## License

Dagobert is released under the [MIT License](LICENSE).
