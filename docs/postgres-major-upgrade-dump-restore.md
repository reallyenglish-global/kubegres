# PostgreSQL major upgrade: isolated dump/restore rehearsal

The [standalone recipe](../examples/major-upgrade/dump-restore.sh) copies **one
named application database** between two explicitly identified, disposable
PostgreSQL primaries. It is not a production runbook or a controller hook. Do
not use production endpoints, data, credentials, storage, or application
routing. Provision both clusters independently on a restricted network with
no application or scheduler traffic. Use direct primary endpoints with stable
DNS, not a pooler, proxy, read replica, or moving service alias. The script
checks the server major and primary/read-write session state; it cannot prove
storage separation or network isolation. Probes, dump, and restore (including
its reconnect) use separate TLS-authenticated sessions. A hostname check is
not a cluster identity check. Independently verify that each name routes to
its intended primary and keep that routing stable throughout the run.
`--isolated` attests to those external controls; it does not set them up.

## Real disposable integration test

```sh
make test-major-upgrade-dump-restore
# Without the build toolchain:
bash tests/major_upgrade_dump_restore.sh
```

This opt-in test needs Bash, OpenSSL, and access to the local Linux Docker
socket. It uses digest-pinned official PostgreSQL 17 and 18 images (the latter
also provides the clients), an internal disposable network, no published
ports, synthetic rows, independent test TLS certificates, and throwaway
credentials. It checks default behavior, rejection before writes (including
wrong CA and hostname), row/identity/large-object restore, omission of logical
replication definitions, and cancellation of a blocked real dump and an
in-progress restore by signaling only the script PID. It also verifies that a
retry refuses the partial target. It removes its containers, volumes, network,
and temporary files on exit, but keeps the cached images. The existing
`make test-fast` checks both scripts' Bash syntax;
the Docker rehearsal is not a hosted CI lane.

## Running against your own disposable primaries

Use Bash and `psql`, `pg_dump`, and `pg_restore` from the **target major** on a
trusted `PATH` (target 17 or newer, strictly newer than source; 17 → 18 is the
tested pair). `postgres` must be a connectable maintenance database on the
target. The application database name is the same on both servers; the target
name must **not exist**, even if a pre-created database would be empty. Use
lower-case ASCII database and role identifiers, and single literal DNS
hostnames. A trustworthy backup and adequate secure scratch, target, and WAL
capacity are prerequisites outside the script.

Use separate owner-readable `0600` libpq password files outside the
checkout. Use exact `host:port:database:user:password` entries, following
[libpq password-file escaping rules](https://www.postgresql.org/docs/18/libpq-pgpass.html).
The source file needs the application database entry; the target file needs
entries for **both** `postgres` and the application database (restore
reconnects after creation). The recipe requires SCRAM password authentication.
Use a dedicated source login with `CONNECT` and sufficient read access to all
dumped objects, including sequences and large objects. Row-level security can
require a role allowed to bypass it to take a complete dump. Use a dedicated,
approved restore login with `CREATEDB` and rights to recreate the archived
objects and compatible database attributes; special extensions or object
types may require extra privileges. Determine these rights on disposable data,
not by granting broad privileges on a shared server.

Provide the absolute CA bundle path for each endpoint and issue server
certificates matching the named hosts. Both connections use `verify-full`:
libpq verifies the server chain and hostname. No ambient libpq settings,
service files, or `PGPASSWORD` are passed to the clients. This reference uses
server-authenticated TLS with password authentication, not client certificates.
Keep credentials in mounted files, not command arguments or shell traces;
only non-secret paths are arguments. Use private storage for these files and
for the temporary dump (`TMPDIR` if needed).

```bash
# Use disposable hostnames and your actual file paths (no passwords here).
args=(
  pg-source.lab.example 5432 17 dump_reader /run/upgrade/source.pgpass /run/upgrade/source-ca.pem
  pg-target.lab.example 5432 18 restore_owner /run/upgrade/target.pgpass /run/upgrade/target-ca.pem
  rehearsal_db
)
bash examples/major-upgrade/dump-restore.sh --isolated "${args[@]}"
# After reviewing those same endpoints and authorizing this disposable write:
bash examples/major-upgrade/dump-restore.sh --isolated --restore "${args[@]}"
```

Default mode issues only SQL probes; it does not dump or restore. Restore mode
writes a private custom-format archive and waits for `pg_dump` to succeed and
its archive table of contents to be readable. It then rechecks target absence
and uses `pg_restore --create --exit-on-error`. There is no overwrite, drop,
`--clean`, or restore into an existing database. A create-name collision fails
rather than adopting the competing database. The archive and directory are
removed on ordinary exit; after a hard kill or host failure, check the private
scratch location for remnants. Treat archives and client diagnostics as
sensitive; never upload them as public evidence.

During dump, archive listing, or restore, `TERM` or `INT` received by the
script stops the active local client: it sends `TERM` to that client alone,
allows one second before escalating to `KILL` if needed, and waits for the
client before removing scratch. The script exits 143 for `TERM` or 130 for
`INT`. This is not a database rollback or a guarantee of server-side query
cancellation: statements already submitted may still finish, and completed
writes are not undone. `--create` is not an atomic transaction covering the
whole restore. Keep a failed or interrupted target isolated, investigate, and
qualify a fresh target before any new attempt. Do not retry against a partial
database or assume a missing success message proves no mutation. Use only
trusted source data and schema: restores can execute code defined on the
source; the script does not sandbox it.

## Consistency and validation boundaries

- For a final authoritative offline copy, fence **all** source writers and
  drain in-flight write transactions **before** taking the final dump; hold
  the fence through validation and any separately approved switch. A rehearsal
  can use quiescent synthetic data, but this recipe cannot certify a production
  fence. A dump snapshot does not replay later writes or establish a coherent
  recovery point across databases. There is no production source or cutover
  automation here.
- Cluster globals (roles, memberships and tablespace definitions) are not
  migrated. Ownership, grants and tablespace placement are not preserved by
  these flags. Prepare referenced roles and compatible extensions on the target
  separately; e.g., RLS policies can reference missing roles even with
  `--no-owner`. Check collation/locale and extension compatibility, explicit
  role permissions and default privileges before downstream use.
- The archive includes supported large-object contents and sequence values;
  ordinary identity/owned-sequence dependencies are copied, but original
  role ownership and ACLs are not. Inventory and validate large-object IDs,
  contents, access, references, and application-specific sequence ownership,
  sequence state and next values. Publications and subscriptions are excluded;
  replication slots and live replication state are not migrated. Inspect other
  extension or foreign-server definitions for outbound effects.
- A successful restore is not acceptance. Check data and schema invariants,
  extensions, grants, application behavior on an isolated endpoint, and fresh
  backup/restore and archive readiness. The controller still runs **preflight
  only**. A later controller slice must bind a reviewed plan and actual source
  and target identities, qualify isolation and the writer fence, durably claim
  and observe bounded copy execution, and gate validation on verified evidence
  before separately approved cutover. None of those actions is enabled here.
