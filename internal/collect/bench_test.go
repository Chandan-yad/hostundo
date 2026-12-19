package collect

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Chandan-yad/hostundo/internal/snapshot"
)

// Benchmarks for "measure snapshot time and memory on a big host" (issue #18). They need no
// root, Docker or systemd, so they run anywhere:
//
//	go test ./internal/collect -run '^$' -bench . -benchmem
//
// BenchmarkFilesCollect measures the one collector whose cost grows with the number of files
// on the host (it reads and hashes every file under /etc), which is the cost issue #8
// (reading files in parallel) would attack. The parser benchmarks synthesize the output a
// big host would produce, to show whether a hundred containers or a few thousand packages
// matter at all next to that. scripts/bench-snap.sh measures the whole `hostundo snap`
// command, with real /usr/bin/time peak memory, on a throwaway host built to the same sizes.

var benchSink int

// benchTree makes n small uniquely-contented files (so blob storage cannot deduplicate them
// away) spread over subdirectories, like a real /etc. It returns the root and the total bytes.
func benchTree(b *testing.B, n int) (string, int64) {
	b.Helper()
	root := filepath.Join(b.TempDir(), "etc")
	if err := os.Mkdir(root, 0o755); err != nil {
		b.Fatal(err)
	}
	line := strings.Repeat("hostundo bench config line\n", 16) // about 430 bytes per file
	var total int64
	for i := 0; i < n; i++ {
		dir := filepath.Join(root, fmt.Sprintf("d%03d", i/200))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		data := []byte(fmt.Sprintf("%s# file %d\n", line, i))
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%06d.conf", i)), data, 0o644); err != nil {
			b.Fatal(err)
		}
		total += int64(len(data))
	}
	return root, total
}

func benchEnv(b *testing.B, root string, saveBlobs bool) *Env {
	b.Helper()
	base := b.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		b.Fatal(err)
	}
	store, err := snapshot.Open(filepath.Join(base, "store"))
	if err != nil {
		b.Fatal(err)
	}
	return &Env{FileRoots: []string{root}, Store: store, SaveBlobs: saveBlobs,
		Has: func(string) bool { return false }}
}

// BenchmarkFilesCollect records a synthetic /etc. The "store" variants match `hostundo snap`
// (contents are kept, first iteration writes every blob, later ones hash and find them already
// stored); the "hash-only" variants match diff/guard, which only hash. Re-run a files change
// (issue #8) against both.
func BenchmarkFilesCollect(b *testing.B) {
	for _, n := range []int{100, 2000, 20000} {
		root, total := benchTree(b, n)
		for _, tc := range []struct {
			name      string
			saveBlobs bool
		}{{"store", true}, {"hash-only", false}} {
			b.Run(fmt.Sprintf("%d-files/%s", n, tc.name), func(b *testing.B) {
				env := benchEnv(b, root, tc.saveBlobs)
				ctx := context.Background()
				b.ReportMetric(float64(n), "files/op")
				b.SetBytes(total)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					items, err := files{}.Collect(ctx, env)
					if err != nil {
						b.Fatal(err)
					}
					benchSink = len(items)
				}
			})
		}
	}
}

// BenchmarkParsePackages parses dpkg-query output for a host with a few thousand packages:
// one command, a few hundred KiB of text.
func BenchmarkParsePackages(b *testing.B) {
	var out strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&out, "ii\tpkg-%d\t1.%d.3-4\n", i, i%10)
	}
	text := out.String()
	b.ReportMetric(3000, "packages/op")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchSink = len(parsePackages(text, "apt"))
	}
}

// BenchmarkParseDocker parses docker inspect output for a hundred containers: one command on
// the host, so the cost is JSON decoding plus a map entry per container.
func BenchmarkParseDocker(b *testing.B) {
	var out strings.Builder
	out.WriteString("[")
	for i := 0; i < 100; i++ {
		if i > 0 {
			out.WriteString(",")
		}
		fmt.Fprintf(&out, `{"Name":"/hu-bench-%d","Config":{"Image":"alpine:latest",`+
			`"Env":["HU_BENCH=%d"],"Cmd":["sleep","infinity"],"Labels":{}},`+
			`"State":{"Status":"running"},"HostConfig":{"RestartPolicy":{"Name":"no"},`+
			`"NetworkMode":"bridge","PortBindings":{},"Mounts":[]}}`, i, i)
	}
	out.WriteString("]")
	data := []byte(out.String())
	b.ReportMetric(100, "containers/op")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		items, err := parseDocker(data)
		if err != nil {
			b.Fatal(err)
		}
		benchSink = len(items)
	}
}

// BenchmarkParseSystemd parses systemctl output for a thousand units.
func BenchmarkParseSystemd(b *testing.B) {
	var files, units strings.Builder
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&files, "svc-%d.service enabled\n", i)
		fmt.Fprintf(&units, "svc-%d.service loaded active running Synthesized service %d\n", i, i)
	}
	b.ReportMetric(1000, "units/op")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchSink = len(parseSystemd(files.String(), units.String()))
	}
}
