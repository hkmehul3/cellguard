// Command celllint is a zero-dependency pre-flight static analyzer for CellApp
// release manifests. It integrates into CI/presubmit pipelines with text, JSON,
// or SARIF v2.1.0 output and returns exit code 1 when any error-level rule fires.
//
//	celllint [--strict] [--format text|json|sarif] config/samples/web.yaml
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/hkmehul3/cellguard/internal/lint"
)

func main() {
	strict := flag.Bool("strict", false, "Treat warnings (such as single-replica SPOF) as errors")
	format := flag.String("format", "text", "Output format: text, json, or sarif")
	flag.Parse()

	files := flag.Args()
	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, "usage: celllint [--strict] [--format text|json|sarif] <manifest.yaml> [...]")
		os.Exit(2)
	}

	var all []lint.Manifest
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error reading %s: %v\n", path, err)
			os.Exit(2)
		}
		all = append(all, lint.ParseYAML(path, string(raw))...)
	}

	findings := lint.Check(all, lint.Options{Strict: *strict})

	switch *format {
	case "text":
		if len(findings) == 0 {
			fmt.Printf("celllint: %d manifest(s) checked, 0 issues found\n", len(all))
		} else {
			for _, f := range findings {
				fmt.Printf("%s:%d: [%s/%s] %s: %s\n", f.File, f.Line, f.Severity, f.RuleID, f.Resource, f.Message)
			}
		}
	case "json":
		out, err := json.MarshalIndent(findings, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "json error: %v\n", err)
			os.Exit(2)
		}
		fmt.Println(string(out))
	case "sarif":
		out, err := lint.FormatSARIF(findings)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sarif error: %v\n", err)
			os.Exit(2)
		}
		fmt.Println(string(out))
	default:
		fmt.Fprintf(os.Stderr, "unknown format %q (expected text, json, or sarif)\n", *format)
		os.Exit(2)
	}

	if lint.HasErrors(findings) {
		os.Exit(1)
	}
}
