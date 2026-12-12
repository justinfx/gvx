package main

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

// runPlain prints every step, its output and its result, then a summary.
func runPlain(e *Env, steps []*Step) {
	color := term.IsTerminal(int(os.Stdout.Fd()))
	paint := func(code, s string) string {
		if !color {
			return s
		}
		return "\x1b[" + code + "m" + s + "\x1b[0m"
	}
	var results []Result
	for i, s := range steps {
		fmt.Printf("\n%s\n", paint("1", fmt.Sprintf("== %d. %s ==", i+1, s.Title)))
		fmt.Printf("%s %s\n\n", paint("1", "What this shows:"), s.What)
		ctx := e.Begin()
		r := s.Run(ctx, func(k LineKind, t string) {
			if k == KindStatus {
				return
			}
			if k == KindCmd {
				t = paint("2", t)
			}
			fmt.Println(t)
		})
		label := paint("32", "Result:")
		if !r.OK {
			label = paint("33", "Note:")
		}
		fmt.Printf("\n%s %s\n", label, r.Text)
		results = append(results, r)
	}
	fmt.Printf("\n%s\n", paint("1", "== Summary =="))
	for _, r := range results {
		fmt.Println("- " + strings.TrimSpace(r.Text))
	}
}
