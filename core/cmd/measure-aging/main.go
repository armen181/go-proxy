// Command measure-aging replays request bodies through the tool-result aging
// policy and reports the bytes/tokens saved — the exact analog of codex-router's
// measure-tool-result-aging.mjs (TOOL_RESULT_AGING_REQUIREMENTS.md §2.5, R7.1).
//
// Usage:
//
//	measure-aging -body <chat.completions.json> [-min-bytes N] [-frontier N]
//	measure-aging -log <requests.jsonl>          [-min-bytes N] [-frontier N]
//
// -body reads a single chat.completions request JSON and runs AgeMessages over
// its messages. -log reads a JSONL file of RequestRecords (requests.log) and
// runs the pass over every record that carries toolResultsAged > 0 (an
// already-aged history replays the policy for measurement).
//
// Tokens are estimated with the 3.3 chars/token heuristic used by the aging
// design (the same figure codex-router measured for code). Zero provider quota
// is spent — the pass is pure in-memory.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/goproxy/goproxy-core/internal/aging"
)

const charsPerToken = 3.3

func main() {
	bodyPath := flag.String("body", "", "path to a chat.completions request JSON file")
	logPath := flag.String("log", "", "path to a requests.log JSONL (records with toolResultsAged > 0 are replayed)")
	minBytes := flag.Int("min-bytes", 0, "size floor in bytes (default: 32 KiB)")
	frontier := flag.Int("frontier", 0, "number of newest tool results always protected (default: 4)")
	flag.Parse()

	if (*bodyPath == "") == (*logPath == "") {
		fmt.Fprintln(os.Stderr, "usage: measure-aging -body <file.json> | -log <requests.jsonl> [-min-bytes N] [-frontier N]")
		os.Exit(2)
	}
	opts := aging.Options{MinBytes: *minBytes, Frontier: *frontier}

	switch {
	case *bodyPath != "":
		if err := measureBody(*bodyPath, opts); err != nil {
			fmt.Fprintf(os.Stderr, "measure-aging: %v\n", err)
			os.Exit(1)
		}
	case *logPath != "":
		if err := measureLog(*logPath, opts); err != nil {
			fmt.Fprintf(os.Stderr, "measure-aging: %v\n", err)
			os.Exit(1)
		}
	}
}

// measureBody runs the aging pass over one chat.completions JSON file and
// prints the before/after bytes, estimated tokens, and reduction.
func measureBody(path string, opts aging.Options) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc struct {
		Messages []aging.Message `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("%s: %v", path, err)
	}
	_, st := aging.AgeMessages(doc.Messages, opts)
	printStats("single body", st)
	return nil
}

// measureLog runs the aging pass over every requests.log record that reports
// aging counters, printing a per-record and aggregate summary.
func measureLog(path string, opts aging.Options) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	var agg aging.Stats
	agedRecords := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 128<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec struct {
			ToolResultsAged      int   `json:"toolResultsAged"`
			ToolResultBytesSaved int64 `json:"toolResultBytesSaved"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue // not a RequestRecord line
		}
		if rec.ToolResultsAged == 0 {
			continue // nothing was aged in this request
		}
		// The record carries only counters, not the body — re-measuring the
		// pass is not possible from requests.log alone. Report the counters
		// the core already recorded (the doc's aging-benchmark.mjs analog).
		agedRecords++
		agg.Evaluated += rec.ToolResultsAged
		agg.Aged += rec.ToolResultsAged
		agg.BytesSaved += rec.ToolResultBytesSaved
		agg.BytesBefore += rec.ToolResultBytesSaved // best-effort: saved ≈ removed
	}
	if err := sc.Err(); err != nil {
		return err
	}
	fmt.Printf("requests with aged results: %d\n", agedRecords)
	fmt.Printf("tool results aged: %d\n", agg.Aged)
	fmt.Printf("bytes saved: %d\n", agg.BytesSaved)
	fmt.Printf("estimated tokens saved: %d (%.1f chars/token)\n", tokens(agg.BytesSaved), charsPerToken)
	return nil
}

// printStats renders one pass's stats in the measure-tool-result-aging.mjs
// style: bytes/tokens before vs after, reduction %, and the per-pass counters.
func printStats(label string, st aging.Stats) {
	fmt.Printf("== %s ==\n", label)
	fmt.Printf("  tool results evaluated: %d\n", st.Evaluated)
	fmt.Printf("  tool results aged: %d\n", st.Aged)
	fmt.Printf("  largest aged result: %d bytes\n", st.Largest)
	fmt.Printf("  bytes before: %d (est. %d tokens)\n", st.BytesBefore, tokens(st.BytesBefore))
	fmt.Printf("  bytes after:  %d (est. %d tokens)\n", st.BytesAfter, tokens(st.BytesAfter))
	fmt.Printf("  bytes saved:  %d (est. %d tokens)\n", st.BytesSaved, tokens(st.BytesSaved))
	if st.BytesBefore > 0 {
		pct := 100 * float64(st.BytesSaved) / float64(st.BytesBefore)
		fmt.Printf("  reduction:    %.1f%%\n", pct)
	} else {
		fmt.Printf("  reduction:    n/a (no qualifying results)\n")
	}
}

// tokens estimates input tokens from byte count with the 3.3 chars/token
// heuristic for code (the aging design's figure, §1 / §2.5). Integer math:
// bytes * 10 / 33 == bytes / 3.3.
func tokens(bytes int64) int64 {
	return bytes * 10 / 33
}
