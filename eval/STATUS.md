# Evaluation status

Updated 2026-12-06.

## Where things stand

- `kvm-backend` (60b1881): `--backend=kvm` on Linux. Built and measured on the test host; works.
- `eval`: upstream v0.31.10002026113000 + eval scripts + `kvm-backend` and `hostfs-absolute-symlinks` merged.
- `hostfs-absolute-symlinks` (0eab901): `--mount ...,symlinks=host`. Unit tests pass on macOS (Linux-only tests compile, not yet run). Spec section 8.1 e2e test not written yet.
- `eval/phase5c-mountstats.sh`: NFS RPCs per create/unlink, host vs gvx. Not yet run.
- `eval/phase2-paths.sh`: new `gvx-symhost` case mounts each top with `symlinks=host`.
- Specs written and decided, not yet implemented: `eval/specs/hostfs-absolute-symlinks.md`, `eval/specs/hostfs-create-lookup.md`, `eval/specs/hostfs-passthrough-writes.md`. Each ends with an "Owner decisions" section.

## Next tasks, in order

1. On the test host: run `eval/phase5c-mountstats.sh` (confirms or refutes the 2 vs 3 RPC model).
2. On the test host: run `go test ./pkg/sentry/fsimpl/hostfs ./pkg/gvx -run Symlink`, then `eval/phase2-paths.sh`. Success: `gvx-symhost` lists the link farm, resolves the tmp path, and the environment bootstrap works.
3. Implement `hostfs-create-lookup`; verify with phase5 (create/unlink rows).
4. Implement `hostfs-passthrough-writes` (9 commits); verify with phase1 plus `--user=host`.
5. Optional: KVM auto-selection (bare metal + usable `/dev/kvm`, else systrap).

## Results so far (test host; medians; ratios vs the host, startup subtracted where noted)

| Test | Rootless Docker | gvx systrap | gvx KVM |
| --- | --- | --- | --- |
| Warm start `run true` (absolute) | 387 ms | 31 ms | 108 ms |
| Start with default networking | 515 ms | 47 ms | 121 ms |
| Idle memory per sandbox (PSS) | 13 MiB + 133 MiB daemons | 40 MiB | 44 MiB |
| CPU-only loop | 1.0x | 1.02x | 1.01x |
| 2,000 fork/exec | 0.8x | 2.37x | 2.17x |
| 500k tiny syscalls | 1.0-1.2x | 1.91x | 0.34x |
| 3,000 runs of a small program | 0.9x | 2.11x | 1.70x |
| Cold `go build` hello world | 1.16x | 3.35x | 2.02x |
| Create 10k files (NFS) | 1.0x | 1.44x | 1.52x |
| Delete 10k files (NFS) | 1.0x | 1.19x | 1.28x |
| stat 10k files (NFS) | 1.0x | 0.40x | 0.51x |
| Directory walk, warm | 4.3-5.5x | 2.65x | 5.97x |
| Directory walk, cold | 1.1x | 1.22x | 1.37x |
| Sequential NFS read/write | 1.0x | 1.0x | 1.0x |
| `--memory` enforced | yes | yes | yes |
| `--cpus` enforced | no (no cpu cgroup delegation) | yes | yes |

Functional (systrap, unpatched): container root reaches files through supplementary groups in both runtimes; non-root guests fail in both (Docker: no subuid range; gvx: unrecorded files show as root:root). gvx hides absolute host symlinks, creates host files 0600/dirs 0700, keeps chmod/chown/chgrp virtual. Automounts work in gvx; rootless Docker needs `rslave`. Host-side changes visible in gvx within one 200 ms poll; 2/83 polls showed a stat size vs content mismatch.

Unexplained: warm directory walk is slow in Docker and gvx KVM; gvx stat faster than the host.

## Pitfalls

- `rungvx` without a terminal needs `</dev/null` stdin, or it stops on SIGTTIN.
- Building needs `GOSUMDB=sum.golang.org` (the toolchain download is verified); `eval/build.sh` sets it.
- Untracked files in the checkout make the build `+dirty`; keep outputs in `eval/results/` (ignored).
- Run `eval/build.sh` after every pull before running phase scripts; the scripts refuse a missing `RUNGVX`.
- With an explicit `--backend`, rungvx prints no `platform=` line; that line appears only for `auto`.
- Macs can cross-compile (`GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...`) and run platform-neutral tests; Linux-only tests and all phase scripts run on the test host.
