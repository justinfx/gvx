// cudacheck: minimal CUDA driver API round trip through dlopen, so it needs
// no CUDA toolkit to build. Prints one line per step; exits non-zero on the
// first failure. Kernels are PTX, JIT-compiled by the driver
// (libnvidia-ptxjitcompiler), so they run on any GPU from sm_50 up.
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

typedef int CUresult;
typedef int CUdevice;
typedef void *CUcontext;
typedef unsigned long long CUdeviceptr;
typedef void *CUmodule;
typedef void *CUfunction;

// saxpy: y[i] = a*x[i] + y[i]. burn: four independent FMA chains per thread,
// iters times, then out[i] = their sum (each chain converges to 1.0).
static const char *ptx =
	".version 6.0\n.target sm_50\n.address_size 64\n"
	".visible .entry saxpy(.param .u64 px, .param .u64 py, .param .f32 pa, .param .u32 pn)\n{\n"
	" .reg .pred p; .reg .b32 r<5>; .reg .f32 f<4>; .reg .b64 rd<6>;\n"
	" ld.param.u64 rd1, [px]; ld.param.u64 rd2, [py]; ld.param.f32 f1, [pa]; ld.param.u32 r1, [pn];\n"
	" mov.u32 r2, %ctaid.x; mov.u32 r3, %ntid.x; mov.u32 r4, %tid.x; mad.lo.s32 r2, r2, r3, r4;\n"
	" setp.ge.u32 p, r2, r1; @p bra DONE;\n"
	" cvta.to.global.u64 rd1, rd1; cvta.to.global.u64 rd2, rd2;\n"
	" mul.wide.u32 rd3, r2, 4; add.s64 rd4, rd1, rd3; add.s64 rd5, rd2, rd3;\n"
	" ld.global.f32 f2, [rd4]; ld.global.f32 f3, [rd5]; fma.rn.f32 f3, f1, f2, f3; st.global.f32 [rd5], f3;\n"
	"DONE:\n ret;\n}\n"
	".visible .entry burn(.param .u64 pout, .param .u32 piters)\n{\n"
	" .reg .pred p; .reg .b32 r<7>; .reg .f32 a<6>; .reg .b64 rd<4>;\n"
	" ld.param.u64 rd1, [pout]; ld.param.u32 r6, [piters];\n"
	" mov.u32 r2, %ctaid.x; mov.u32 r3, %ntid.x; mov.u32 r4, %tid.x; mad.lo.s32 r2, r2, r3, r4;\n"
	" cvt.rn.f32.u32 a1, r4; mul.f32 a1, a1, 0f358637BD;\n"
	" add.f32 a2, a1, 0f3DCCCCCD; add.f32 a3, a1, 0f3E4CCCCD; add.f32 a4, a1, 0f3E99999A;\n"
	" mov.u32 r5, 0;\n"
	"LOOP:\n"
	" fma.rn.f32 a1, a1, 0f3F7FBE77, 0f3A83126F; fma.rn.f32 a2, a2, 0f3F7FBE77, 0f3A83126F;\n"
	" fma.rn.f32 a3, a3, 0f3F7FBE77, 0f3A83126F; fma.rn.f32 a4, a4, 0f3F7FBE77, 0f3A83126F;\n"
	" add.u32 r5, r5, 1; setp.lt.u32 p, r5, r6; @p bra LOOP;\n"
	" add.f32 a5, a1, a2; add.f32 a5, a5, a3; add.f32 a5, a5, a4;\n"
	" cvta.to.global.u64 rd1, rd1; mul.wide.u32 rd2, r2, 4; add.s64 rd3, rd1, rd2; st.global.f32 [rd3], a5;\n"
	" ret;\n}\n";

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
	CUresult (*cuCtxSynchronize)(void) = sym("cuCtxSynchronize");
	CUresult (*cuModuleLoadDataEx)(CUmodule *, const void *, unsigned, int *, void **) = sym("cuModuleLoadDataEx");
	CUresult (*cuModuleGetFunction)(CUfunction *, CUmodule, const char *) = sym("cuModuleGetFunction");
	CUresult (*cuModuleUnload)(CUmodule) = sym("cuModuleUnload");
	CUresult (*cuLaunchKernel)(CUfunction, unsigned, unsigned, unsigned, unsigned, unsigned, unsigned,
		unsigned, void *, void **, void **) = sym("cuLaunchKernel");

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

	// Kernels: JIT the PTX, check saxpy's result, then time the FMA burn.
	char jitlog[4096] = "";
	int jopt[2] = {5, 6}; // CU_JIT_ERROR_LOG_BUFFER, CU_JIT_ERROR_LOG_BUFFER_SIZE_BYTES
	void *jval[2] = {jitlog, (void *)(size_t)sizeof jitlog};
	CUmodule mod;
	double t5 = now();
	CUresult jr = cuModuleLoadDataEx(&mod, ptx, 2, jopt, jval);
	if (jr != 0) { printf("FAIL cuModuleLoadDataEx rc=%d log=%s\n", jr, jitlog); return 1; }
	double t6 = now();
	CUfunction fsaxpy, fburn;
	CHECK(cuModuleGetFunction(&fsaxpy, mod, "saxpy"), "cuModuleGetFunction saxpy");
	CHECK(cuModuleGetFunction(&fburn, mod, "burn"), "cuModuleGetFunction burn");

	unsigned nel = 1u << 20;
	size_t fb = (size_t)nel * sizeof(float);
	float *hx = malloc(fb), *hy = malloc(fb);
	for (unsigned i = 0; i < nel; i++) { hx[i] = (float)(i % 1000); hy[i] = 1.0f; }
	CUdeviceptr dx, dy;
	CHECK(cuMemAlloc(&dx, fb), "cuMemAlloc x");
	CHECK(cuMemAlloc(&dy, fb), "cuMemAlloc y");
	CHECK(cuMemcpyHtoD(dx, hx, fb), "cuMemcpyHtoD x");
	CHECK(cuMemcpyHtoD(dy, hy, fb), "cuMemcpyHtoD y");
	float a = 2.0f;
	void *sargs[] = {&dx, &dy, &a, &nel};
	CHECK(cuLaunchKernel(fsaxpy, nel / 256, 1, 1, 256, 1, 1, 0, NULL, sargs, NULL), "cuLaunchKernel saxpy");
	CHECK(cuCtxSynchronize(), "cuCtxSynchronize saxpy");
	CHECK(cuMemcpyDtoH(hy, dy, fb), "cuMemcpyDtoH y");
	for (unsigned i = 0; i < nel; i++)
		if (hy[i] != 2.0f * (float)(i % 1000) + 1.0f) { printf("FAIL saxpy mismatch at %u: %f\nel", i, hy[i]); return 1; }

	unsigned iters = 16384, blocks = 4096, threads = 256;
	void *bargs[] = {&dy, &iters};
	CHECK(cuLaunchKernel(fburn, blocks, 1, 1, threads, 1, 1, 0, NULL, bargs, NULL), "cuLaunchKernel burn warmup");
	CHECK(cuCtxSynchronize(), "cuCtxSynchronize burn warmup");
	double t7 = now();
	CHECK(cuLaunchKernel(fburn, blocks, 1, 1, threads, 1, 1, 0, NULL, bargs, NULL), "cuLaunchKernel burn");
	CHECK(cuCtxSynchronize(), "cuCtxSynchronize burn");
	double t8 = now();
	CHECK(cuMemcpyDtoH(hy, dy, fb), "cuMemcpyDtoH burn");
	if (!(hy[0] > 3.5f && hy[0] < 4.5f)) { printf("FAIL burn result %f, want about 4\n", hy[0]); return 1; }
	double flop = (double)blocks * threads * iters * 4 * 2;
	printf("OK kernel jit_ms=%.0f saxpy=ok burn_ms=%.1f gflops=%.0f\n", (t6 - t5) * 1e3, (t8 - t7) * 1e3, flop / (t8 - t7) / 1e9);
	CHECK(cuMemFree(dx), "cuMemFree x");
	CHECK(cuMemFree(dy), "cuMemFree y");
	CHECK(cuModuleUnload(mod), "cuModuleUnload");
	CHECK(cuCtxDestroy(ctx), "cuCtxDestroy");
	printf("OK done total_ms=%.0f\n", (now() - t0) * 1e3);
	return 0;
}
