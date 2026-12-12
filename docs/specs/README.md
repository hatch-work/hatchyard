# Design specs

These are the design specs written while Hatchyard was being built. Each file
is dated by its name (`YYYY-MM-DD-<topic>.md`), and later specs build on
earlier ones. They record the choices made, why, and what was left open.

The code is the source of truth. Where a spec and the code differ, the code is
right and the spec shows what was planned at the time. The guides in
[docs/](..) describe how Hatchyard works today.

| Spec | Topic |
|---|---|
| [2026-12-02-hatchyard-design.md](2026-12-02-hatchyard-design.md) | The CLI, the gateway, bundles and the manifest |
| [2026-12-04-hatchyard-console-design.md](2026-12-04-hatchyard-console-design.md) | The hosted console, the installer agent and ordering servers |
| [2026-12-04-hatchyard-engine.md](2026-12-04-hatchyard-engine.md) | Recipes, the credential vault and the deploy engine |
| [2026-12-04-hatchyard-templates.md](2026-12-04-hatchyard-templates.md) | Stack templates and the docker-compose importer |
| [2026-12-05-hatchyard-backups.md](2026-12-05-hatchyard-backups.md) | Backups, restore and moving a stack |
| [2026-12-08-hatchyard-catalog.md](2026-12-08-hatchyard-catalog.md) | The catalog: listing fields, the signed Community index, import from GitHub, updates |
| [2026-12-11-hatchyard-keep-disk.md](2026-12-11-hatchyard-keep-disk.md) | Keep the data disk while the server goes away: the setup record, park and restore |
| [2026-12-12-docker-edition.md](2026-12-12-docker-edition.md) | The Docker edition for self-hosting: one box, the same recipes rendered to containers |
