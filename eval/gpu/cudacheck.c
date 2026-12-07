// cudacheck: minimal CUDA driver API round trip through dlopen, so it needs
// no CUDA toolkit to build. Prints one line per step; exits non-zero on the
// first failure.
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

typedef int CUresult;
typedef int CUdevice;
typedef void *CUcontext;
typedef unsigned long long CUdeviceptr;

static void *lib;
static void *sym(const char *n) {
	void *p = dlsym(lib, n);
	if (!p) { printf("FAIL dlsym %s\n", n); exit(2); }
	return p;
}
#define CHECK(call, what) do { CUresult r_ = (call); if (r_ != 0) { printf("FAIL %s rc=%d\n", what, r_); return 1; } } while (0)

static double now(void) { struct timespec t; clock_gettime(CLOCK_MONOTONIC, &t); return t.tv_sec + t.tv_nsec / 1e9; }

int main(int argc, char **argv) {
	size_t mb = argc > 1 ? (size_t)atol(argv[1]) : 256;
	double t0 = now();
	lib = dlopen("libcuda.so.1", RTLD_NOW);
	if (!lib) { printf("FAIL dlopen %s\n", dlerror()); return 2; }
	CUresult (*cuInit)(unsigned) = sym("cuInit");
	CUresult (*cuDriverGetVersion)(int *) = sym("cuDriverGetVersion");
	CUresult (*cuDeviceGetCount)(int *) = sym("cuDeviceGetCount");
	CUresult (*cuDeviceGet)(CUdevice *, int) = sym("cuDeviceGet");
	CUresult (*cuDeviceGetName)(char *, int, CUdevice) = sym("cuDeviceGetName");
	CUresult (*cuCtxCreate)(CUcontext *, unsigned, CUdevice) = sym("cuCtxCreate_v2");
	CUresult (*cuMemAlloc)(CUdeviceptr *, size_t) = sym("cuMemAlloc_v2");
	CUresult (*cuMemsetD8)(CUdeviceptr, unsigned char, size_t) = sym("cuMemsetD8_v2");
	CUresult (*cuMemcpyHtoD)(CUdeviceptr, const void *, size_t) = sym("cuMemcpyHtoD_v2");
	CUresult (*cuMemcpyDtoH)(void *, CUdeviceptr, size_t) = sym("cuMemcpyDtoH_v2");
	CUresult (*cuMemFree)(CUdeviceptr) = sym("cuMemFree_v2");
	CUresult (*cuCtxDestroy)(CUcontext) = sym("cuCtxDestroy_v2");

	CHECK(cuInit(0), "cuInit");
	int ver = 0, n = 0;
	CHECK(cuDriverGetVersion(&ver), "cuDriverGetVersion");
	CHECK(cuDeviceGetCount(&n), "cuDeviceGetCount");
	CUdevice d; char name[128];
	CHECK(cuDeviceGet(&d, 0), "cuDeviceGet");
	CHECK(cuDeviceGetName(name, sizeof name, d), "cuDeviceGetName");
	CUcontext ctx;
	CHECK(cuCtxCreate(&ctx, 0, d), "cuCtxCreate");
	double t1 = now();
	printf("OK init cuda=%d devices=%d name=%s init_ms=%.0f\n", ver, n, name, (t1 - t0) * 1e3);

	size_t bytes = mb << 20;
	unsigned char *h = malloc(bytes), *back = malloc(bytes);
	for (size_t i = 0; i < bytes; i++) h[i] = (unsigned char)(i * 7);
	CUdeviceptr dp;
	CHECK(cuMemAlloc(&dp, bytes), "cuMemAlloc");
	double t2 = now();
	CHECK(cuMemcpyHtoD(dp, h, bytes), "cuMemcpyHtoD");
	double t3 = now();
	CHECK(cuMemcpyDtoH(back, dp, bytes), "cuMemcpyDtoH");
	double t4 = now();
	if (memcmp(h, back, bytes) != 0) { printf("FAIL roundtrip mismatch\n"); return 1; }
	CHECK(cuMemsetD8(dp, 0x5a, bytes), "cuMemsetD8");
	CHECK(cuMemcpyDtoH(back, dp, 4096), "cuMemcpyDtoH memset");
	for (int i = 0; i < 4096; i++) if (back[i] != 0x5a) { printf("FAIL memset mismatch\n"); return 1; }
	printf("OK copy mb=%zu htod_gbs=%.2f dtoh_gbs=%.2f\n", mb, bytes / (t3 - t2) / 1e9, bytes / (t4 - t3) / 1e9);
	CHECK(cuMemFree(dp), "cuMemFree");
	CHECK(cuCtxDestroy(ctx), "cuCtxDestroy");
	printf("OK done total_ms=%.0f\n", (now() - t0) * 1e3);
	return 0;
}
