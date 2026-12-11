package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"time"
)

// median returns the median of xs, or 0 for none.
func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// spreadPct is the range of xs as a percentage of their median.
func spreadPct(xs []float64) float64 {
	if len(xs) < 2 {
		return 0
	}
	lo, hi := xs[0], xs[0]
	for _, x := range xs[1:] {
		lo, hi = min(lo, x), max(hi, x)
	}
	return 100 * (hi - lo) / median(xs)
}

func ms(ds []time.Duration) []float64 {
	r := make([]float64, len(ds))
	for i, d := range ds {
		r[i] = float64(d.Milliseconds())
	}
	return r
}

var tflopsRe = regexp.MustCompile(`matmul: ([0-9.]+) TFLOPS`)

// parseTFLOPS returns the matmul TFLOPS printed by the GPU script.
func parseTFLOPS(out string) (float64, bool) {
	m := tflopsRe.FindStringSubmatch(out)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	return v, err == nil
}

// gpuVerdict compares gvx and host GPU runs. A gap inside the host's own
// run-to-run spread is reported as the same speed, never as above 100%.
func gpuVerdict(host, gvx []float64) string {
	h, g := median(host), median(gvx)
	d := 100 * (g - h) / h
	n := spreadPct(host)
	ad := d
	if ad < 0 {
		ad = -ad
	}
	if ad <= n {
		return fmt.Sprintf("the GPU runs at the same speed in gvx as on the host: median %.1f vs %.1f TFLOPS, a %.1f%% difference, inside the host's own run-to-run spread of %.1f%%.", g, h, d, n)
	}
	return fmt.Sprintf("the GPU ran at %.0f%% of the host in gvx: median %.1f vs %.1f TFLOPS (host run-to-run spread %.1f%%).", 100*g/h, g, h, n)
}

// startupVerdict compares startup times.
func startupVerdict(gvx, docker []time.Duration) string {
	g := median(ms(gvx))
	if len(docker) == 0 {
		return fmt.Sprintf("gvx starts in %.0f ms (median).", g)
	}
	d := median(ms(docker))
	return fmt.Sprintf("gvx starts in %.0f ms, rootless Docker in %.0f ms (median), about %.0fx faster.", g, d, d/max(g, 1))
}
