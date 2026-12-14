**English** | [Русский](vaultmirror-adr.ru.md)

# ADR: VaultMirror owns the index; sberdisk-bridge stays a transport

Status: proposed (Issue #8). Date: 2026-12-14.
Scope: where the persistent checksum index, change detection and per-cloud
sync state live, and what (if anything) must change in sberdisk-bridge.

## Decision

Build a separate orchestrator, **VaultMirror**, that owns:

- the persistent local index (SQLite);
- hashing and change detection on the HDD;
- per-cloud sync state and journals;
- planning (what to upload / move to backup / verify);
- mass-deletion and mass-overwrite guards;
- version-history layout inside each cloud;
- integrity scrubbing;
- crash recovery and resume.

**sberdisk-bridge remains only a transport**: rclone-sberdisk (backend +
crypt) invoked by VaultMirror through standard rclone commands. No index, no
hashing policy and no orchestration move into the backend. This is
Alternative B below; alternatives are considered and rejected with reasons.

## Why plain rclone sync modes are not enough (Alternative C, rejected)

Measured on the fake service (2026-12-14 matrix):

- sync --update + use_upload_time: preserved-mtime edit **missed** (incl. size
  changes); unchanged file skipped.
- plain sync + use_upload_time: preserved-mtime edit caught; unchanged file
  **re-uploaded every run**.
- --ignore-times: caught; re-uploaded every run.
- --checksum: missed (size-only fallback, no hashes anywhere).

No rclone flag combination gives both HDD-is-truth and cheap no-ops without
a hash recorded somewhere, and the service provides none. A local index is
therefore required; the only question was where it lives.

## Alternatives considered

### A. Index inside the sberdisk-bridge backend — rejected

Store hashes in object metadata or a sidecar manifest maintained by the
backend; report real content hashes to rclone (Hashes / Object.Hash).

Pros: rclone check/--checksum would work natively; single component.
Cons: the manifest is cloud-specific, but the backend is a generic rclone
filesystem also used under crypt on other remotes; a second cloud with a
different backend would need a second implementation for consistency; the
backend would need crash-atomic multi-object transactions it does not have;
and the service has no confirmed metadata API, so this likely means an extra
manifest object per directory — a new protocol to design, sync and garbage
collect inside the backend. Wrong layer, duplicated per backend, hardest to
make atomic. Rejected.

### B. VaultMirror orchestrator + rclone as transport — recommended

VaultMirror plans from (local index) vs (remote listing) and executes with
stock rclone commands:

- forced, mtime-independent upload of selected files:
  rclone copy SRC DST --ignore-times --files-from changed.txt
  --backup-dir backup-prefix/run-id
  (--ignore-times transfers listed files unconditionally; --files-from bounds
  the set; --backup-dir moves overwritten remote objects server-side);
- single-file upload/rename: rclone copyto;
- deletions: rclone move of the remote object into backup/run-id/...
  (server-side when the name is unchanged; implemented by this backend);
- remote listing: rclone lsjson --recursive (path, size, upload time, id;
  hashes are empty and VaultMirror must not depend on them);
- verify/scrub download: rclone copy/cat streamed into a local hasher
  (no SSD spool for known-size files; see streaming evidence).

Pros: one index logic for every cloud; rclone keeps doing transport,
retries, crypt and server-side moves; backend stays small and upstreamable;
per-cloud state is explicit. Cons: VaultMirror is a new program; changed
files are read twice (hash pass, then rclone upload) unless later optimised.

### C. rclone sync modes only — rejected

See table above: either misses preserved-mtime changes or re-uploads the
world. The backup-sync recent-pass wrapper narrows but does not close the
hole.

### D. Server-side hashes or metadata in SberDisk — rejected for now

Not available: the service returns no checksums and no confirmed metadata
API (docs/api.md). Designing on an unconfirmed API violates the project rule
observe live first. Revisit only after live observation.

## VaultMirror design sketch (not implemented)

### Index (SQLite, WAL, single writer)

- files(path PK, size, mtime_ns, ctime_ns, inode, dev, hash, state) — hash is
  SHA-256 or BLAKE3 from standard libraries; an integrity hash, not
  encryption (no custom crypto).
- clouds(id PK, name, remote, crypt_remote, backup_prefix).
- cloud_files(cloud_id, path, remote_size, remote_id, upload_time, status),
  status in (ok, missing, drift, extra) — independent per cloud.
- journal(id, cloud_id, op, path, phase, payload, updated_at) with phases
  prepared -> sent -> verified.
- An index/cloud row is committed only after the remote listing verifies
  the expected ciphertext size for that path. A crash between upload and
  commit leaves a prepared/sent journal row; the next run reconciles it
  against the remote listing instead of trusting either side blindly.

### Transferred is not verified

Two different claims must never be merged into one synced flag:

- **transferred**: the remote listing shows an object at the expected path
  with the expected ciphertext size (and, when available, the expected id).
  This proves presence and size only. Presence + size is **not** proof of
  integrity: a size-preserving corruption, a bit-flip, or a wrong object of
  the same size all satisfy it.
- **verified**: the object was downloaded (streamed) and its content hash
  equals the index hash recorded at upload time. Only this proves content.

Lifecycle per (cloud, path): discovered -> hashed -> transferred -> verified.
Verified expires: after the scrub interval the row drops back to transferred
until a re-scrub (sampled or full) re-verifies it. Reports and the
mass-deletion guard must use transferred for existence questions and verified
only for integrity claims; never report a tree as verified from listing data.

Crash between the cloud operation and the SQLite commit (the journal window):

1. On startup, every journal row in prepared or sent is reconciled before any
   new planning: list the remote path; compare size (and id when known) with
   the journal payload.
2. Size matches -> the transfer happened; mark transferred, commit it, and
   schedule a scrub hash before anyone claims verified.
3. Size differs or object missing -> the transfer did not stick (or was
   externally changed): mark drift/missing, quarantine if something else is
   there, and re-upload from the HDD (HDD is truth).
4. Never resolve the window by trusting the journal alone or the listing
   alone; the download-hash in step 2/3 is the arbiter for content.

Limits of the metadata fast path: (size, mtime, ctime, inode) unchanged is
strong on APFS/HFS+ for user-level tools, but it is not a proof: raw device
writes, mounting the volume under another OS or filesystem driver, filesystem
repair renumbering inodes, or exFAT (no ctime/inode, 2 s mtime) all break the
assumption. Therefore the fast path may only justify skipping an upload;
it may never justify skipping scrub forever. A periodic full scrub (every
object downloaded and hashed) is mandatory for any verified claim about the
whole tree; sampled scrubs bound detection time, they do not eliminate it.
### Change detection on the HDD

1. Fingerprint = (size, mtime, ctime, inode, dev). If it matches the index
   and the remote listing matches cloud_files, skip — no file read.
2. Fingerprint changed -> stream-hash the file (read-only). Hash equal to
   the index -> update fingerprint only, no upload (covers touch and
   metadata-only restores with identical content).
3. Hash differs or file is new -> upload list for every cloud whose recorded
   hash differs or whose remote object is missing.
4. Mutation guard: stat before and after hashing, and again after upload.
   If size/mtime/ctime changed during either window, do not commit the
   index entry; mark dirty for the next run. (rclone reads the file again
   during upload; a torn read can only cause a redundant re-upload next
   run, never a false synced.)

Filesystem variance: APFS (ns timestamps, ctime, stable file IDs) and HFS+
(ctime, 1 s mtime) support the fast path. exFAT has no reliable ctime/inode
and 2 s mtime granularity — there the fingerprint is weak, so VaultMirror
must hash by default (sequential HDD read). The planner must know the source
filesystem type; never silently assume APFS.

### Planning per cloud (HDD is truth)

Compare three sets per cloud: index, HDD scan, remote listing (lsjson).

- On HDD, hash differs from cloud -> forced upload (copy --ignore-times
  --files-from, with --backup-dir).
- On HDD, missing remotely -> upload.
- In index/cloud, absent on HDD -> move remote object to
  backup/run-id/... (never hard-delete in the same step), then drop the
  cloud row. Count deletions/overwrites first: exceeding the budget
  (absolute or percent) aborts before any mutation unless explicitly
  overridden (mass-deletion / mass-overwrite guard).
- Extra remote objects (remote-only, e.g. created outside VaultMirror):
  drift. Default: move to quarantine/run-id/... and report; never silently
  delete, never adopt without a hash check. If the same path exists on the
  HDD, HDD wins after the drifted copy is quarantined.
- Remote size differs from cloud_files.remote_size for the same path
  (cloud object changed externally): drift — download-stream-hash it,
  quarantine it, then upload the HDD version. Upload-time-only changes are
  not drift: this backend hides recently trashed/moved ids for about
  2 minutes, so a just-mutated missing listing entry must be re-checked
  before declaring loss.
- Clouds are independent: one cloud offline or with an expired session
  leaves its journal rows prepared while others proceed. The shared files
  table holds plaintext hashes; cloud_files commits are per cloud, so synced
  is always per cloud.

### Integrity scrub

No server hashes exist, so content integrity = download + hash vs index.
Schedule sampled scrubs (e.g. 1% weekly, full monthly): stream the download
through the hasher without spooling where possible and compare.
rclone check --download still relies on hashes for comparison; with
hash.None it cannot prove content, so VaultMirror does its own streamed
comparison. Scrub detects size-preserving corruption that check passes.

### Index loss / corruption

- Keep SQLite (WAL) on the internal SSD, mode 0600, backed up locally;
  optionally store an encrypted manifest copy inside the crypt remote under
  a prefix excluded from planning (vaultmirror/), so the index survives
  losing the Mac. A manifest inside the mirror tree must be excluded or the
  planner would treat it as user data or drift.
- Rebuild with no index: download-hash the cloud or re-upload everything
  with --ignore-times. Both are expensive; there is no cheap rebuild
  because the service has no hashes. Document this cost; protect the index.
- Run SQLite integrity check on startup; a corrupt DB is quarantined and
  rebuilt from the manifest copy if present, never silently trusted.

### What is not duplicated from rclone

Transport, retries, rate limiting, crypt, server-side move/copy and listing
pagination stay in rclone/backend. VaultMirror adds only persistent state,
hashing/policy, planning, guards, journaling and scrub scheduling — the
parts rclone cannot do without server hashes.

## Required changes in sberdisk-bridge (transport prerequisites)

Minimal, in priority order:

1. Keep use_upload_time opt-in and document that VaultMirror mode does not
   need it (decisions come from index + listing sizes). Classic sync
   --update users keep current behaviour.
2. Cookie injection for arbitrary remote names — done in this fork
   (RCLONE_SBERDISK_COOKIE_REMOTE); upstream it as docs/wrapper convention.
3. List page size: configurable via list_page_size (default 100, the observed value).
   A live probe (2026-12-14, 1012-object tree) at page sizes 100/500/1000/2
   returned correct counts at every size (6s/6s/7s/131s, limiter-bound at tiny
   pages); honouring cnt>100 vs cap-at-100 with client continuation could not
   be distinguished with at most 100 entries per directory. Keep default 100.
4. 429 / abuse-403 classification and bounded retry (issue #7, implemented in this fork): VaultMirror
   needs predictable failure so a rate-limited cloud is marked failed for
   this run instead of being retried blindly.
5. Rename-failure fault-injection test (issue #5, implemented in this fork): prove the overwrite
   window end state; under VaultMirror the old object sits in backup/run-id,
   so the test asserts recoverability via the backup path.
6. Keep returning hash.None honestly (already the case). Never fabricate
   hashes from sizes.
7. No trash list/restore API is required if VaultMirror always uses
   --backup-dir/moves; adding it later is optional defence-in-depth.

Explicitly not required in the backend: index storage, hashing, planning,
SQLite, scrub logic, cross-cloud state. Those belong to VaultMirror.

## Consequences

- Issue #8 is resolved architecturally (Option B), not by backend code.
  Implementation moves to the VaultMirror project; this repo keeps only the
  transport prerequisites above.
- Until VaultMirror exists, production posture stays as in the audits:
  supervised pilot only, --backup-dir mandatory, cookie in Keychain,
  preserved-mtime blind spot documented.
- The live SberDisk matrix is still pending a valid full Cookie header
  (see live-matrix-2026-12-14 addendum); conclusions above rest on
  fake-service evidence plus rclone source semantics, labelled as such.
