# Evaluation status

Updated 2026-12-07.

## Where things stand

- 2026-12-07: moved to upstream v0.34.10002026113000. `eval` rebuilt from the tag; the v0.31 `eval` is `eval-v31`. Nothing below is remeasured on v0.34 yet.
  - Upstream v0.34 vs ours at v0.31 (measured): upstream `perms=host` behaves like our `metadata=host` for writes, but rejects absolute and escaping guest symlinks (venv broken) and gives the guest only its primary group. Upstream create costs 4 NFS RPCs (ours 2), unlink adds 0.36 GETATTR. Upstream default-mode stat 566 ms vs host 4480 ms; phase5b shows no stale reads (append, mtime, chmod, replace all within 0.6 s), so it is not a stale cache.
  - Dropped: `hostfs-passthrough-writes` (`metadata=host`) and `hostfs-overlay-lower`. Reworked: `gvx-user-host`, `hostfs-perm-host-symlinks`, `hostfs-overlay-lower-opts`. Ported: `kvm-backend`, `kvm-auto`, `hostfs-absolute-symlinks`, `hostfs-create-lookup` (merged with upstream's info-returning create), `hostfs-sweep-names`, `hostfs-unlink-cached` (keyed on `perms=host`), `hostfs-dirent-buffer`.
  - Eval scripts use `perms=host` with `--user=host --umask host` for the patched runs.
  - v0.34 remeasured at 4ff36b09 (measured):
    - phase1b: `--user=host` gives the full supplementary group list (upstream: primary only); `perms=host,symlinks=host` creates absolute and relative links verbatim, venv works (upstream and R2nosym: EACCES). Files 664, dirs 2775 with the setgid group, no `.gvx_meta`. chgrp/chown, git and RO probe as at v0.31.
    - phase5c (N=1000): patched create and create_excl CREATE + SETATTR (2 RPCs), unlink REMOVE only. The `gvx-up` rows were empty: phase5c has no `gvx-up` case (gvx = our build with defaults).
    - phase5 (NFSv3, medians of 3, ms):

      | test | host | gvx-up | gvx-up-perms | patched systrap | patched KVM |
      | :-- | --: | --: | --: | --: | --: |
      | meta_create (10k) | 19244 | 29578 | 29889 | 19724 | 20071 |
      | meta_stat | 4406 | 1397 | 4904 | 4785 | 5346 |
      | meta_scandir | 276 | 75 | 304 | 333 | 502 |
      | meta_unlink | 15403 | 19709 | 21396 | 16260 | 16840 |
      | walk_lstat warm | 140 | 551 | 483 | 459 | 887 |
      | go_build_cold | 2455 | 6302 | 6293 | 6404 | 4738 |
      | seq read/write | 113/106 MB/s | same | same | same | same |

      - Create and unlink about 1.0x the host with our patches (upstream 1.3x to 1.5x, with or without `perms=host`).
      - Upstream default-mode stat and scandir beat the host 3x; every `perms=host` run loses that and lands near host speed (inference: permission checks go back to the host).
      - KVM: cold go build 1.9x vs systrap 2.6x, but warm walk, stat and scandir slower than systrap (inference: each Sentry host syscall costs a VM exit). `--backend=auto` is not a clear win for metadata-heavy work.
      - `.gvx_meta` leftovers listed after every runtime come from the shared WD and the gvx-up run (inference; phase1b shows none from patched runs).
    - phase6: patched overlay with `symlinks=host,perms=host` shows all 37 link-farm entries (upstream 15), absolute links read and follow; fixture checks all pass. Create and remove in the root-owned 2755 link-farm dir get EACCES, correct under host permissions. Upstream rejects `perms=` on an overlay. Host unchanged in every case. Rerun at 8617c1bd (STATF regular files only): link-farm `read_owned` ok in every case (file `root:<group> 660`; guest names the group `UNKNOWN`). Open question: with `perms=host` on the lower, host permissions also gate writes that would land in the overlay upper (inference from the EACCES).

- `kvm-backend` (60b1881): `--backend=kvm` on Linux. Built and measured on the test host; works.
- `eval`: upstream v0.31.10002026113000 + eval scripts + `kvm-backend` and `hostfs-absolute-symlinks` merged.
- `hostfs-absolute-symlinks` (0eab901): `--mount ...,symlinks=host`. Unit tests pass on macOS and the test host. Spec section 8.1 e2e test not written yet.
- `eval/phase5c-mountstats.sh` (measured at ec7bcdac, KVM, N=1000, 3 reps, identical each rep): NFS RPCs per file.
  - host `O_CREAT`: LOOKUP 1 + CREATE 1. host `O_CREAT|O_EXCL`: CREATE 1 + SETATTR 1. host unlink: REMOVE 1.
  - gvx create (either flag set): LOOKUP 1 + CREATE 1 + SETATTR 1 + GETATTR 1.02 = 4, not the 3 the spec modelled.
  - gvx unlink: REMOVE 1 + GETATTR 0.07-0.21 + LOOKUP 0-0.32.
  - Implication (inference): create-first (A+B) removes the LOOKUP, leaving 3 vs the host's 2. The extra GETATTR is likely the post-create `fstat` after SETATTR invalidated cached attributes; spec follow-up D moves up.
- `eval/phase2-paths.sh`: new `gvx-symhost` case mounts each top with `symlinks=host`. Measured at 1a8d26f (KVM): gvx-symhost lists 37 entries / 22 links like the host, `/proj/.../tmp` resolves, env bootstrap `rc=0` (723 ms vs host 541 ms). Unpatched gvx unchanged (0 links, EACCES). Rerun at 6795720 with one host-picked link: readlink, follow_link and follow_stat match the host (owner shows 0:0, host 96:1032, as for all unrecorded files). Every phase2 row now matches the host except `mounts_nfs` (guest has no host mount table) and owner.
- `hostfs-passthrough-writes` (0404797, 9 commits, stacked on `hostfs-absolute-symlinks`): `--mount ...,metadata=host` and `--user=host`. Implemented by a subagent from the spec; reviewed, cross-builds, macOS tests pass. Linux unit tests pass on the test host after test fixes (b116843, f5d9293).
  - phase1b at 63ba52a (KVM, measured): no `.gvx_meta` in host mode (2 in default mode). New dir `2775 user:<group>` via setgid parent (default: `2700`). `install -m 4755` gives host `755` (suid stripped; default: host `600`). chmod 600 reaches the host. chgrp to own group works; to a non-member gid and chown 0 give EPERM; chown to self ok. git status: "dubious ownership" as guest root, ok with `--user=host`. RO probe: `--user=host` reads the group-only file (0:<group> 660), `--user=1234` is denied and prints the warning.
  - Guest-created absolute or escaping links exist on the host but the guest cannot read them without `symlinks=host` (E9, and `python3 -m venv` fails on `bin/python3`). Rerun at 4984a54 with `metadata=host,symlinks=host`: E9 links readable, `python3 -m venv` works. Created modes `664`/`2775` with host umask 022 and 002 (umask fixup works). All E rows as expected; only E10 (teammate-owned file) untested.
- `hostfs-absolute-symlinks` unit tests pass on the test host (after test fix d4c7f4a).
- `kvm-auto` (f4307aa, stacked on `kvm-backend`): `--backend=auto` picks KVM on bare-metal Linux with a usable `/dev/kvm`, else systrap. Cross-builds, macOS tests pass; Linux unit tests pass on the test host (fb88d47a, `/dev/kvm` read+write ok). Measured at aadfe1f7: `rungvx run` without `--backend` prints `platform=kvm`.
- phase5 at 63ba52a (KVM, NFSv3, medians of 3, ms), `gvx-patched` = `--user=host` + `symlinks=host,metadata=host` on both mounts:

  | test | host | gvx | gvx-patched |
  | :-- | --: | --: | --: |
  | meta_create (10k) | 18523 | 27998 | 28579 |
  | meta_stat | 4303 | 2222 | 5085 |
  | meta_scandir | 302 | 258 | 478 |
  | meta_unlink | 15102 | 19069 | 20432 |
  | seq_write 512 MB | 4793 | 4806 | 4811 |
  | seq_read | 4550 | 4650 | 4534 |
  | walk_lstat (warm) | 145 | 820 | 862 |
  | go_build_cold | 2416 | 4963 | 4727 |

  - Measured: patched mode costs nothing on create, unlink, sequential I/O or the Go build (within noise of default gvx). stat is 2.3x slower than default gvx and 1.2x the host; scandir 1.9x default gvx.
  - Inference: default gvx answers stat from `.gvx_meta`; `metadata=host` stats the host per call, so it pays NFS attribute revalidation like the host does.
  - The `.gvx_meta` leftover under `gvx-patched` is inherited from the `gvx` run in the same work dir (one WD per script run), not created by the patched run (inference; phase1b measured none).
- Specs written and decided, not yet implemented: `eval/specs/hostfs-absolute-symlinks.md`, `eval/specs/hostfs-create-lookup.md`, `eval/specs/hostfs-passthrough-writes.md`. Each ends with an "Owner decisions" section.

- phase5d at f371399 (KVM, N=2000, host syscalls per guest op, measured): host lstat 1.0, gvx 11.0, gvx-patched 7.3; create 2.0 / 28.7 / 25.5; unlink 1.0 / 16.6 / 13.2; walk per entry 1.7 / 6.1 / 6.0.
  - Per guest syscall that reaches the host, the KVM exit costs about 3 host calls (`ioctl` 1, `rt_sigprocmask` 1, `rt_sigreturn` 1) plus `futex` about 1. Walk host-fs calls (`statx` 1.23, `getdents64` 0.21, `openat2` 0.20) match the host's; the walk gap is the exit cost, not hostfs (inference from counts).
  - Redundant `statx`: lstat 2.9 (patched 1.95), create 3.0, unlink 3.9 (patched 2.95), against the host's 1 or 0. Default mode adds `pread64` 2 per op (`.gvx_meta`). create adds `fcntl` 3 and `fstat` 1.
  - `nanosleep` 0.5 to 8.4 per op: Go scheduler spinning (inference).
  - Earlier phase3/5: warm walk is 2.65x the host on systrap vs 5.97x on KVM, so `auto` choosing KVM may hurt file-heavy jobs.

- phase5 at f13c94b (patched, medians of 3, ms; host / kvm / systrap, measured): create 18539 / 28386 / 28447; stat 4512 / 4929 / 4684; scandir 298 / 505 / 305; unlink 14574 / 19887 / 19823; seq I/O equal; walk_lstat 145 / 846 / 503; go_build_cold 2464 / 5002 / 8122.
  - create and unlink do not depend on the backend: the cost is hostfs and NFS round trips, so the `statx` and create-lookup work targets them directly (inference).
  - systrap wins only on read-only metadata (walk 3.5x vs 5.8x, scandir 1.0x vs 1.7x); KVM wins builds by 3.1 s (2.0x vs 3.3x). Keep `auto` on KVM.

- hostfs-create-lookup at 7ea89ae9 (measured):
  - Backend calls per op (profile test): create 5.02 to 2.06 (`openChildAt` 1, `fstat` 1); unlink 4.00 to 2.02 (`lstatAt` 1, `unlinkAt` 1).
  - phase5d host calls per op, patched mode: create 25.5 to 18.5, unlink 13.2 to 11.9, lstat 7.3 (unchanged). Default mode: create 28.7 to 20.2, unlink 16.6 to 15.8.
  - phase5 quick (N=2000, 1 rep, KVM, ms; host / patched): create 3648 / 4424 (1.21x, was 1.53x); unlink 2939 / 3427 (1.17x, was 1.36x); stat 233 / 440; scandir 68 / 42; walk 5876 / 851 (cold host prime); go_build_cold 2435 / 4991.
  - Left: create `fstat` 1 and `statx` 1 per op; lstat and unlink still do about 2 `statx` where the host does 1 (patched mode); the KVM exit cost.

- Second `statx` on lstat/unlink (measured, phase5d DETAIL with stacks): not per op. Workspace open runs `sweepEphemeral` and `sweepStaleMetaTempsLocked`, each a typed listing of the mount root. NFSv3 READDIR leaves most entry types unknown (1899 of 2000), and `parseDirents` stats each unknown entry, so every sandbox start cost one NFS stat per entry of the mount root. Branch `hostfs-sweep-names` lists names only and stats just temp/ephemeral names. Guest `readdir` still uses the typed listing (next).
- `hostfs-sweep-names` at 4becf31a (measured, phase5d N=2000, patched): `statx` per op lstat 1.95 to 1.00, unlink 1.95 to 1.00, create 1.00, walk 1.23. Totals moved the other way (create 27.2, lstat 8.0, unlink 13.1), outside `statx`; likely scheduler spin noise (inference, not confirmed).

- Guest `readdir` (measured, phase5d list, N=2000, patched): 0.95 `statx` per entry, 5.1 host syscalls per entry in all (host: 0.01). The stat is needed: listing hides `hostKindOther` entries and invalid symlinks, and marks placeholders, so each entry needs its type (source, `classifyDirEntryLocked`). With warm NFS attributes these stats are local; phase5 scandir of 2000 entries was 42 ms vs 68 ms on the host. Not worth changing now (inference).

- GOMAXPROCS (measured, phase5e at a19145c0, N=2000, REPS=3, ms medians, default = 32):

  | procs | create | lstat | listdir | unlink | exec200 |
  |---|---|---|---|---|---|
  | default | 8890 | 1311 | 53 | 4665 | 372 |
  | 1 | 8487 | 2231 | 91 | 5008 | 191 |
  | 2 | 9006 | 1658 | 51 | 5060 | 248 |
  | 4 | 9325 | 2656 | 56 | 5055 | 323 |
  | 8 | 8875 | 2294 | 66 | 4924 | 388 |

  File ops are flat or worse with a cap (lstat 1.3 to 2.0x slower); only exec gets faster (1.9x at 1). No single default wins, so no code change. The scheduler cost is not the lever for file ops (inference).

- Host call budgets (measured, unit test counts, macOS and Linux): `hostfs-create-lookup` sets `syscallBudget` and `firstTouchBudget` to the measured counts. It saves 1 call on steady create, hard link and symlink, and 1 on cold rename, chmod, utimens and hard link. The upstream tag already ran 1 to 2 under several of its own budgets.

- Full phase5 at ca01f419 (measured, KVM, REPS=3, 10k files; NFS about 2x slower than earlier runs: host create 35.0 s vs 18.5 s). Ratios to the host, docker / gvx / gvx-patched: create 0.93 / 1.26 / 1.45; stat 1.06 / 1.02 / 1.12; scandir+lstat 0.92 / 4.0 / 13.5; unlink 0.95 / 1.40 / 1.41; seq write and read equal (patched read 97 vs 107 MB/s); warm walk 5.3 / 5.7 / 6.1; cold go build 1.13 / 1.94 / 1.92. Docker's warm walk is now as slow as gvx, so the walk cost is not gvx-specific.
- Patched scandir+lstat is not a regression (measured, alternating 1811e076 and ca01f419: 6.5 and 1.9 s vs 4.3 and 5.8 s). It tracks NFS latency: 1.9 to 7.1 s for 10k entries against 0.26 to 0.53 s on the host, about +0.2 to 0.6 ms per entry. Impact: `ls -l` of a 10k directory takes seconds. Likely one attribute RPC per entry where the host gets attributes in bulk from the listing (inference). Candidate patch, not low-hanging.

- NFS RPCs per file at bf9210e8 (measured, phase5c, N=1000, REPS=2). Host create: LOOKUP + CREATE; host create_excl: CREATE + SETATTR. gvx and gvx-patched create: CREATE + SETATTR + GETATTR, so create-lookup removed the LOOKUP and one GETATTR is left, from the fstat after the create (source, `finishCreateLocked`). Unlink: host REMOVE only; gvx REMOVE plus 0.3 to 0.5 GETATTR or LOOKUP. Scandir+lstat: host 0 RPCs per entry; gvx 0.17 to 0.19, patched 0.09 to 0.11 GETATTR, so the earlier one-RPC-per-entry inference was wrong and most of the 2 to 7 s is unexplained.
- `hostfs-create-lookup` now reads the new file's metadata with statx AT_STATX_DONT_SYNC (Linux), which dropped the create GETATTR (measured, phase5c at d35ff046, REPS=2): gvx and gvx-patched create are CREATE + SETATTR, 2 RPCs, the same as the host's exclusive create.

- `hostfs-unlink-cached` (stacked on `hostfs-passthrough-writes` + `hostfs-create-lookup`): in `metadata=host` mode a guest unlink looks the name up with statx AT_STATX_DONT_SYNC, measured (phase5c, N=1000, 2 reps): patched unlink is REMOVE only, 1 RPC as on the host; gvx still adds 0.05 to 0.24 GETATTR/LOOKUP. The virtual mode keeps the full lookup (it keys .gvx_meta on the link count). Widens the host file system seccomp rule for statx by one flag value.

- Cold scandir found (measured, phase5h perf context-switch stacks, N=2000): the first listing after create makes one GETATTR round trip per entry from the statx in `parseDirents`. Host-wide NFSv3 counters (phase5d NFSSTAT): host lists with 20 READDIRPLUS and 134 GETATTR; gvx-patched with 1 READDIRPLUS + 19 READDIR and 3003 GETATTR. The 64 KiB getdents buffer read the whole directory in one call, so the NFS client saw no lookups between reads and dropped READDIRPLUS (mechanism: inference). phase5c mountstats missed these RPCs; trust /proc/net/rpc/nfs and perf stacks instead.
- `hostfs-dirent-buffer`: 8 KiB getdents chunks on Linux, 64 KiB kept on macOS. Cold patched scandir 469 -> 187 to 228 us per entry, GETATTR 3003 -> about 1250, warm unchanged at about 40 (measured; buffer sweep 64/32/8/4/2 KiB: 469/277/187/182/274). Host: 36 cold, 6 warm.
- `AT_STATX_DONT_SYNC` in `parseDirents` (17573451, retested at 35587b93) makes the cold listing worse (measured): READDIRPLUS drops to 2, GETATTR 3053, 508 us per entry. Cached stats do not count as entry lookups for the NFS client, so it stops using READDIRPLUS, and the guest's lstat then pays the GETATTR (inference). Reverted; do not retry.
- Ruled out for the cold cost (measured): dirty writeback (sync), sandbox start (WARMUP), the tool mount (NO_TOOL), the startup sweep (SUBDIR). A host scandir pass clears it.
- Eval tools: `GVX_PROFILE` in cmd/rungvx (eval only); phase5d switches TRACE_FIRST, STRACE_WALL, SYNC_BEFORE, WARMUP, NO_TOOL, HOST_PASS, SUBDIR, NFSSTAT; phase5g wchan sampler; phase5h perf stacks (needs perf_event_paranoid <= 1).

- phase7 docker:dind at 2775bf63 (measured, unprivileged, host docker CLI over the forwarded socket; auto=KVM / systrap): dockerd boot 1.0 / 1.6 s (15.9 s on KVM the first time, inference: includes fetching the dind image); info overlayfs, cgroup v2; pull of the builder image 116 / 132 s into an empty volume; nested `docker run` 0.63 / 0.66 s; DNS from a nested container ok; `docker build` (one RUN) 3.6 / 3.7 s; built image runs. Not tested: inside a k8s runner pod (AppArmor and ptrace limits there, source: docs/troubleshooting.md 2.1), host `docker pull` time for comparison.

- GPU (source + prototype, measured at 551ad607): upstream gvx carries gVisor nvproxy but never registers it, so no /dev/nvidia* or CUDA in the guest. Host A5000, driver 570.211.01 (measured, nvidia-smi); nvproxy lists 570.172.08 and 570.195.03 on that branch but not 570.211.01 (source, version.go; exact match). Branch `gpu-nvproxy` (3a688e67): `--gpus=all`, `--gpu-driver-version`, `--gpu-caps`, Linux with `-tags nvproxy` (`bin/rungvx-gpu`). Pins a /dev descriptor before lockdown, Landlock device mounts with IOCTL_DEV, nvproxy seccomp rules. Driver libraries come from file mounts. phase8 tests nvidia-smi and a CUDA driver API round trip (eval/gpu/cudacheck.c) on systrap and KVM with ABI 570.195.03, and once without the override.
  - phase8 result (measured): CUDA init, 256 MB HtoD/DtoH round trip, memset and nvidia-smi all OK on systrap and KVM with ABI 570.195.03. HtoD GB/s host 18.1, systrap 8.1, KVM 16.7; DtoH (pageable) 2.0 / 0.89 / 0.62. CUDA init 125 ms host, 215 systrap, 189 KVM; whole run 0.6 s host vs about 1.5 s. Without the override gvx refuses to start with a clear error. Without `--gpus` no /dev/nvidia* in the guest. /proc/driver/nvidia absent in the guest, not needed by nvidia-smi or the check.
  - phase9 PyTorch (measured, ffe2be97, caller's NFS python env with torch 2.10 / CUDA 12.8, --user=host, ABI 570.195.03): every step OK on systrap and KVM (cuBLAS matmul, cuDNN conv, 50 training steps with loss dropping, 20k tiny launches, 256 MB pinned copies). Second run, host / KVM / systrap: import torch 1.8 / 3.3 / 5.1 s; CUDA init 148 / 268 / 413 ms; matmul 13.9 / 10.2 / 7.0 TFLOPS; train step 14.3 / 18.8 / 32.2 ms; tiny launch 4.3 / 5.5 / 5.8 us; pinned HtoD 23.3 / 23.5 / 20.0 GB/s, DtoH 23.3 / 23.6 / 24.0; whole script 6.2 / 8.9 / 14.3 s. Earlier run had the host at 7.4 TFLOPS, so single runs are noisy.
  - phase9 needs USER and LOGNAME in the guest: with --user=host the image has no passwd entry and torch's training path called getpwuid (KeyError) until they were passed.
  - Reading (inference): short timed loops include first-call kernel loads through nvproxy, so steady state is likely nearer the tiny-launch overhead (+1.2 to 1.5 us per call). KVM is the backend for GPU work. Startup (import from NFS) is the visible cost.
  - Not covered: long training runs, NCCL or multiple GPUs, managed memory on KVM.

## Next tasks, in order

0. Upstream PRs opened 2026-12-07: gfire-sigs/gvx#373 (kvm), #374 (hostfs symlinks), #375 (--user=host), #376 (NFS perf), #377 (overlay host lower + scratch, depends on #374). Follow review comments.

1. Parked: the rest of the cold scandir cost (about 5x warm, about 1250 GETATTR per 2000 new entries). Passing DT_UNKNOWN through to the guest is unlikely to help: gvx reads the host directory ahead of the guest's lstats, so the NFS client sees the same pattern (inference).
2. Hold squash and PRs until the perf items are settled; then squash test-fix commits on feature branches before upstream PRs.
3. Fast default-mode stat: explained, parked. phase5c `create_stat` at e11702e2 (measured, N=1000, 2 reps), GETATTR per stat after create in the same process: host 0, gvx-up 0.09, gvx-patched 0.71. Upstream create ends with a sync fstat (GETATTR), which leaves the NFS attribute cache valid, so its stats are free; it pays that RPC at create instead. Our create-first uses O_EXCL, which NFSv3 sends as an exclusive CREATE followed by a SETATTR (host O_EXCL does the same); after it the client cache is invalid, so the next stat pays a GETATTR (mechanism: inference). Phase5 totals, create + stat of 10k: host 23.6 s, ours 24.5 s, upstream 31.0 s. Options if it matters: a sync fstat after create (moves the RPC, no net gain unless every file is stat-ed), or a non-exclusive create when the guest did not ask for O_EXCL (needs another way to tell a new file from an existing one).
4. Default backend: decided to keep `auto` (KVM on bare metal). Use `--backend=systrap` for metadata-heavy jobs such as large tree walks.
5. `hostfs-overlay-scratch` (stacked on `hostfs-overlay-lower-opts`): `scratch` overlay option grants guest writes everywhere in the overlay (writes only reach the upper), reads keep host permissions, new files owned by the guest user. Unit tests pass on macOS. phase6 at 8c9f280d (measured): in the root-owned link farm, create and remove_link succeed (meta: EACCES), new file `<uid>:<primary gid> 664` matching guest `id`, 37 entries, host unchanged. Upstream and plain create as guest root (`0:0 644`). The link-farm dir is 755, not setgid, so the primary group is correct.

## Results so far (test host; medians; ratios vs the host, startup subtracted where noted)

| Test | Rootless Docker | gvx systrap | gvx KVM | Impact on a real job (gvx) |
| --- | --- | --- | --- | --- |
| Warm start `run true` (absolute) | 387 ms | 31 ms | 108 ms | Saves 0.3 s per run vs Docker. Matters for many short tasks. |
| Start with default networking | 515 ms | 47 ms | 121 ms | Same as above. |
| Idle memory per sandbox (PSS) | 13 MiB + 133 MiB daemons | 40 MiB | 44 MiB | Negligible on 128 GiB; no daemon. |
| CPU-only loop | 1.0x | 1.02x | 1.01x | None. Renders and sims run at host speed. |
| 2,000 fork/exec | 0.8x | 2.37x | 2.17x | About +0.9 ms per spawn (host 1.35 to 1.8 s for 2,000). 1,000 spawns: +1 s. Matters only when spawning is most of the job. |
| 500k tiny syscalls | 1.0-1.2x | 1.91x | 0.34x | About +3 us per syscall on systrap; none on KVM. |
| 3,000 runs of a small program | 0.9x | 2.11x | 1.70x | Same cause as fork/exec. |
| Cold `go build` hello world | 1.16x | 3.35x | 2.02x | Host 2.5 s; +2.5 s on KVM, +5.6 s on systrap. Real builds scale with spawns and stats (inference): the biggest visible cost. |
| Create 10k files (NFS) | 1.0x | 1.44x | 1.52x | Host 18.5 s (1.85 ms per file). Patched about 1.2x: +0.4 ms per file, +4 s per 10k. |
| Delete 10k files (NFS) | 1.0x | 1.19x | 1.28x | Host 14.6 s. Patched about 1.17x: +2.5 s per 10k. |
| stat 10k files (NFS) | 1.0x | 0.40x | 0.51x | Faster than the host. |
| Directory walk, warm | 4.3-5.5x | 2.65x | 5.97x | 17k entries: host 145 ms, gvx 0.5 to 0.85 s. About +20 to 40 us per entry: a 1M-entry scan adds 20 to 40 s. |
| Directory walk, cold | 1.1x | 1.22x | 1.37x | NFS dominates; small. |
| Sequential NFS read/write | 1.0x | 1.0x | 1.0x | None. |
| `--memory` enforced | yes | yes | yes | |
| `--cpus` enforced | no (no cpu cgroup delegation) | yes | yes | |

Impact column: absolute costs derived from the measured medians (inference for anything scaled beyond the test size). Overall: invisible for CPU-bound, streaming and short tool jobs; seconds for scripts with thousands of spawns or file creates; most visible in builds and large metadata scans.

Functional (systrap, unpatched): container root reaches files through supplementary groups in both runtimes; non-root guests fail in both (Docker: no subuid range; gvx: unrecorded files show as root:root). gvx hides absolute host symlinks, creates host files 0600/dirs 0700, keeps chmod/chown/chgrp virtual. Automounts work in gvx; rootless Docker needs `rslave`. Host-side changes visible in gvx within one 200 ms poll; 2/83 polls showed a stat size vs content mismatch.

Unexplained: warm directory walk is slow in Docker and gvx KVM; gvx stat faster than the host.

## Pitfalls

- `rungvx` without a terminal needs `</dev/null` stdin, or it stops on SIGTTIN.
- Building needs `GOSUMDB=sum.golang.org` (the toolchain download is verified); `eval/build.sh` sets it.
- Untracked files in the checkout make the build `+dirty`; keep outputs in `eval/results/` (ignored).
- Run `eval/build.sh` after every pull before running phase scripts; the scripts refuse a missing `RUNGVX`.
- With an explicit `--backend`, rungvx prints no `platform=` line; that line appears only for `auto`.
- Macs can cross-compile (`GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...`) and run platform-neutral tests; Linux-only tests and all phase scripts run on the test host.

## eval-next retest (db888d6e: upstream main with #374/#375 merged, maintainer's #373 and #377 heads, #376, gpu-nvproxy)

Measured 2026-12-07 on the test host, RUNGVX = kvm wrapper unless noted.
- Behavior unchanged: phase0 auto picks KVM; phase1b identity/perms/umask rows match earlier (298 groups, 664/2775 setgid, no .gvx_meta, git OK with --user=host); phase2 symlinks=host matches the host on every probe; phase6 scratch on DSMS unchanged (maintainer's scratch tightening not hit); phase7 dind OK both backends (boot 1.3 s KVM, build 4.0 s); phase8 and phase9 GPU OK, within noise of earlier runs.
- phase6 up-perms: the v0.34 tag rejects perms= on an overlay (expected, #377 adds it).
- phase3 KVM: warm `run true` p50 175 ms (was 108 ms at v0.34 eval): regression, cause not yet known. fork/exec 3635 vs host 2914 ms (1.25x, was 2.17x); 500k syscalls 729 vs 1660 ms (0.44x); --cpus 2 enforced (1769 vs 979 ms).
- phase5 (gvx and gvx-patched rows are both the patched binary, virtual vs perms=host; no upstream column): create 0.99x host, unlink 1.05x, stat 1.12x, scandir 1.5x, warm walk 6.8x, cold go build 1.89x.

## Startup regression (phase3b, measured at 7345d1e6)

Warm `run true` p50: v0.34 tag systrap 49 ms; old eval systrap 49, KVM 131; maintainer's #373 head systrap 48, KVM 193; upstream main (v0.35) KVM 191; eval-next KVM 195. Systrap unchanged; KVM +60 ms from the maintainer's #373 changes. Suspect (inference): `machine_nocgo_xplat.go` sets `forceMappingEntireAddressSpace = true` (replaces the seccomp mmap trap that killed pre-lockdown helpers). Not yet confirmed.

## eval rebuilt on v0.35.10002026113000

v0.35 contains #373, #374, #375, #377. `eval` = v0.35 + harness + `pr/hostfs-nfs-perf` + `gpu-nvproxy`. Code identical to eval-next. Old eval kept as tag `eval-v34`.

## Startup regression confirmed (phase3b at f53253dc)

Warm `run true` p50, systrap / KVM: eval-v34 49 / 130 ms; eval (v0.35) 55 / 258 ms (noisy, p95 398; 193 in the earlier run); v0.35 with `forceMappingEntireAddressSpace = false` 48 / 121 ms (measured). The full address-space mapping in `pkg/sentry/platform/kvm/machine_nocgo_xplat.go` accounts for the whole KVM regression. The nomap build still ran `run true` (helper death from the seccomp mmap trap not hit in this case; not checked with exec/serve helpers).

## Upstream issues and GPU plan (2026-12-07)

- #383 posted: KVM warm startup cost of the full address-space mapping (measurements only).
- #380 maintainer requirements for GPU support: integration in `ext/extensions/nvproxy` (nvproxy and its `linux && nvproxy` tag stay in root); declarative `ExtensionLockdown` fields, no raw BPF from extensions; no silent driver substitution (explicit version, error with closest-version hint); nvproxy excluded from the default release binary; `/dev`-relative opens only when Landlock (ABI v5+) is active.
- Our proposal posted on #380 (draft `eval/pr-drafts/gpu-spi-proposal.md`): `ExtensionLockdown.HostDevices` and `DeviceFilters`, SPIVersion 2, `GVX_GPU_DRIVER_VERSION` as a per-host alternative to the flag, GPU strictly opt-in per run with `--gpus`. Waiting for the maintainer's answer.
- Branch `gpu-ext` (30e82324, pushed to fork), from v0.35: the extension (flags, env var, driver resolution with hint, host probe, AttachKernel registering nvproxy with guest device files via `Options.DeviceFileMinors`), unit tests, seams for the two nvproxy edits (audit budget 4.43% of 4.50%). Build: `go -C ext build -tags ext_nvproxy,nvproxy ./cmd/rungvx`.
- Not done on `gpu-ext`: lockdown declarations (wait for #380), so GPU runs under lockdown cannot open devices yet; the Linux-only nvproxy unit test has not run on the test host; phase8/phase9 need switching to the ext binary once lockdown lands.
- Next: on the maintainer's reply, implement the agreed `ExtensionLockdown` fields in core plus the Landlock-active check, wire them in `gpu-ext`, rerun phase8/phase9, then open a draft PR. Possible follow-up: a `rungvx gpu-check` command to test a chosen driver version.

## #376 merged (2026-12-07)

- The maintainer pushed fixes to `pr/hostfs-nfs-perf` (seccomp scoping of the cached statx, cached unlink only with `perms=host`, parent refresh on every unlink, shared dirent loop) and squash-merged it into upstream main as `6ff24a60`. `eval` has the pre-squash branch merged at `4e496c88`.
- phase5 at 4e496c88 (measured, 10k files, medians): create host 24657 ms, gvx default 23676, gvx `perms=host` 25686; unlink host 20587, default 27069 (1.31x), `perms=host` 23694 (1.15x). Host unlink alone ranged 19.8 to 24.5 s, so differences under about 15% are noise.
- phase5c at 4e496c88 (measured, N=1000, 3 reps, NFS calls per file): create CREATE + SETATTR (2, host LOOKUP + CREATE); unlink REMOVE + 0.05 to 0.22 GETATTR (parent refresh); stat after create 0.74 to 0.80 GETATTR (known, parked item 3).
- The maintainer's new test `TestUnlinkReadsCachedAttributesInPermHost/virtual` failed on the test host every run and passed in a kernel 7.0 container. Cause (measured with a diagnostic test): on kernel 6.8 ext4 `noRepeatedKeys` rejects the volume, so `.gvx_meta` keys records by path (`pathKeys=true`) though statx returns a birth time; the test assumed inode keys. Reported on #376; fixed by `58f52d98` (`!ws.pathKeys` guard). Verified on the test host at upstream main 87420c53 (3/3 pass).
- Consequence (source + measured): on this host, local ext4 workspaces key by path too, so guest metadata does not follow a host-side hard link or rename. NFS was always path keyed.
- Next: rebuild `eval` on the next upstream tag that includes `6ff24a60`.

## eval rebuilt on v0.36.10002026113000 (2026-12-08)

- v0.36 has #376 and #388. #388 (closes #383) defers the KVM mmap trap to lockdown, and switches Linux `--backend=auto` to systrap (source). KVM now needs `--backend=kvm`.
- `eval` = v0.36 + `CLAUDE.md` + `eval/` + `gpu-nvproxy` (the only feature branch left). The v0.35 `eval` is tag `eval-v35`. The `run_flags.go` conflict was resolved as in `eval-v35`. v0.36 added a test that every run flag is documented, so the prototype GPU flags got a row in `docs/components/rungvx.md`.
- Eval scripts: `RUNGVX` defaults to `bin/rungvx-kvm` so results stay comparable with earlier KVM runs; `UPSTREAM_TAG` defaults to v0.36. `bin/rungvx-upstream` uses `auto`, which is now systrap.
- `gpu-ext` rebased onto v0.36 (c930e663). ext builds for linux/amd64, linux/arm64, darwin/arm64; ext unit tests pass on macOS; the Linux nvproxy and extension tests pass in a Linux container; upstream audit 4.43% of 4.50%.
- Checks on `eval` (dev machine): Linux build (with and without `-tags nvproxy`), vet, `pkg/rungvx` tests pass.
- Next: on the test host, phase3b to verify the #388 startup fix (KVM vs systrap), then phase5/5c, phase8/phase9 for GPU.

## GPU extension on real hardware (2026-12-09)

- #380: maintainer approved the SPI v2 design (`HostDevices`, `DeviceFilters`, Landlock ABI v5 required under lockdown). Implemented on `gpu-ext` (7b10325e core, 850f378c extension). The test host's kernel 6.8 has Landlock ABI v4, so v5 would refuse `--gpus` under lockdown on every studio machine. Asked on #380 for an explicit opt-in for v4; implemented ahead of the answer as 147cb5e4 (`Config.DeviceLandlockV4`, set by `GVX_GPU_ALLOW_LANDLOCK_V4=1`, warns on each run), easy to drop if refused.
- Security note (source + inference): on v4, Landlock still limits opens to the granted device paths and seccomp limits ioctl command numbers, but an allowed command is not scoped to one device; v5 IOCTL_DEV closes that.
- `eval/build.sh` builds `bin/rungvx-ext` from `origin/gpu-ext`; phase8/phase9 use it under lockdown with the v4 opt-in (`GPU_BIN`, `LOCKDOWN` override).
- phase8 at a09b45bd, gpu-ext 147cb5e4, kernel 6.8, lockdown on (measured): without `--gpu-driver-version` refused with the closest-version hint (570.195.03 for host 570.211.01); with it, devices, nvidia-smi and the CUDA round trip OK on systrap and KVM, each with the v4 warning; no devices without `--gpus`.
- phase9 same build (measured, second run), host / KVM / systrap: matmul 13.5 / 9.5 / 7.1 TFLOPS; train step 12.7 / 19.7 / 30.7 ms; tiny launch 4.4 / 5.6 / 6.5 us; pinned HtoD 23.0 / 23.4 / 20.5 GB/s; whole script 6.4 / 8.7 / 14.2 s. Within noise of the in-core prototype (ffe2be97), so the extension shape and the lockdown cost nothing measurable.
- Next: multi-GPU render node (phase8/phase9, then NCCL across GPUs, concurrent sandboxes, a graphics check); on the #380 answer, keep or drop 147cb5e4, then open the draft PR (draft text in `eval/pr-drafts/gpu-ext-pr.md`).

## Render node, multi-GPU and the hostfs SIGBUS (2026-12-09)

- Render node: 3x Quadro RTX 6000, driver 570.211.01, kernel 6.8, no /dev/kvm, systrap only. GPU0 on NUMA node 0, GPU1 and GPU2 on node 1 (`nvidia-smi topo -m`).
- phase8/phase9 (measured): all OK under lockdown with the v4 opt-in; guest sees all 3 GPUs; phase9 about 2.4x the host on systrap.
- phase10 at 2a23125c and earlier (measured, systrap, lockdown): device list and `CUDA_VISIBLE_DEVICES` selection match the host. P2P access and copies correct on all 6 pairs: 9.5 GB/s between GPU1 and GPU2 (host 9.5), 5.7 to 7.3 GB/s for pairs with GPU0 across sockets (host 8.9 to 9.5). NCCL all_reduce busbw 6.5 to 6.9 GB/s at 16 and 128 MB vs 7.0 to 7.2 on the host; init 1.6 s vs 0.3 to 0.4 s. Two sandboxes on GPU0 and GPU1 at once match a single run; two on GPU0 get about 4.3 to 4.7 TFLOPS each vs about 7.1 alone.
- Every NCCL run in gvx exits 135: the parent dies with SIGBUS in Python exit cleanup, sometimes a worker (-7). Unchanged with `NCCL_SHM_DISABLE=1`, with no CUDA in the parent, and with torch copied to local ext3 (all measured). Trace: `Unhandled user fault ... access=--x ... err=BusError: no such device`.
- phase11 at 36c34ed6 (measured, 5 runs each, no GPU, no torch): spawn workers that load stdlib `.so` modules from a host bind mount crash 5/5, on our build and on the unmodified v0.36 tag; the image's own python 0/5 on both; a single process 0/5. On the tag one crash came during `import sqlite3` (loading `_sqlite3.so`), so it is not only at exit.
- Source: `ENODEV` matches `fileData.CanTranslateLocked` (`hostfs/regular_file.go`) with `mh == nil`, so a mapped host file lost its handle while still mapped. Which path drops it is not settled (inference). Reported upstream as gfire-sigs/gvx#451.
- Impact (inference): any multi-process program loading libraries from a host mount (DataLoader workers, NCCL, multiprocessing pools) can die. More important than the GPU numbers.
- Driver 570.211.01: no ABI change from 570.195.03 (gVisor `nvidia_driver_differ`); registered in gvisor/gvisor#18329 (DCO signed, CI pending).
- eval fixes: `bin/rungvx-kvm` finds `rungvx` next to itself (the tree is mounted at a different path on the render node); extracted upstream and gpu-ext builds use `-buildvcs=false` so their version is not the eval commit.
- #380: a maintainer (metaphoric-dev) showed IOCTL_DEV only covers device files opened after lockdown, so on gvx the v4 gap is only ioctls on device nodes already inside a mounted host directory. Suggested naming that in the warning, or refusing the opt-in with broad or writable mounts. Plan: take the first, decline the second (studio mounts are broad by design).
- Fixed upstream by gfire-sigs/gvx#458 (`bead86e8`, preserve mapping handles across split VMA unmaps), which closed #451. The cause was a partial unmap dropping the handle, not the release path we leaned toward. Cherry-picked onto `eval` as `a1fb2917`; `gpu-ext` rebased onto upstream/main with it (`fd201910`, force-pushed, draft PR #452 updated).
- phase11 at a1fb2917 (measured, 5 runs each): every case on our build 0/5, `spawn_stdlib` included (was 5/5); the unpatched v0.36 control `upstream_stdlib` still 5/5.
- phase10 with gpu-ext fd201910 (measured): `nccl`, `nccl_noshm` and `nccl_nocudaparent` exit 0, all workers 0, no bus error. busbw 6.6 to 6.8 GB/s at 16 and 128 MB vs 7.0 to 7.15 on the host; init 1.7 s vs 0.3 s. P2P, single-GPU and concurrent rows unchanged.
- Next: drop the `a1fb2917` cherry-pick when `eval` moves to the next upstream tag; watch gvisor/gvisor#18329 and the #380 v4 reply; mark #452 ready once the maintainer answers.

## Colleague demo (2026-12-12)

- `eval/demo` (Go TUI, built by `eval/build.sh` into `eval/bin/gvx-demo`): 18 demos in start and startup, limits, isolation, docker-style flags and `-p`, the project tree, performance and GPU. `--plain` for no terminal; `COMPARE_DOCKER=0` shows the no-Docker wording. Short-lived, not maintained. The project tree's display name comes from `PROJECT_TREE_NAME` in `site.env`.
- Test host at d355b78a and 111aaa6f (measured, all 18 OK): startup 30 ms vs 461 ms rootless Docker; idle sandbox 40 MiB PSS vs 143 MiB for the Docker daemons, always resident; CPU-bound Python 1816 vs 1849 ms; 300 program starts 463 vs 518 ms (about 183 µs each); `import torch` from NFS 2.19 vs 6.37 s (2.9x, 4.2 s per job start); GPU matmul median 82.2 vs 82.8 TFLOPS, inside the host's own 8.9% spread; project tree listing identical to the host's (numeric owners, epoch times).
- Those results are all systrap: since v0.36 `--backend=auto` is systrap on Linux (source). The demo now has a backends explainer and runs startup, the three performance demos and the GPU rounds on both systrap and KVM where `/dev/kvm` is usable; program starts use 1000 starts and subtract the sandbox startup.
- Correction (measured): rootless Docker writes to a group directory through the user's supplementary groups (file landed as user:group). Earlier wording that Docker has none of your groups was wrong. What does differ: root inside the container and unmapped owners shown as 65534.
- Finding (measured): `ls -l` `total` for a project tree directory is 51 in gvx vs 40 on the host, so some entries report different `st_blocks`. Entries, owners, modes and link targets match. Which entries (symlinks or directories) is not checked (inference). Low impact; look at it with `stat -c '%b %n'` on both sides.
- Next: run `stat -c '%b %F %n'` over the same directory on the host and in gvx to pin the `st_blocks` difference; after #452 merges, post the demo link for colleagues.

## GPU extension merged (2026-12-12)

- gfire-sigs/gvx#452 merged as `8bd99ed7`, with the maintainer's `af69ede0` on top (source): no stat or open on covered `/dev` paths under active lockdown and the device open guarded by the lockdown lock (SIGSYS); symlinks rejected in host device paths and device mounts; seccomp `openat` narrowed to `O_NOFOLLOW` without create, truncate or tmpfile; extensions attach before `/proc`, so `/proc/driver/nvidia/params` exists in the guest; atomic `HostDevDirFD`; cached host probes; `--gpu-caps` and `--gpu-driver-version` validated up front; minor-name leading-zero fix. Flags and `GVX_GPU_ALLOW_LANDLOCK_V4` unchanged.
- `gpu-ext` on the fork fast-forwarded to `8bd99ed7`; `bin/rungvx-ext` now builds the merged code.
- Next: on the test host and a render node, rerun phase8, phase9, phase10 and the demo GPU section against `8bd99ed7`. Watch for the new symlink rejection on `/dev/nvidia*` or driver file mounts (inference: the most likely change to matter). Still open: gvisor/gvisor#18329 for 570.211.01.
- Retest of the merged code, gpu-ext `8bd99ed7`, eval `3d4c82fa` (measured, 2026-12-12):
  - phase8 (test host): noabi refused with the 570.195.03 hint; systrap and KVM devices, nvidia-smi and cudacheck OK, each with the v4 warning; no devices without `--gpus`. Driver files mount from their real `.so.570.211.01` paths, so the new symlink rejection does not bite. `/proc/driver/nvidia/version` still absent (the fix adds `params`, not `version`); not needed.
  - phase9 (test host): `conv` and `train` failed with CUDA out of memory on the host and in gvx: another process (a local ollama, since stopped) held 21.4 of 23.6 GiB. Other steps, host / KVM / systrap: import 1.8 / 3.2-4.0 / 5.5 s; matmul 13.9 / 7.9-9.1 / 6.8 TFLOPS; tiny launch 4.7 / 5.8-5.9 / 5.8 us; pinned about 23 GB/s on all. In line with earlier runs. Rerun with the GPU free for conv and train.
  - Demo GPU (test host, 8192 fp16 matmul, 3 alternating rounds): host 84.2, systrap 84.2, KVM 81.9 TFLOPS median; KVM rounds 80.1 / 85.0 / 81.9 against a host spread of 0.7%, so flagged at 97%. Inference: noise, not a KVM cost on GPU-bound work. The earlier KVM run with no result did not recur.
  - phase10 (render node, systrap, 3x RTX 6000): devices, selection and P2P on all 6 pairs correct (9.5 GB/s GPU1-GPU2, 5.7 to 7.4 across sockets). NCCL exit 0 on every case, workers 0, no SIGBUS; busbw 6.5 to 6.8 GB/s vs host 7.0 to 7.1; init 1.7 vs 0.3 s. Single, pair and shared runs OK including train (step 46 to 48 ms; 57 ms when two share GPU0).
  - phase9 rerun with the GPU free, eval `78ac145c` (measured): every step OK on host, KVM and systrap. Host / KVM / systrap: import 1.8 / 3.2 / 5.4 s; matmul 13.5 / 9.3-9.8 / 6.8-7.1 TFLOPS; conv 187 / 360-414 / 569-643 ms; train step 13.0 / 17.6-20.7 / 34.4-36.8 ms; tiny launch 4.7 / 5.5-5.6 / 4.7-5.7 us; pinned about 23 to 24 GB/s on all; whole script 6.2 / 8.7 / 15 s. Same as before the merge (train step 12.7 / 19.7 / 30.7 ms), so the maintainer's changes cost nothing measurable.
  - Open: `nccl_noshm` busbw 0.61 GB/s at 16 and 128 MB, about 11x below `nccl`; not compared before. Next: a host run with `NCCL_SHM_DISABLE=1` to see whether the host drops the same way (inference: expected fallback path).

## Demo with both backends (2026-12-12, eval `78ac145c`, test host, measured)

- All 19 demos OK. Startup median: systrap 31 ms, KVM 106 ms, rootless Docker 455 ms (first KVM startup reading after #388).
- Pure computation (Python loop, 3 rounds): host 1830, systrap 1884 ms, KVM 2.44 s in every round (1.3x, +612 ms). First CPU-bound measurement on KVM; the earlier 1.0x was systrap. Inference, unverified: two-level page tables under KVM cost a memory-heavy interpreter. Next: a longer loop timed inside Python on both backends, and a compiled CPU loop, to separate the cause.
- 1000 program starts: host 1475, systrap 1796, KVM 1797 ms; without the sandbox startup, 291 us per start on systrap and 205 us on KVM. The phase3 fork/exec gap (KVM 1.25x vs systrap 2.17x) does not show at this scale.
- import torch: host 2.17, systrap 6.49 (3.0x), KVM 4.28 s (2.0x).
- GPU 8192 matmul: host 81.8, systrap 83.7, KVM 83.9 TFLOPS median; host spread 7.6%.
- Demo text corrected: KVM no longer claimed equal on computation or much cheaper per program start; systrap named the choice for long CPU-bound jobs.
- gfire-sigs/gvx#380 closed 2026-12-12 as done by #452 (comment with the retest summary). Remaining manual step, not filed: driver libraries and nvidia-smi are mounted by hand.
- Claims check plan (2026-12-12): file scanning and builds per backend with `RUNTIMES="host gvx-patched-systrap gvx-patched-kvm" eval/phase5-nfs-perf.sh`; KVM CPU cost with the new `eval/phase12-cpu.sh` (in-process register, sequential, random-access, page-fault and Python kernels on host, systrap, KVM). Mouse selection and `COMPARE_DOCKER=0` verified by hand. Still untested: systrap in a VM, default NAT reachability, the demo on a render node.
- phase12 at eb857f6c (measured, medians of 3, timed in-process; host ms, then systrap / KVM ratio): reg 2659, 1.49 / 1.19; seq 134, 1.81 / 1.01; rand 546, 1.45 / 1.27; fault 413, 3.91 / 2.86; Python loop 1390, 1.04 / 1.43 (whole run 1.07 / 1.50). Even a register-only loop is slower in both sandboxes, so the earlier "computation runs at full speed" claim was wrong in general. Page tables alone do not explain it (KVM seq 1.01). Causes not settled (inference): sandbox threads sharing the core or turbo budget, Go preemption signals, clock speed. phase12 now adds reg diagnostics (process-tree CPU time, asyncpreemptoff, pinning to separate physical cores, mid-run MHz). Demo text changed to "1.0x to 1.5x depending on backend and work; time your own job on both".
- phase5 per backend at daf2746c-era build, `RUNTIMES="host gvx-patched-systrap gvx-patched-kvm"`, 10k files, 3 reps (measured, medians; NFS slow and noisy this run: host create 42 s vs 18.5 s before, load 2.4): warm walk 145 / 471 / 908 ms (systrap 2x faster than KVM, claim holds); cold go build 2.47 / 6.08 / 4.69 s (KVM 1.4 s faster, claim holds); scandir 435 / 4211 / 1091 ms, ranges 1381-4525 and 721-2455 (reversed from 305 / 505 before, noisy); seq write and read equal at 106 to 111 MB/s. create, stat and unlink came out faster in gvx than on the host; not trusted this run. Demo explainer narrowed from "read-only file scanning" to "walking a large directory tree".
- phase12 rerun with reg diagnostics at daf2746c (measured, medians of 3): every run 4538 to 4542 MHz, so clock speed is ruled out. reg plain host 2666 / systrap 3153 / KVM 3157 ms; with `GODEBUG=asyncpreemptoff=1` 2657 / 2700 / 2664; pinned to cores 2 and 3, 2656 / 2678 / 2722. The register-loop gap is Go's async preemption signals, which cost far more to deliver in the sandbox; instructions run at native speed on both backends. KVM process-tree CPU 3.37 s for 3.16 s wall (2.78 s with preemption off). systrap CPU time is not counted by the shell's `time` (0.11 to 0.19 s), so that column is invalid for systrap. Main table again: seq systrap 1.84x, Python KVM 1.39x in-process, fault 2.9 to 3.4x; those two remain unexplained (inference: memory mapping and page size).
- VM check (measured): 2 CPUs, 4 GB, kernel 6.8, Landlock on, no `/dev/kvm`. Image moved with `rungvx save` and `load` (Docker Hub 403 and the site registry needs a credential helper there). systrap runs; the default picks systrap; startup 0.04 s on all 5 runs. With home on NFS, set `XDG_CACHE_HOME` to local disk or the layer cache hits the home quota. The "works on VMs" claim holds.

## Demo: ephemeral testing group and image cache (2026-12-13, eval `6f47b4ab`, test host)

- New gvx-demo group `eph`, configured only through site.env (`EPH_*`, `DIND_IMAGE`, `DIND_MIRROR`, `WEB_IMAGE`): the current setuid bwrap launcher vs the same job in gvx (overlay with `scratch` over the project directory), and a compose stack in dind inside gvx with no Docker on the host. The two filesystem demos have not been run yet.
- Every demo `rungvx run` and `pull` now gets `-cache-dir`: `GVX_CACHE_DIR`, else `$XDG_CACHE_HOME/gvx` when outside the home, else `$SAFE_TMP/gvx-demo-cache-$USER`; never `~/.cache` (network homes have quotas).
- Service stack (measured): web with healthcheck plus client by service name, port published on 127.0.0.1 by `--auto-publish`, page fetched from the host. 13.6 s warm cache, 30.2 s with an empty `GVX_CACHE_DIR` (dind image pull and service image pulls included). dockerd alone ready in about 1 s.
- Unexplained (measured, not reproduced): the first two demo runs after the change sat at "starting the sandbox" for 85 s to 3 min with no output from rungvx. The same command run by hand took 12 s, and the later demo runs, cold cache included, worked. If it recurs, capture `ps -o pid,pgid,stat,wchan:24,etime,args` for rungvx while it is stuck (a `T` would mean a terminal stop of the background process group, inference).
- Pitfalls found: the dind entrypoint mounts a tmpfs over `/tmp` (inference from the vanished log; source not read), so dockerd logs must go elsewhere; an empty `--registry-mirror=` makes dockerd exit at once.
- First run of the filesystem demos (measured, `7e84800f`): current setuid bwrap launcher 62.27 s, job saw 3 entries (empty tmpfs plus launcher dirs); gvx 142 ms, job saw the real 14 entries; marker discarded and working directory file kept in both. An earlier gvx run took 7.12 s: the demo passed `-cache-dir $XDG_CACHE_HOME/gvx`, a different cache from gvx's default `$XDG_CACHE_HOME/gvx/layers`, so it pulled `$IMAGE` again. Fixed by passing no `-cache-dir` when `XDG_CACHE_HOME` is outside the home. Read-only `MOUNT_ROOTS` binds plus the overlay over the project directory start in 56 ms (measured by hand). The earlier dind stalls were probably the same second empty cache (inference).
- Full `eph` group (measured, `6c2ee8e7`): current launcher 50.20 s, gvx job 185 ms. Groups: launcher 283 of 298 with real ids, the other 15 shown as 65534 (inference: the gids below its map, listed once by `id -G`); gvx all 298. New files get the primary group in both. `mkarea` resolves to the real tool in `linux64` in both sandboxes (PATH order, not the sandbox; for the project owners). Service stack 23.69 s cold; a second gvx sandbox set up like the test job reached it at `host.docker.internal` in 152 ms (first end-to-end run of the dind to test sandbox path).
- `eph` group with shims first on the gvx PATH (measured, `19447fc1`): launcher 48.87 s, gvx 181 ms; groups 283 of 298 with ids vs all 298; new files primary group in both; `mkarea` inside the sandbox runs the real `linux64` tool under the launcher and the shim in gvx (the PATH order fix, which the launcher could also adopt). Stack 14.09 s cold, test sandbox to stack 146 ms. Not covered: the real hydra stack (elasticsearch 6.8, postgres, ~4 GiB JVM) under gVisor; needs its own test script before any demo step.

## phase13: the project's real compose stack in gvx (2026-12-13, eval `ba910aa1`, test host, measured)

- One gvx sandbox (systrap, `--memory 12g`, `--auto-publish`) runs dockerd, the docker CLI and compose from the dind image; the project's compose file unchanged; no Docker on the host; docker data volume on NFS (`SAFE_TMP`).
- dockerd 1 s; pull of 6 images (about 5.5 GB, no registry login, Docker Hub through the mirror) 156 to 164 s; elasticsearch 6.8 alone healthy in 32 s (HTTP 200 on 9200).
- First run, elasticsearch first only: `api` and `indexing` exited with connection refused to postgres during its first-start init. The compose file uses plain `depends_on` lists (no `service_healthy`), so this is a start order race in the compose file (inference: on Docker the slower JVM start usually wins it; not compared). For the project owners.
- Second run with postgres started first (`STACK_FIRST="elasticsearch postgres"`): postgres healthy in 31 s, then api, indexing, commands healthy in 33 s; all 6 services running and healthy; memory about 4.1 GiB in total (elasticsearch 1.47 GiB, JVM services 0.73 to 0.89 GiB each). HTTP 200 on 9200 and the three 8091 ports; 27016 gave no HTTP answer at `/` (probably not plain HTTP at the root, inference). Total 274 s.
- Open: a run with the data volume on local disk (`STACK_WORK_DIR`, added in `232760c4`) to separate NFS cost from gVisor cost; the plugin end to end (pytest in the filesystem sandbox against this stack); a rootless Docker baseline of the same stack.
- Local disk run (`c1d2c560`, `STACK_WORK_DIR=/tmp/$USER`, ext4): pull 59 s (NFS 156 to 164 s, 2.8x), elasticsearch 32 s, postgres 31 s, rest 34 s, total 166 s (NFS 274 s). Memory and ports as on NFS. Local disk is the recommended `STACK_WORK_DIR`.
- The 31 to 34 s per `up --wait` step is the healthcheck schedule, not startup: the compose file sets no `interval`, so Docker's default 30 s applies (source: compose file, Docker default). phase13 now writes an override with `interval: 1s` for every service with a healthcheck (`STACK_HEALTH_INTERVAL`, `none` to keep the project's), so the up times measure startup. Not run yet.
- Run with `interval: 1s` (`a6b0fd5f`, measured): elasticsearch and postgres went unhealthy after 3 failed checks (4 to 5 s, Docker's default retries), and api, indexing and commands reported healthy within 5 s while their 8091 ports did not answer and memory was half the earlier runs. Their check is `curl --fail ... | jq -e ...`; inference: it can pass while curl fails (pipeline status is jq's). A second healthcheck issue for the project owners. phase13 now uses `start_period: 300s` with `start_interval` instead, and times each HTTP port answering 200 itself (`ready_*` rows). Not run yet.
- Run with `start_period: 300s, start_interval: 1s` and parallel readiness polling (`43adf09a`, local disk, measured): pull 54 s; elasticsearch healthy 15 s; postgres healthy 5 s; then from the start of `up_all`, HTTP 200 on 8091: commands 18 s, indexing 20 s, api 21 s. Compose reported api, indexing, commands healthy after 4 s, before their ports answered: the project's `curl --fail | jq -e` healthcheck passes before the app is up (measured; cause inferred as the pipeline status being jq's). Whole stack up about 41 s after the first service start, plus the pull. elasticsearch's readiness row did not appear: the probe fell back to `/` only on no answer or 404 (fixed in `03512f38`, to any non-200; not rerun). 27016 gives no HTTP answer.
- Rerun with the probe fix (`2c750203`, local disk, measured): pull 57 s; elasticsearch healthy 13 s, postgres 5 s; from the start of `up_all`: elasticsearch 9200 HTTP 200 in 6 s, commands 19 s, indexing 21 s, api 22 s (within 1 to 2 s of the previous run). Whole stack up about 40 s after the first service start; total 152 s including the 60 s skip of 27016 (not HTTP). Memory as before (about 4.2 GiB).

## Performance review and phase14 (2026-12-13)

- `eval/perf-review.md`: code review of gvx and the vendored gVisor for gaps against native runtimes (Apptainer treated as host speed, not measured).
- Win 1 (source): hostfs serves every guest mmap of a host file from `chunkcache`, one `pread` copy and one translation per 64 KiB; erofs and upstream gofer map the host descriptor directly. Likely part of the `import torch` from NFS gap; the copies count toward memory and are not shared (inference). Possible mapping-count limit on systrap for multi-GiB mapped files (inference).
- Win 2 (source): gvx creates the memory file with no huge page options; runsc sets them from the host. Test host (measured): `shmem_enabled` never, `defrag` madvise, so blocked until an admin sets `shmem_enabled=advise`.
- Experiments: Sentry `GODEBUG=asyncpreemptoff=1` (runsc does this on KVM, gvx does not); guest `asyncpreemptoff` on a cold go build.
- `eval/phase14-perf-wins.sh` runs all of it (sections sysfs, mmap, memlimit, mapcount, torch, sentrypreempt, gopreempt) and prints medians and verdicts. Dry run in a Linux container with a stand-in rungvx passed; not run on the test host yet. Set `P14_LOCAL_DIR=/tmp/$USER` for the local-disk case and the sparse file.
- Next: run phase14 on the test host; build win 1 if the mmap verdict confirms it.

### phase14 first run (2026-12-13, e1f7f73e)

- Win 1, measured: touching a 1 GiB mapped file on a bind mount takes 1.7 to 2.5 s in the sandbox vs about 65 ms on the host (25 to 40x), on NFS and local disk alike. The same file in guest tmpfs takes 0.13 s (systrap) and 0.55 s (KVM).
- Mapping the file again with its chunks already cached costs the same 2.1 to 2.6 s, so the cost is per fault (about 140 us per 64 KiB chunk), not the copy (measured; per-fault reason is inference). Direct host-fd mapping would remove both.
- Memory, measured: the mapped file is killed under `--memory 768m` like anon memory, so cached chunks count against the limit. Touching 6 GiB of a sparse file raised sandbox shmem to 6 GiB; peak host mappings 399, far below 65530.
- Experiments 1 and 2, measured: Sentry and guest asyncpreemptoff changed results by under 6% with mixed signs; the host baseline moved by the same amount. Dropped.
- Cold go build: host 2.5 s, KVM 4.5 s, systrap 6.2 s.
- Torch sandbox rows failed (work dir mounted without perms=host); fixed in 730dec90, rerun pending with the hugepages A/B.
- Torch (phase14b, measured): import takes 1.87 s on the host, 3.3 s on KVM (1.75x) and 3.75 s on systrap (2.0x). The second import in the same sandbox is no faster, matching the per-fault cost above. Estimate (inference): about 197 MiB of .so pages touched is about 3150 chunks at about 140 us, or about 0.45 s, roughly a third of the KVM gap and a quarter of the systrap gap.

### Huge pages A/B (2026-12-13, gvx-hugepages 7b2c45c5, GVX_HUGEPAGES=on)

- Control (`shmem_enabled=never`), measured: on and off match, 0 MiB of shmem huge pages.
- With `shmem_enabled=advise`, `defrag=madvise`, measured per rep (off was about 1.1 to 1.3 s every rep):
  - 1 GiB alloc, systrap on: 4.2 s, 3.6 s, 0.9 s; huge pages 54, 316, 960 MiB.
  - 1 GiB alloc, KVM on: 3.3 s, 2.3 s, 0.5 s (host 0.44 s); huge pages 228, 632, 950 MiB.
  - Cold go build on: systrap 5.2, 4.0, 4.0 s vs off about 4.55 s; KVM 4.2, 3.6, 3.6 s vs off 4.2 to 5.0 s.
  - Program start and spawn: no change.
- Reading (inference): once 2 MiB blocks were free, huge pages took KVM alloc to host speed (2.5x faster) and cold go build 12 to 15% faster. Until then, faults stalled in direct compaction on a host up 94 days, up to 3.4x slower. That stall is why runsc declines `defrag=madvise`; the gvx auto policy matches.
- The RssShmem memory figures are not comparable between on and off on systrap (huge mappings count as resident in the stubs); go build shmem rose about 15%.
- Next: rerun with `defrag=defer` (background compaction only, falls back to small pages, no stall), under which the auto policy turns huge pages on.
- `defrag=defer` rerun (phase14d), measured, every rep consistent:
  - 1 GiB alloc: systrap 1.21 s -> 0.24 s, KVM 1.23 s -> 0.22 s (host, small pages: 0.44 s). Huge pages used: about 910 MiB per run.
  - Cold go build: systrap 4.62 -> 4.04 s (-12%), KVM 4.27 -> 3.52 s (-18%; reps 3.36, 4.41, 3.52).
  - Program start and spawn: no change. Go build shmem on KVM +3%; systrap figures noisy.
  - No stalls in any rep. Caveat (inference): earlier runs had just compacted memory; on a fragmented host `defer` falls back to small pages, so the gain shrinks but does not turn into a stall.
- Under `advise` + `defer` the gvx auto policy turns huge pages on, so these numbers are what the patch ships. Ask to IT: `shmem_enabled=advise`, `defrag=defer`.
- Huge page tests (72f0c88a), measured on the test host: `TestHugepagesGuestMemoryIntact`, `TestHugepagesMemoryLimit` and `TestHugepagesCheckpointRestore` pass on systrap and KVM under both `never`/`madvise` (forced huge page units, small host pages) and `advise`/`defer` (real huge pages). With real huge pages the 256 MiB fill-and-check runs took 0.10 s (systrap) and 0.18 s (KVM) vs 0.51 s and 0.46 s, and checkpoint/restore 0.5 s vs 1.0 to 1.1 s. The open gaps for an upstream PR (restore, --memory, systrap shared section) are closed; the `GVX_HUGEPAGES=on` override is left for maintainers to keep or drop.

## phase15: profile the remaining gap (2026-12-13)

- Before drafting PRs, find whether any gvx-side change can narrow the gaps win 1 and win 2 leave: torch import (about 1 s beyond win 1), tree walks (3.2x / 6x), cold go build.
- `eval/phase15-profile.sh`: per workload (torch, walk, gobuild) and backend, timed runs, the Sentry syscall trace (`GVX_STRACE=1`) summarized per syscall, a Go CPU profile of rungvx (`GVX_CPUPROFILE`, branch `rungvx-cpuprofile`), and host `strace -c` when installed. Not yet run.
- phase15 run (5f023928 script, f1af472d build), measured. In-guest strace skipped (no strace in the image); CPU profiles worked.
  - Times (in-guest): torch host 2.3 s, KVM 3.7 s, systrap 6.3 s; warm walk of 14,629 entries host 70 ms, systrap 320 ms, KVM 610 ms; cold go build host 2.4 s, KVM 4.5 s, systrap 6.1 s.
  - Win 1 shows in every workload: chunkcache `Translate` -> `pread` is 0.5 s (torch, systrap), 0.9 s (torch, KVM) and 0.7 s (go build, systrap) of profile time. Go build gains from win 1 too (toolchain binaries come from a bind mount).
  - Walk: one host `statx` per entry from `lookupInStat`, about 21 us per entry on systrap and 41 us on KVM vs 5 us on the host. Inference: Sentry host syscalls cost more under KVM (exit from guest mode). No gvx-side fix found beyond what the lookup cache already does.
  - KVM burns 2.7 (torch) to 4 (go build) cores of profile time per wall second, mostly Go scheduler wakeups (`futex`, `osyield`, `startm`/`wakep`) and `vCPU.notify`. Inference: CPU cost more than wall time; a GOMAXPROCS cap on rungvx is a cheap experiment.
  - systrap: about a third of profile time in the platform switch (`Switch`, `waitOnState`), upstream design.
  - pgalloc `releaserMain` -> `fallocate` decommit is 0.5 s on torch, systrap, in a background goroutine (inference: little wall impact).
- phase15 in-guest strace (826d131e), measured: the walk and go build make the same syscalls as on the host (walk: 16,642 vs 17,040 `newfstatat`, 1,875 vs 1,975 `getdents64`; go build: `openat`, `newfstatat`, `read`, `fcntl` within 5%; more `nanosleep` and `futex`, from a slower run). No extra syscalls or error storms, so those gaps are per-call cost, faults and win 1. The torch trace was invalid (strace -E dropped the LD_LIBRARY_PATH torch needs); fixed in the next commit.
- phase15 torch strace and pyc check (42169ac4, 7494ba0e), measured: torch makes the same syscalls in the sandbox as on the host (22,270 vs 21,944 `newfstatat`, 2,179 vs 2,082 `openat`), and loads the same 873 modules from bytecode caches. The 92 failed `mkdir` calls are 93 cache writes the guest attempts and the host does not (EACCES on the read-only tree); inference: the host env sets PYTHONDONTWRITEBYTECODE, which phase15 does not pass in. A few failed calls per module, not a recompile, so not a gap.
- Conclusion of the perf review: the remaining gvx-side change is win 1 (direct host-file mmap), which also shows in go build. Win 2 is done. Everything else is per-call platform cost (upstream design). Optional: GOMAXPROCS cap on KVM for CPU use.
- Win 1 built: branch `hostfs-direct-mmap` (4136874a, 6b8ac45a), based on a1fb2917 (the hostfs code `eval` runs; rebase onto upstream main at PR time). Read-only and private mappings of hostfs files translate to the host file through `fsutil.MmapCachedFile`, as gofer and host fs do. A writable shared mapping moves the file back to the chunk cache (keeps write-back, write-back errors and inotify echo suppression; direct mode for writable mappings made the host watcher report guest mapped writes as host changes). Checkpoint invalidates the host-file translations. Linux only; `GVX_DIRECT_MMAP=off` restores chunks. Unit tests pass on Linux (race detector) and macOS. Not yet measured on the test host.
- Win 1 measured (eval 8fb2a074, phase14 A/B with `GVX_DIRECT_MMAP=off`, medians of 3, measured):
  - 1 GiB mapped first touch (NFS share, seq): systrap 1,719 -> 83 ms (host 68 ms); KVM 2,361 -> 713 ms. Remap of cached data: systrap 2,315 -> 103 ms; KVM 2,420 -> 772 ms. KVM now matches its own tmpfs floor (561 ms), so what is left there is per-page guest fault cost (inference).
  - 6 GiB sparse mapcount: systrap 12.3 -> 0.43 s; KVM 9.4 -> 0.59 s. Sandbox shmem 6.1 GiB -> under 10 MiB. Peak host mappings 340 (systrap) and 3,275 (KVM), far under 65,530.
  - Memory limit: a 1 GiB mapped file under `--memory 768m` was killed and now runs (counted like host page cache, as on the host); 1 GiB anon is still killed.
  - torch import: systrap 5.36 -> 5.40 s (no change); KVM 3.24 -> 3.04 s (-6%). Host 1.83 s. The chunk fill was a small share of the torch gap; the rest is per-call and fault cost (inference).
  - phase15 times with win 1: torch systrap 5.4 s, KVM 3.3 s; go build systrap 5.7 s, KVM 4.1 s; walk unchanged. Earlier phase15 run was a different session and load, so only a loose comparison.
  - Side effect: the in-guest RSS of torch's .so files reads 3,773 MiB (whole files) instead of 197 MiB, because a translation covers the whole mapped range. Host memory is unchanged; only guest-reported RSS. Same as the gofer default (source): gofer maps the whole range for host-FD files and caps it only with the opt-in `limitHostFDTranslation` mount option (`maxFillRange`, 64 KiB). Leaving the code as is; mention in the PR.
- GOMAXPROCS for rungvx on KVM (phase15 procs step, 56bc42e2 script, 8fb2a074 build, medians of 3, measured):
  - go build: unset 4.06 s, 19.0 s CPU; 8: 4.13 s, 18.1 s; 4: 4.00 s, 17.1 s; 2: 4.54 s (+12%), 17.0 s.
  - torch: unset 3.34 s, 30.0 s CPU (7.6 cores per wall second); 8: 3.37 s, 27.0 s; 4: 3.30 s, 26.5 s; 2: 3.32 s, 26.2 s.
  - walk: no change (about 0.8 s CPU in every setting).
  - A cap of 4 saves 10 to 12% of CPU with no change in time; 2 slows go build. Not worth a patch. Dropped.
  - The CPU figure includes the guest's own work on the vCPU threads (go build compiles in parallel). No host CPU baseline was taken, so how much of it is gvx overhead is not measured.
- Host CPU baseline (phase15 procs step, 297a466a script, 8fb2a074 build, medians of 3, measured): cores in use per wall second are the same on the host and KVM (go build 4.65 vs 4.39, torch 6.56 vs 6.45, walk about 1.0). Total CPU scales with run time: go build 11.7 s host vs 18.7 s KVM (1.6x CPU, 1.7x wall), torch 14.6 s vs 29.7 s (2.0x CPU, 2.1x wall). So KVM does not burn extra cores; the earlier "about 4 cores per wall second" was the job's own parallelism. The phase15 profiles' scheduler wakeups are real but not a CPU problem. systrap CPU is not measurable this way (stubs not counted).
