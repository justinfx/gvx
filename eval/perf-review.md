# Performance review: where gvx can win back time against native runtimes

Date: 2026-12-13. Code: `eval` at `32be48ad` (upstream v0.36 plus the merged GPU extension). Measurements: `eval/STATUS.md`, test host only.

Apptainer was not measured. It runs the job as plain host processes, so this review treats host speed as its speed (inference). Every gap below is therefore a gap against Apptainer as well.

Labels: **measured** (test host), **source** (read in the code), **inference**.

## The gaps that users notice (measured)

| Gap | Ratio to host | Absolute cost |
| --- | --- | --- |
| `import torch` from an NFS Python env | 2.0x KVM, 3.0x systrap | +2.1 to +4.3 s per job start |
| Cold `go build` | 1.9x KVM, 2.5x systrap | +2.2 to +3.6 s on a hello world |
| Warm tree walk | 3.2x systrap, 6x KVM | +20 to 40 us per entry |
| Page faults (1 GiB touched) | 2.9x KVM, 3.9x systrap | +0.8 to 1.2 s per GiB of new memory |
| Register loop in a Go program | 1.18x both | Goes away with `GODEBUG=asyncpreemptoff=1` in the guest, or with pinning |
| Python loop | 1.04x systrap, 1.4x KVM | +0.6 s on a 1.4 s loop on KVM |
| Program start | about 1.2x | +205 to 291 us per start |

These are already at host speed: startup (31 ms vs Docker's 455 ms), sequential NFS I/O, create and unlink after our patches, GPU-bound work.

## High-confidence wins

### 1. Map host files directly for guest `mmap` (hostfs, Linux)

**What happens now (source).**
- `regularFD.ConfigureMMap` sets `SentryOwnedContent` ([regular_file.go:486](../pkg/sentry/fsimpl/hostfs/regular_file.go:486)). Every guest mapping of a file on a bind mount goes through `chunkcache`.
- `chunkcache.Translate` fills at most 64 KiB per fault (`MaxReadahead`), and it fills each chunk with a `pread` into the Sentry memory file ([chunkcache.go:42](../pkg/sentry/fsimpl/chunkcache/chunkcache.go:42), [chunkcache.go:762](../pkg/sentry/fsimpl/chunkcache/chunkcache.go:762), `fileData.ReadChunkAtLocked`).
- It returns one translation per 64 KiB chunk, with no merging ([chunkcache.go:205](../pkg/sentry/fsimpl/chunkcache/chunkcache.go:205)).
- The net cost: one Sentry fault, one host `pread` copy and one address-space mapping per 64 KiB that the guest touches.

**What the rest of the tree does (source).**
- The image root (erofs) maps the image file descriptor directly ([erofs/regular_file.go:346](../pkg/sentry/fsimpl/erofs/regular_file.go:346)).
- Upstream gVisor's gofer maps the host descriptor directly too. It returns the whole optional range as one translation backed by `fsutil.MmapCachedFile` ([gofer/regular_file.go:754](../pkg/sentry/fsimpl/gofer/regular_file.go:754)).
- Systrap stubs share the Sentry's descriptor table (`CLONE_FILES`, [subprocess_linux.go:43](../pkg/sentry/platform/systrap/subprocess_linux.go:43)), so a host descriptor can be mapped as it is.

**Why it matters.**
- Every shared library and every mmapped data file on a bind mount pays this cost: NFS Python envs, tool trees, model weights opened with `mmap=True`.
- The `import torch` gap above loads hundreds of MB of `.so` from a bind mount. How much of that gap this explains is not measured (inference).
- The copies count against `--memory`. They are shared neither with the host page cache nor between sandboxes, so N sandboxes running torch hold N copies of the touched library pages (source + inference).

**Shape of the change.**
- For read-only opens and private mappings, back the translation with `fsutil.MmapCachedFile` on the host descriptor, the way gofer does.
- Keep `chunkcache` for shared writable mappings, where guest `write()` and mapped pages must stay coherent.
- Points to handle:
  - SIGBUS when the host truncates the file (gofer already handles this);
  - checkpoint and restore of such mappings;
  - the handle-lifetime rules behind #451.

**Measure first (10 minutes).** Put the same 1 GiB file in the image and on a bind mount (NFS, page cache warm). In each case, mmap it, touch every page and time that. Then time `import torch` from the NFS env against the same env copied into an image. If the bind mount is much slower in both, this is the fix.

**Possible correctness issue (inference, unverified).** On systrap, each 64 KiB chunk becomes its own host mapping in the stub. Adjacent chunks merge only when their memory-file offsets happen to be contiguous. A guest touching a few GiB of a mapped file could therefore reach `vm.max_map_count` (65530, which is about 4 GiB of 64 KiB chunks). To check, mmap a 6 GiB file and read all of it.

### 2. Huge pages for guest memory (conditional on two host settings)

**Source.**
- gvx creates the Sentry memory file with no huge page options ([kernel_runner.go:188](../pkg/gvx/kernel_runner.go:188)).
- runsc sets `ExpectHugepages` and `AdviseHugepage` from the host's `shmem_enabled` and `defrag` ([runsc/boot/loader.go:1292](../runsc/boot/loader.go:1292)).
- The page allocator already aligns private memory to 2 MiB and asks for huge pages when `HugepagesEnabled()` ([mm/pma.go:294](../pkg/sentry/mm/pma.go:294)). In gvx that path never runs.

**Targets (measured gaps, link is inference).**
- Page faults, 2.9x and 3.9x: one 2 MiB fault replaces 512 small ones.
- Random access, 1.27x and 1.45x.
- The Python loop on KVM, 1.4x: under KVM, 4 KiB backing doubles the page walk, so TLB misses cost more.

**Condition.**
- The memory file is a memfd, so shmem, so the host setting is `/sys/kernel/mm/transparent_hugepage/shmem_enabled`, not the `madvise` setting already recorded.
- Ubuntu ships `never` (inference). With `never` the change does nothing until an admin sets `advise`. That setting only affects mappings that ask for huge pages.
- runsc also declines when `defrag` is `madvise`. gvx can choose differently, since native anon memory there gets no huge pages either.

**Check first.**

```bash
cat /sys/kernel/mm/transparent_hugepage/shmem_enabled /sys/kernel/mm/transparent_hugepage/defrag
```

If `shmem_enabled` is `advise` or better, porting the runsc block is about 40 lines, and phase12 measures the result.

**Test host (measured, 2026-12-13):** `shmem_enabled` is `never` and `defrag` is `madvise`. Win 2 is blocked there until an admin sets `shmem_enabled=advise`; runsc would also decline on this host.

## Cheap experiments that could turn into wins

1. **Sentry async preemption off on KVM.**
   - runsc runs its Sentry with `GODEBUG=asyncpreemptoff=1` on KVM ([runsc/sandbox/sandbox.go:1141](../runsc/sandbox/sandbox.go:1141)). gvx sets no GODEBUG, and rungvx runs the Sentry in its own process (source).
   - Test without code: set `GODEBUG=asyncpreemptoff=1` in rungvx's own environment, not with `-e`. Rerun phase3 and phase12 on KVM.
   - Expected gain is small, because SIGURG stays blocked while a vCPU runs guest code (inference from [bluepill_unsafe.go:170](../pkg/sentry/platform/kvm/bluepill_unsafe.go:170)).
2. **Guest signal cost.**
   - Measured: the 1.18x on a Go register loop disappears with either guest `asyncpreemptoff` or pinning to two separate physical cores.
   - Inference: the expensive part is the cross-CPU wakeups each guest signal triggers, plus Sentry threads spinning on the loop's SMT sibling.
   - Test cold `go build` with `-e GODEBUG=asyncpreemptoff=1`. If it gains a lot, that becomes a documented setting for Go toolchain jobs.
   - JVM safepoints also use signals (inference), so the elasticsearch-style stacks may pay the same cost.

## Already settled or not worth chasing

- **Per-syscall interception** (systrap about +3 us; on KVM, about 3 extra host calls per Sentry host syscall, measured) is gVisor's design.
  - gvx matches upstream here: syscall patching is on, and the adaptive stub and Sentry fast paths are upstream's (source).
  - The Sentry seccomp filter is built with runsc's options (source).
  - The practical lever is backend choice: systrap for tree walks, KVM for builds. STATUS already records this.
- **hostfs lookups**: a 1 s TTL dentry cache, a read-lock fast path and a negative cache (source). Walk `statx` counts match the host's (measured). Create and unlink are at the host's NFS RPC count (measured).
- **readdir's stat per entry** is needed for hidden entries and symlink checks (source). Parked.
- **GOMAXPROCS cap**: mixed results (measured).
- **Host watcher**: polls every 200 ms only while the guest holds an inotify watch (source).
- **Read-only small-file cache**: helps only repeated opens within one sandbox (source). It does nothing for a single `import`.
- **Seccheck and strace hooks** on the syscall path are upstream bit tests and cost nothing when off (source).

## Validation: phase14

`eval/phase14-perf-wins.sh` runs every check above and ends with one verdict line per item:

- **sysfs**: records the settings that decide win 2.
- **mmap**: maps and touches a file on a bind mount (hostfs), in guest tmpfs (a proxy for direct mapping) and on the host. It covers sequential and random order, NFS and local disk, systrap and KVM, and gives the chunk fill cost per 64 KiB.
- **memlimit**: maps the file under `--memory`, with an anon allocation as the control.
- **mapcount**: touches a large sparse mapped file and samples the peak host mappings of the sandbox process tree.
- **torch**: imports torch twice per sandbox (cold, then warm chunks) and on the host. It estimates the chunk-fill share of the gap from the `.so` pages touched.
- **sentrypreempt** and **gopreempt**: the two experiments.

The script was checked end to end in a Linux container, where a stand-in rungvx runs each command directly. That checks the plumbing, sampling and verdicts, not any gvx numbers.

## Suggested order

1. Run phase14. It decides whether win 1 is worth building and settles both experiments.
2. Build win 1 if phase14 confirms it. It is the only change here aimed at the largest user-visible cost (job start with torch from NFS).
3. Revisit win 2 only if an admin can set `shmem_enabled=advise`.
