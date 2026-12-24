// genlogs generates a pre/post pair of synthetic log files for exercising
// log-diff: a shared baseline of templates present in both files, a set of
// templates that disappear after the release ("gone"), a set that only
// appears after the release ("new"), and a set whose relative frequency
// shifts between releases ("changed").
package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"os"
	"time"
)

type template struct {
	weight int
	gen    func(r *rand.Rand) string
}

var (
	users      = []string{"alice", "bob", "charlie", "admin", "deploy-bot", "svc-ingester", "svc-query"}
	services   = []string{"query-frontend", "ingester", "compactor", "distributor", "alertmanager", "ruler"}
	tables     = []string{"users", "orders", "sessions", "audit_log", "billing_events"}
	paths      = []string{"/etc/app/legacy-config.xml", "/var/log/app/errors.log", "/etc/app/config.yaml", "/api/v1/deprecated/export", "/tmp/dump.bin"}
	reasons    = []string{"broken pipe", "connection refused", "timeout"}
	flags      = []string{"new-dashboard", "v2-ingestion", "dark-mode", "beta-search"}
	containers = []string{"ingester", "compactor", "query-frontend", "distributor"}
)

func randIP(r *rand.Rand) string {
	return fmt.Sprintf("%d.%d.%d.%d", r.Intn(223)+1, r.Intn(256), r.Intn(256), r.Intn(256))
}

func randIPPort(r *rand.Rand) string {
	ports := []int{80, 443, 5432, 6379, 4317, 8080}
	return fmt.Sprintf("%s:%d", randIP(r), ports[r.Intn(len(ports))])
}

func randHex(r *rand.Rand, n int) string {
	const hexDigits = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = hexDigits[r.Intn(len(hexDigits))]
	}
	return string(b)
}

func randUUID(r *rand.Rand) string {
	return fmt.Sprintf("%s-%s-%s-%s-%s", randHex(r, 8), randHex(r, 4), randHex(r, 4), randHex(r, 4), randHex(r, 12))
}

func randDur(r *rand.Rand) string {
	switch r.Intn(3) {
	case 0:
		return fmt.Sprintf("%dms", r.Intn(900)+10)
	case 1:
		return fmt.Sprintf("%.2fs", r.Float64()*20+0.1)
	default:
		return fmt.Sprintf("%dµs", r.Intn(900)+10)
	}
}

func randSize(r *rand.Rand) string {
	units := []string{"KB", "MB", "GiB"}
	return fmt.Sprintf("%.1f%s", r.Float64()*900+1, units[r.Intn(len(units))])
}

func pick(r *rand.Rand, opts []string) string {
	return opts[r.Intn(len(opts))]
}

func randBool(r *rand.Rand) string {
	if r.Intn(2) == 0 {
		return "true"
	}
	return "false"
}

var base = []template{
	{10, func(r *rand.Rand) string {
		return fmt.Sprintf("[INFO] user %s authenticated via SSO from %s", pick(r, users), randIP(r))
	}},
	{6, func(r *rand.Rand) string {
		return fmt.Sprintf("[INFO] connected to database at %s", randIPPort(r))
	}},
	{5, func(r *rand.Rand) string {
		return fmt.Sprintf("[WARN] memory usage at %.1f%% for service %s", r.Float64()*90+1, pick(r, services))
	}},
	{5, func(r *rand.Rand) string {
		return fmt.Sprintf("[WARN] slow query on table %s took %s, rows_scanned=%d", pick(r, tables), randDur(r), r.Intn(20000)+100)
	}},
	{4, func(r *rand.Rand) string {
		return fmt.Sprintf("[ERROR] request %s failed: context deadline exceeded (trace_id=%s)", randUUID(r), randHex(r, 32))
	}},
}

// gone templates only appear in the pre-release file.
var gone = []template{
	{6, func(r *rand.Rand) string {
		return fmt.Sprintf("[DEBUG] xml config fallback loaded from %s", paths[0])
	}},
	{7, func(r *rand.Rand) string {
		return fmt.Sprintf("[WARN] deprecated endpoint %s called by %s - scheduled for removal", pick(r, paths), pick(r, users))
	}},
	{6, func(r *rand.Rand) string {
		return fmt.Sprintf("[INFO] legacy sync: copied %d rows from %s to replica", r.Intn(5000)+1, pick(r, tables))
	}},
	{1, func(r *rand.Rand) string {
		return fmt.Sprintf("[ERROR] failed to read config from %s EOF", pick(r, paths))
	}},
}

// newTmpl templates only appear in the post-release file.
var newTmpl = []template{
	{7, func(r *rand.Rand) string {
		return fmt.Sprintf("[WARN] circuit breaker OPEN for service %s after %d consecutive failures", pick(r, services), r.Intn(10)+3)
	}},
	{5, func(r *rand.Rand) string {
		return fmt.Sprintf("[INFO] feature flag %s evaluated to %s for user %s", pick(r, flags), randBool(r), pick(r, users))
	}},
	{2, func(r *rand.Rand) string {
		return fmt.Sprintf("[ERROR] OOM kill detected for container %s in pod app-%s - memory limit %d bytes", pick(r, containers), randHex(r, 8), (r.Intn(16)+1)*1<<30)
	}},
	{2, func(r *rand.Rand) string {
		return fmt.Sprintf("[INFO] gRPC stream opened: method=%s peer=%s", pick(r, paths), randIP(r))
	}},
	{2, func(r *rand.Rand) string {
		return fmt.Sprintf("[ERROR] failed to read config from %s too many open files", pick(r, paths))
	}},
	{3, func(r *rand.Rand) string {
		return fmt.Sprintf("[ERROR] failed to connect to cache at %s %s", randIP(r), pick(r, reasons))
	}},
}

// changed templates appear in both files but at a different relative weight,
// simulating a frequency shift across the release.
var changedPre = []template{
	{2, func(r *rand.Rand) string {
		return fmt.Sprintf("[ERROR] connection timeout to %s", randIPPort(r))
	}},
}

var changedPost = []template{
	{18, func(r *rand.Rand) string {
		return fmt.Sprintf("[ERROR] connection timeout to %s", randIPPort(r))
	}},
}

func weightedPick(r *rand.Rand, tmpls []template) template {
	total := 0
	for _, t := range tmpls {
		total += t.weight
	}
	n := r.Intn(total)
	for _, t := range tmpls {
		if n < t.weight {
			return t
		}
		n -= t.weight
	}
	return tmpls[len(tmpls)-1]
}

func writeLog(path string, lines int, start time.Time, windowSeconds int, r *rand.Rand, pool []template) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	w := bufio.NewWriter(f)
	defer w.Flush()

	for i := 0; i < lines; i++ {
		t := weightedPick(r, pool)
		ts := start.Add(time.Duration(r.Intn(windowSeconds)) * time.Second).Add(time.Duration(r.Intn(1000)) * time.Millisecond)
		fmt.Fprintf(w, "%s %s\n", ts.Format("2006-01-02T15:04:05.000Z"), t.gen(r))
	}
	return nil
}

func main() {
	lines := flag.Int("lines", 100, "number of lines to generate per file")
	seed := flag.Int64("seed", 42, "random seed, for reproducible output")
	outPre := flag.String("out-pre", "cmd/log-diff/testdata/pre_release.txt", "path to write the pre-release log file")
	outPost := flag.String("out-post", "cmd/log-diff/testdata/post_release.txt", "path to write the post-release log file")
	startStr := flag.String("start", "2026-04-01T08:00:00Z", "base timestamp for generated lines (RFC3339)")
	windowSeconds := flag.Int("window-seconds", 600, "spread generated timestamps randomly across this many seconds from start")
	flag.Parse()

	start, err := time.Parse(time.RFC3339, *startStr)
	if err != nil {
		log.Fatalf("invalid --start: %v", err)
	}

	r := rand.New(rand.NewSource(*seed))

	prePool := append(append([]template{}, base...), append(gone, changedPre...)...)
	postPool := append(append([]template{}, base...), append(newTmpl, changedPost...)...)

	if err := writeLog(*outPre, *lines, start, *windowSeconds, r, prePool); err != nil {
		log.Fatalf("writing pre-release log: %v", err)
	}
	if err := writeLog(*outPost, *lines, start, *windowSeconds, r, postPool); err != nil {
		log.Fatalf("writing post-release log: %v", err)
	}

	fmt.Printf("wrote %d lines to %s and %d lines to %s\n", *lines, *outPre, *lines, *outPost)
}
