"""Small PyTorch GPU check for eval/phase9-torch.sh.

Prints one line per step: "OK <step> key=value ..." or "FAIL <step> <error>".
Steps: init, matmul (cuBLAS), conv (cuDNN), train (a few optimizer steps of a
small CNN on random data), small_ops (many tiny kernel launches, to show the
per-call cost), pinned (pinned host memory copies).
"""

import sys
import time


def ms(t0):
    return round((time.perf_counter() - t0) * 1000, 1)


def step(name, fn):
    t0 = time.perf_counter()
    try:
        extra = fn() or {}
    except Exception as e:  # report and keep going
        print(f"FAIL {name} {type(e).__name__}: {str(e)[:200]}", flush=True)
        return False
    kv = " ".join(f"{k}={v}" for k, v in extra.items())
    print(f"OK {name} ms={ms(t0)} {kv}".rstrip(), flush=True)
    return True


def main():
    t0 = time.perf_counter()
    import torch
    import torch.nn as nn

    print(f"OK import ms={ms(t0)} torch={torch.__version__} cuda={torch.version.cuda}", flush=True)
    dev = torch.device("cuda")

    def init():
        torch.zeros(1, device=dev)
        torch.cuda.synchronize()
        return {"name": torch.cuda.get_device_name(0).replace(" ", "_"),
                "cudnn": torch.backends.cudnn.version()}

    if not step("init", init):
        return 1

    def matmul():
        a = torch.randn(4096, 4096, device=dev)
        b = torch.randn(4096, 4096, device=dev)
        torch.cuda.synchronize()
        t = time.perf_counter()
        n = 20
        for _ in range(n):
            c = a @ b
        torch.cuda.synchronize()
        dt = time.perf_counter() - t
        ref = (a[:64].cpu() @ b[:, :64].cpu())
        err = (c[:64, :64].cpu() - ref).abs().max().item()
        return {"tflops": round(2 * 4096**3 * n / dt / 1e12, 2), "maxerr": f"{err:.3g}"}

    def conv():
        m = nn.Conv2d(64, 128, 3, padding=1).to(dev)
        x = torch.randn(64, 64, 128, 128, device=dev)
        torch.backends.cudnn.benchmark = True
        y = m(x)
        torch.cuda.synchronize()
        return {"shape": "x".join(map(str, y.shape))}

    def train():
        model = nn.Sequential(
            nn.Conv2d(3, 32, 3, padding=1), nn.ReLU(), nn.MaxPool2d(2),
            nn.Conv2d(32, 64, 3, padding=1), nn.ReLU(), nn.AdaptiveAvgPool2d(1),
            nn.Flatten(), nn.Linear(64, 10)).to(dev)
        opt = torch.optim.SGD(model.parameters(), lr=0.1)
        x = torch.randn(256, 3, 64, 64, device=dev)
        y = torch.randint(0, 10, (256,), device=dev)
        lossf = nn.CrossEntropyLoss()
        first = None
        steps = 50
        torch.cuda.synchronize()
        t = time.perf_counter()
        for _ in range(steps):
            opt.zero_grad()
            loss = lossf(model(x), y)
            loss.backward()
            opt.step()
            if first is None:
                first = loss.item()
        torch.cuda.synchronize()
        last = loss.item()
        if not last < first:
            raise RuntimeError(f"loss did not drop {first:.3f} -> {last:.3f}")
        return {"steps": steps, "step_ms": round((time.perf_counter() - t) * 1000 / steps, 2),
                "loss": f"{first:.3f}->{last:.3f}"}

    def small_ops():
        x = torch.zeros(16, device=dev)
        n = 20000
        torch.cuda.synchronize()
        t = time.perf_counter()
        for _ in range(n):
            x.add_(1)
        torch.cuda.synchronize()
        dt = time.perf_counter() - t
        if x[0].item() != n:
            raise RuntimeError("wrong sum")
        return {"n": n, "us_per_launch": round(dt / n * 1e6, 2)}

    def pinned():
        mb = 256
        h = torch.empty(mb * 2**20, dtype=torch.uint8).pin_memory()
        h.random_(0, 255)
        torch.cuda.synchronize()
        t = time.perf_counter()
        d = h.to(dev, non_blocking=True)
        torch.cuda.synchronize()
        htod = mb / 1024 / (time.perf_counter() - t)
        back = torch.empty_like(h).pin_memory()
        t = time.perf_counter()
        back.copy_(d, non_blocking=True)
        torch.cuda.synchronize()
        dtoh = mb / 1024 / (time.perf_counter() - t)
        if not torch.equal(h, back):
            raise RuntimeError("round trip mismatch")
        return {"mb": mb, "htod_gbs": round(htod, 2), "dtoh_gbs": round(dtoh, 2)}

    ok = all([step("matmul", matmul), step("conv", conv), step("train", train),
              step("small_ops", small_ops), step("pinned", pinned)])
    print(f"{'OK' if ok else 'FAIL'} done total_ms={ms(t0)}", flush=True)
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
