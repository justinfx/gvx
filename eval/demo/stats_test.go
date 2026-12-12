package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMedian(t *testing.T) {
	for _, c := range []struct {
		in   []float64
		want float64
	}{
		{nil, 0},
		{[]float64{3}, 3},
		{[]float64{34, 31, 34, 33, 34}, 34},
		{[]float64{86.4, 87.1, 82.3, 85.0}, 85.7},
	} {
		if got := median(c.in); got < c.want-1e-9 || got > c.want+1e-9 {
			t.Errorf("median(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestGPUVerdict(t *testing.T) {
	same := gpuVerdict([]float64{86.4, 87.1, 82.3, 85.0}, []float64{87.2, 86.0, 84.9, 85.5})
	if !strings.Contains(same, "same speed") {
		t.Errorf("noise-sized gap: %q", same)
	}
	slow := gpuVerdict([]float64{86, 87, 86, 86}, []float64{70, 71, 70, 70})
	if !strings.Contains(slow, "81% of the host") {
		t.Errorf("real gap: %q", slow)
	}
}

func TestParseTFLOPS(t *testing.T) {
	v, ok := parseTFLOPS("  gpu0: X\n  fp16 matmul: 87.2 TFLOPS\n")
	if !ok || v != 87.2 {
		t.Fatalf("got %v %v", v, ok)
	}
	if _, ok := parseTFLOPS("error"); ok {
		t.Fatal("parsed nothing as a number")
	}
}

func TestStartupVerdict(t *testing.T) {
	g := []time.Duration{33 * time.Millisecond, 34 * time.Millisecond, 33 * time.Millisecond}
	d := []time.Duration{451 * time.Millisecond, 470 * time.Millisecond, 443 * time.Millisecond}
	if s := startupVerdict(g, d); !strings.Contains(s, "33 ms") || !strings.Contains(s, "451 ms") || !strings.Contains(s, "14x") {
		t.Errorf("got %q", s)
	}
}

func TestDisplayCommand(t *testing.T) {
	got := displayCommand([]string{"/e/bin/rungvx", "run", "--mount", "type=bind,src=/proj,dst=/proj,readonly", "-e", "PATH=/a:/b",
		"-v", "/usr/lib/x/libcuda.so:/usr/lib/libcuda.so.1:ro", "img", "sh", "-c", `echo "hi"; ls 'a b'`}, "/e")
	want := `$ /e/bin/rungvx run --mount /proj -e PATH=... img sh -c 'echo "hi"; ls '\''a b'\''' (+ 1 host driver files)`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestCheckWritable(t *testing.T) {
	if checkWritable("/projects/x", "/projects") == nil || checkWritable("/projects", "/projects") == nil {
		t.Error("allowed a path inside the prefix")
	}
	if checkWritable("/projectsx/a", "/projects") != nil {
		t.Error("refused a sibling of the prefix")
	}
}

func TestPerfVerdict(t *testing.T) {
	s := func(ms ...int) []time.Duration {
		var r []time.Duration
		for _, m := range ms {
			r = append(r, time.Duration(m)*time.Millisecond)
		}
		return r
	}
	if v := perfVerdict("loop", s(2000, 2100, 2050), s(2080, 2120, 2060)); !strings.Contains(v, "about the same") {
		t.Errorf("close timings: %q", v)
	}
	v := perfVerdict("starts", s(300, 310, 305), s(900, 950, 920))
	if !strings.Contains(v, "305 ms") || !strings.Contains(v, "920 ms") || !strings.Contains(v, "3.0x") || !strings.Contains(v, "615 ms more") {
		t.Errorf("slow timings: %q", v)
	}
}

func TestAtoiAfter(t *testing.T) {
	if n := atoiAfter("x\nprocesses visible: 4\n", "processes visible: "); n != 4 {
		t.Errorf("got %d", n)
	}
	if n := atoiAfter("nothing", "processes visible: "); n != -1 {
		t.Errorf("got %d", n)
	}
}

func TestFirstDiff(t *testing.T) {
	if _, _, same := firstDiff("a\nb\n", "a\nb"); !same {
		t.Error("equal outputs differ")
	}
	if h, g, same := firstDiff("a\nb\nc", "a\nx\nc"); same || h != "b" || g != "x" {
		t.Errorf("got %q %q %v", h, g, same)
	}
	if h, g, same := firstDiff("a", "a\nextra"); same || h != "" || g != "extra" {
		t.Errorf("got %q %q %v", h, g, same)
	}
}

func TestWithBackend(t *testing.T) {
	got := strings.Join(withBackend([]string{"/b/rungvx", "run", "-net=none", "img", "true"}, "kvm"), " ")
	if got != "/b/rungvx run --backend=kvm -net=none img true" {
		t.Errorf("got %q", got)
	}
	in := []string{"/b/rungvx", "run", "img"}
	_ = withBackend(in, "kvm")
	if len(in) != 3 || in[2] != "img" {
		t.Errorf("withBackend changed its input: %q", in)
	}
}

func TestBackendVerdicts(t *testing.T) {
	d := func(ms ...int) []time.Duration {
		var r []time.Duration
		for _, m := range ms {
			r = append(r, time.Duration(m)*time.Millisecond)
		}
		return r
	}
	bt := bTimes{host: d(2000, 2000, 2000), gvx: map[string][]time.Duration{"systrap": d(5000, 5100, 5050), "kvm": d(3000, 3100, 3050)}}
	v := backendVerdicts("import torch", bt, []string{"systrap", "kvm"})
	if !strings.HasPrefix(v, "import torch:\n• systrap: host 2.00 s, gvx 5.05 s") || !strings.Contains(v, "\n• kvm: host 2.00 s, gvx 3.05 s") {
		t.Errorf("got %q", v)
	}
}

func TestBullets(t *testing.T) {
	if got := bullets("Startup:", []string{"systrap: 30 ms."}); got != "Startup: systrap: 30 ms." {
		t.Errorf("one item: %q", got)
	}
	if got := bullets("Startup:", []string{"systrap: 30 ms.", "kvm: 120 ms."}); got != "Startup:\n• systrap: 30 ms.\n• kvm: 120 ms." {
		t.Errorf("two items: %q", got)
	}
}

func TestParseEntries(t *testing.T) {
	out := "noise\ndemo: /p/x has 12 entries: a b c\ndemo: wrote /p/x/m\n"
	if got := parseEntries(out); got != 12 {
		t.Fatalf("parseEntries = %d, want 12", got)
	}
	if got := parseEntries("bwrap: failed\n"); got != -1 {
		t.Fatalf("parseEntries without a count = %d, want -1", got)
	}
}

func TestPickCacheDir(t *testing.T) {
	tmp := t.TempDir()
	if got, _ := pickCacheDir("/set", "/local/c", "/home/u", tmp, "/nowrite"); got != "/set" {
		t.Fatalf("site setting ignored: %s", got)
	}
	if got, _ := pickCacheDir("", "/local/c", "/home/u", tmp, "/nowrite"); got != "" {
		t.Fatalf("XDG outside home ignored: %s", got)
	}
	got, err := pickCacheDir("", "/home/u/.cache", "/home/u", tmp, "/nowrite")
	if err != nil || !strings.HasPrefix(got, mustReal(t, tmp)+"/gvx-demo-cache-") {
		t.Fatalf("XDG in home should fall back to SAFE_TMP: %s %v", got, err)
	}
	if _, err := pickCacheDir("", "", "/home/u", "", ""); err == nil {
		t.Fatal("no safe place should be an error, not the home dir")
	}
}

func mustReal(t *testing.T, p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestWithCache(t *testing.T) {
	c := t.TempDir()
	e := newEnv(&Config{GVX: "/b/rungvx", CacheDir: c})
	got := strings.Join(e.withCache([]string{"/b/rungvx", "run", "img"}), " ")
	if got != "/b/rungvx run -cache-dir "+c+" img" {
		t.Fatalf("withCache = %q", got)
	}
	if got := strings.Join(e.withCache([]string{"stat", "run"}), " "); got != "stat run" {
		t.Fatalf("non-gvx command changed: %q", got)
	}
}

func TestParseIDsAndShim(t *testing.T) {
	out := "demo: groups: 295, shown as 65534: 1, new file group 1032 (primary 1032)\ndemo: wtX resolves to /vol/bin/wtX\n"
	r := ephRun{ids: parseIDs(out), shim: parseShim(out, "wtX")}
	if !r.ids.ok || r.ids.groups != 295 || r.ids.nobody != 1 || r.ids.fileGid != "1032" || r.ids.primary != 1032 {
		t.Fatalf("parseIDs = %+v", r.ids)
	}
	got := strings.Join(idItems(r, 298, "wtX", "/vol/bin"), " | ")
	want := "294 of your 298 groups keep their ids; the other 4 show as nobody (65534) | new files get your primary group (1032) | inside the sandbox, wtX runs the shim: /vol/bin/wtX is the shim mounted over the host's /vol/bin"
	if got != want {
		t.Fatalf("idItems =\n%s\nwant\n%s", got, want)
	}
	r.shim = "/other/bin/wtX"
	if got := idItems(r, 298, "wtX", "/vol/bin"); got[len(got)-1] != "inside the sandbox, wtX runs the real host tool /other/bin/wtX (no shim covers that directory), not the shim mounted over /vol/bin" {
		t.Fatalf("not-shim case: %q", got[len(got)-1])
	}
	if parseIDs("bwrap: error\n").ok {
		t.Fatal("parseIDs without the line should not be ok")
	}
}

func TestShimsFirst(t *testing.T) {
	got := strings.Join(shimsFirst([]string{"-e", "PATH=/a:/b", "-e", "X=1"}, []string{"/s"}), " ")
	if got != "-e PATH=/s:/a:/b -e X=1" {
		t.Fatalf("shimsFirst = %q", got)
	}
}
