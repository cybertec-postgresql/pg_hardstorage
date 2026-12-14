---
title: Envelope encryption
description: How pg_hardstorage wraps shared data keys, encrypts chunks, and rotates key-encryption keys.
tags:
  - encryption
  - kms
  - keys
  - compliance
---

# Envelope encryption

A key-encryption key (KEK) wraps a 256-bit data encryption key (DEK).
pg_hardstorage stores wrapped DEKs in backup and WAL manifests and in the
repository’s shared-key record. A KEK can be a local keyring key or a key
managed by a configured KMS provider.

Backups and WAL segments in the same repository that use the same KEK
reference share a DEK. This lets a restore decrypt chunks reused through
deduplication when they were written by an earlier backup or WAL stream.
When creating the first DEK for a KEK reference, the writer uses an atomic
create to converge with other writers on the same key.

## Chunk encryption

pg_hardstorage encrypts chunks with AES-256-GCM using the DEK and generates
a fresh random 96-bit nonce each time it encrypts a chunk. The nonce lives
in the chunk envelope alongside the encryption and compression identifiers.
The manifest records the scheme as `aes-256-gcm`. The FIPS build uses the
same cipher.

The encryption-aware chunk envelope has this layout:

```text
[1B version][1B compression-algo][1B encryption-algo][12B nonce][payload]
```

Version `0x01` is the legacy compression-only envelope. Version `0x02`
identifies the encryption-aware envelope.

## KEK scope and destruction

Choose the repository and KEK scope together. A local keyring KEK can be
shared by multiple deployments, so destroying it affects every backup
and WAL stream that depends on it. Use `pg_hardstorage kms shred --repo
<url> --dry-run` to see the backup manifests associated with the resolved
local key before requesting approval. The operation requires an approved
request, the literal keyring directory, and `--yes`.

Destroy a provider-managed key through its provider’s key lifecycle
controls. Account for all copies of the key and all data that depends on
it when evaluating the effect of destruction.

## KEK rotation flow

`pg_hardstorage kms rotate --repo <url> --old-kek-ref <old>
--new-kek-ref <new> --old-kek-file <old-bytes> --new-kek-file
<new-bytes> --apply` walks every manifest in the repo wrapped
under the old KEK ref (omit `--apply` for a dry-run preview):

```mermaid
sequenceDiagram
    participant Op as Operator
    participant Agent as Agent
    participant Old as Old KMS key
    participant New as New KMS key
    participant Repo as Repository

    Op->>Agent: kms rotate --old-kek-ref <old> --new-kek-ref <new>
    Agent->>Repo: List manifests using the old KEK
    loop Per manifest
        Agent->>Repo: Get manifest
        Agent->>Old: Unwrap BDEK
        Old-->>Agent: BDEK (cleartext, in agent memory)
        Agent->>New: Wrap BDEK
        New-->>Agent: New wrapped BDEK
        Agent->>Repo: Atomically rewrite manifest (RenameIfNotExists)
        Agent->>Repo: Append audit event kms.rotate.manifest
    end
    Agent->>Repo: Append audit event kms.rotate.completed
    Note over Old: Operator controls when to retire the old key
```

The DEK stays the same during rotation, so chunk ciphertext stays unchanged.
The command updates wrapped keys in the backup and WAL manifests and
reconciles the repository’s shared-key record. Keep the old KEK available
until the rotation has finished and any readers using the old wrapping
have drained.

`pg_hardstorage repair attestation <deployment> <backup-id>` exists for the
adjacent case — re-signing a manifest whose Ed25519 signature no
longer validates after a rotation that also rotated the
attestation key.  See the architecture tour for the full repair
toolkit.

---

## What encryption protects

Encryption protects chunk contents from a reader who can access the
repository but lacks the key material. A principal that can unwrap the
DEK and read the chunks can decrypt them. A compromised agent can also
access the cleartext DEK while it is in memory. Configure key access and
repository access independently.

The full threat model for the system as a whole is in
[threat-model.md](threat-model.md).

---

## Further reading

- [TDE awareness](tde-awareness.md) — orthogonal layer for source
  PG with Transparent Data Encryption (CYBERTEC PGEE, pg_tde,
  EDB TDE).  Envelope encryption protects bytes-at-rest in the
  REPO; TDE protects bytes-at-rest on the SOURCE PG's disks.  They
  stack cleanly for defence in depth (a backup can have both
  layers active simultaneously).
- [Audit chain](audit-chain.md) — audit events for rotation and key destruction.
- [Architecture tour: encryption + compliance](architecture-tour.md#3-cas-chunk-store)
  — where chunk envelopes live in the larger architecture.
- [Threat model](threat-model.md) — the attacker capabilities the
  envelope is sized against.
- [Compliance index](../compliance/index.md) — control-mapping
  pages that cite this design.
