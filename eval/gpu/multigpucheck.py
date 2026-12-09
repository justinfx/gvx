"""Multi-GPU PyTorch checks for eval/phase10-multigpu.sh.

Usage: multigpucheck.py devices | p2p | nccl

Prints one line per step: "OK <step> key=value ..." or "FAIL <step> <error>".
  devices  count, name and UUID of every visible GPU (honors
           CUDA_VISIBLE_DEVICES).
  p2p      peer access matrix and a device to device copy between each pair.
  nccl     NCCL all_reduce across all visible GPUs, one process per GPU,
           at several sizes; reports bus bandwidth as nccl-tests does.
"""

import os
import sys
import tempfile
import time


def ms(t0):
    return round((time.perf_counter() - t0) * 1000, 1)


def ok(label, **kv):
    print(f"OK {label} " + " ".join(f"{k}={v}" for k, v in kv.items()), flush=True)


def fail(name, e):
    print(f"FAIL {name} {type(e).__name__}: {str(e)[:200]}", flush=True)


def devices():
    import torch

    n = torch.cuda.device_count()
    ok("count", n=n, visible=os.environ.get("CUDA_VISIBLE_DEVICES", "all"))
    for i in range(n):
        p = torch.cuda.get_device_properties(i)
        uuid = str(getattr(p, "uuid", "?"))
        torch.zeros(1, device=f"cuda:{i}")
        ok(f"dev{i}", name=p.name.replace(" ", "_"), uuid=uuid[:13], mem_gib=round(p.total_memory / 2**30, 1))


def p2p():
    import torch

    n = torch.cuda.device_count()
    mb = 256
    for a in range(n):
        for b in range(n):
            if a == b:
                continue
            name = f"p2p{a}{b}"
            try:
                access = torch.cuda.can_device_access_peer(a, b)
                x = torch.ones(mb * 2**20 // 4, device=f"cuda:{a}")
                y = torch.empty_like(x, device=f"cuda:{b}")
                y.copy_(x)
                torch.cuda.synchronize(a)
                torch.cuda.synchronize(b)
                t0 = time.perf_counter()
                for _ in range(5):
                    y.copy_(x)
                torch.cuda.synchronize(a)
                torch.cuda.synchronize(b)
                dt = time.perf_counter() - t0
                good = bool(torch.equal(y.cpu()[:1024], x.cpu()[:1024]))
                ok(name, peer_access=access, gbs=round(5 * mb / 1024 / dt, 2), correct=good)
            except Exception as e:
                fail(name, e)


def _nccl_worker(rank, world, init_file, sizes, q):
    import faulthandler
    faulthandler.enable(all_threads=True)
    import torch
    import torch.distributed as dist

    try:
        torch.cuda.set_device(rank)
        t0 = time.perf_counter()
        dist.init_process_group("nccl", init_method=f"file://{init_file}", rank=rank, world_size=world)
        x = torch.ones(1, device="cuda")
        dist.all_reduce(x)
        torch.cuda.synchronize()
        init_ms = ms(t0)
        if x.item() != world:
            raise RuntimeError(f"all_reduce sum {x.item()} != {world}")
        rows = []
        for size in sizes:
            t = torch.ones(size // 4, device="cuda")
            for _ in range(2):
                dist.all_reduce(t)
            torch.cuda.synchronize()
            iters = 10
            t0 = time.perf_counter()
            for _ in range(iters):
                dist.all_reduce(t)
            torch.cuda.synchronize()
            dt = (time.perf_counter() - t0) / iters
            busbw = size / dt * 2 * (world - 1) / world / 1e9
            rows.append((size, round(dt * 1e6, 1), round(busbw, 2)))
        dist.destroy_process_group()
        q.put((rank, None, init_ms, rows))
    except Exception as e:
        q.put((rank, f"{type(e).__name__}: {str(e)[:200]}", 0, []))


def nccl():
    import torch
    import torch.multiprocessing as mp

    # NCCL_WORLD set: the parent never touches CUDA before it starts the
    # workers (no cuInit, no device mappings to carry across fork).
    world = int(os.environ["NCCL_WORLD"]) if os.environ.get("NCCL_WORLD") else torch.cuda.device_count()
    ok("torch_from", path=os.path.dirname(os.path.dirname(torch.__file__)))
    if world < 2:
        ok("nccl_skip", gpus=world)
        return
    sizes = [1 << 20, 16 << 20, 128 << 20]
    init_file = os.path.join(tempfile.mkdtemp(), "nccl-init")
    ctx = mp.get_context("spawn")
    q = ctx.Queue()
    procs = [ctx.Process(target=_nccl_worker, args=(r, world, init_file, sizes, q)) for r in range(world)]
    t0 = time.perf_counter()
    for p in procs:
        p.start()
    results = {}
    for _ in procs:
        try:
            rank, err, init_ms, rows = q.get(timeout=300)
        except Exception as e:
            fail("nccl", e)
            break
        results[rank] = (err, init_ms, rows)
    for p in procs:
        p.join(timeout=30)
        if p.is_alive():
            p.kill()
    errs = [f"rank{r}: {v[0]}" for r, v in sorted(results.items()) if v[0]]
    if errs or len(results) != world:
        fail("nccl", RuntimeError("; ".join(errs) or f"{len(results)}/{world} ranks reported"))
        return
    err, init_ms, rows = results[0]
    ok("nccl_init", world=world, ms=init_ms, total_ms=ms(t0))
    for size, us, busbw in rows:
        ok(f"allreduce_{size >> 20}mb", us=us, busbw_gbs=busbw)
    ok("nccl_workers", exitcodes=",".join(str(p.exitcode) for p in procs))


def main():
    import faulthandler
    faulthandler.enable(all_threads=True)
    mode = sys.argv[1] if len(sys.argv) > 1 else "devices"
    os.environ.setdefault("NCCL_DEBUG", "WARN")
    fn = {"devices": devices, "p2p": p2p, "nccl": nccl}.get(mode)
    if fn is None:
        print(f"FAIL usage unknown mode {mode}")
        sys.exit(2)
    try:
        fn()
    except Exception as e:
        fail(mode, e)
        sys.exit(1)
    ok("end", mode=mode)


if __name__ == "__main__":
    main()
