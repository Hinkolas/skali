# skali cluster migrate-registry

<!-- GENERATED COMMAND REFERENCE: edit command help and run go generate ./cmd/skali. -->

Read with `skali skill read cli cluster migrate-registry`.
[CLI overview](../../cli.md). [Workflow guide](../workflows/cluster.md): `skali skill read cli workflows cluster`.

```text
skali cluster migrate-registry [flags]
```

Use --check on a controller to estimate capacity without starting migration. Run the migration on the installation server. Pauses writes and discards unfinished uploads from the copy. Retry the same command after interruption. Before commit, --abort restores filesystem writes. Back up the registry first. Skali automatically deletes the original volume after 24 hours if S3 checks pass.

| Flag | Type | Default | Meaning |
| --- | --- | --- | --- |
| `--abort` | `bool` | `false` | Restore the original registry before S3 commit |
| `--check` | `bool` | `false` | Check filesystem registry size and live S3 capacity on a controller without starting migration |
| `--help`, `-h` | `bool` | `false` | help for migrate-registry |
| `--hostd-bin` | `string` | `""` | Linux skali-hostd binary to install on managed nodes (source installs) (inherited) |
| `--image-tar` | `string` | `""` | docker-save tar of the skalid image, imported into the node during init (source installs) (inherited) |
| `--retire-source` | `bool` | `false` | Request deletion of the original registry volume now, subject to the same safety checks |
| `--verbose` | `bool` | `false` | show every recorded detail under live steps (TLS issuance fields, health snapshots) and dev proxy relay diagnostics (inherited) |
| `--yes` | `bool` | `false` | Confirm the requested action |

Mutually exclusive: `--check`, `--abort`, `--retire-source`.

Mutually exclusive: `--check`, `--yes`.
