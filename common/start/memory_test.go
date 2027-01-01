package start

import (
	"bytes"
	"io/fs"
	"log/slog"
	"math"
	"runtime/debug"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	self2 = "proc/self/cgroup"
	v2    = "sys/fs/cgroup/"
	v1    = "sys/fs/cgroup/memory/"
)

// files is a tree of the files of a host, by name and content. A name that ends in "/" is a directory, which cannot be read as a file.
func files(pairs map[string]string) fs.FS {
	tree := fstest.MapFS{}
	for name, content := range pairs {
		if dir, ok := strings.CutSuffix(name, "/"); ok {
			tree[dir] = &fstest.MapFile{Mode: fs.ModeDir}
			continue
		}
		tree[name] = &fstest.MapFile{Data: []byte(content)}
	}
	return tree
}

func TestMemoryLimit(t *testing.T) {
	const gib = 1 << 30
	for name, c := range map[string]struct {
		files  map[string]string
		bytes  int64
		source string
	}{
		"nothing there at all": {},
		"no limit file":        {files: map[string]string{self2: "0::/a\n"}},
		"version 2": {
			files: map[string]string{self2: "0::/a/b\n", v2 + "a/b/memory.max": "4294967296\n"},
			bytes: 3 * gib, source: "/" + v2 + "a/b/memory.max",
		},
		"version 1": {
			files: map[string]string{self2: "12:cpu,cpuacct:/x\n4:memory:/a/b\n", v1 + "a/b/memory.limit_in_bytes": "4294967296\n"},
			bytes: 3 * gib, source: "/" + v1 + "a/b/memory.limit_in_bytes",
		},
		"version 2, a smaller parent": {
			files: map[string]string{self2: "0::/a/b\n", v2 + "a/b/memory.max": "8589934592", v2 + "a/memory.max": "4294967296"},
			bytes: 3 * gib, source: "/" + v2 + "a/memory.max",
		},
		"version 1, the mount is the smallest": {
			files: map[string]string{
				self2: "4:memory:/a\n", v1 + "a/memory.limit_in_bytes": "8589934592", v1 + "memory.limit_in_bytes": "4294967296",
			},
			bytes: 3 * gib, source: "/" + v1 + "memory.limit_in_bytes",
		},
		"version 2, max": {files: map[string]string{self2: "0::/a\n", v2 + "a/memory.max": "max\n", v2 + "memory.max": "max\n"}},
		"version 1, the huge number": {
			files: map[string]string{self2: "4:memory:/a\n", v1 + "a/memory.limit_in_bytes": "9223372036854771712\n"},
		},
		"2^50 is no limit": {files: map[string]string{self2: "0::/\n", v2 + "memory.max": "1125899906842624"}},
		"no number": {
			files: map[string]string{self2: "0::/a\n", v2 + "a/memory.max": "lots", v2 + "memory.max": "4294967296"},
			bytes: 3 * gib, source: "/" + v2 + "memory.max",
		},
		"version 2, the path of the host": {
			files: map[string]string{self2: "0::/system.slice/docker-1.scope\n", v2 + "memory.max": "4294967296"},
			bytes: 3 * gib, source: "/" + v2 + "memory.max",
		},
		"version 1, the path of the host": {
			files: map[string]string{self2: "4:memory:/docker/0123\n", v1 + "memory.limit_in_bytes": "4294967296"},
			bytes: 3 * gib, source: "/" + v1 + "memory.limit_in_bytes",
		},
		"version 2, a file that cannot be read": {
			files: map[string]string{self2: "0::/a\n", v2 + "a/memory.max/": "", v2 + "memory.max": "4294967296"},
			bytes: 3 * gib, source: "/" + v2 + "memory.max",
		},
		"version 1, a file that cannot be read": {
			files: map[string]string{self2: "4:memory:/a\n", v1 + "a/memory.limit_in_bytes/": "", v1 + "memory.limit_in_bytes": "4294967296"},
			bytes: 3 * gib, source: "/" + v1 + "memory.limit_in_bytes",
		},
		"a path that leaves the mount": {files: map[string]string{self2: "0::/../..\n", v2 + "memory.max": "4294967296"}},
		"a sibling outside the namespace": {
			files: map[string]string{self2: "4:memory:/../a\n", v1 + "memory.limit_in_bytes": "4294967296"},
		},
		"a group whose name begins with dots": {
			files: map[string]string{self2: "0::/..a\n", v2 + "..a/memory.max": "4294967296"},
			bytes: 3 * gib, source: "/" + v2 + "..a/memory.max",
		},
		"0 is no limit": {
			files: map[string]string{self2: "0::/a\n", v2 + "a/memory.max": "0\n", v2 + "memory.max": "4294967296"},
			bytes: 3 * gib, source: "/" + v2 + "memory.max",
		},
		"both versions at once": {
			files: map[string]string{
				self2:                          "4:memory:/a\n0::/b\n",
				v1 + "a/memory.limit_in_bytes": "4294967296",
				v2 + "b/memory.max":            "8589934592",
			},
			bytes: 3 * gib, source: "/" + v1 + "a/memory.limit_in_bytes",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var set []int64
			var out bytes.Buffer
			got, source := memoryLimit(slog.New(slog.NewTextHandler(&out, nil)), files(c.files),
				func(string) string { return "" },
				func(n int64) int64 { set = append(set, n); return math.MaxInt64 })
			if got != c.bytes || source != c.source {
				t.Errorf("%d from %q, want %d from %q", got, source, c.bytes, c.source)
			}
			if c.source == "" && len(set) != 0 || c.source != "" && (len(set) != 1 || set[0] != c.bytes) {
				t.Errorf("set %v", set)
			}
			if n := strings.Count(out.String(), "\n"); n != 1 {
				t.Errorf("%d log lines: %s", n, out.String())
			}
		})
	}
}

func TestMemoryLimitVariableWins(t *testing.T) {
	tree := files(map[string]string{self2: "0::/\n", v2 + "memory.max": "8589934592"})
	for _, inForce := range []int64{1 << 20, 1 << 40, math.MaxInt64} {
		var out bytes.Buffer
		got, source := memoryLimit(slog.New(slog.NewTextHandler(&out, nil)), tree,
			func(string) string { return "1MiB" },
			func(n int64) int64 {
				if n >= 0 {
					t.Errorf("the limit was set to %d", n)
				}
				return inForce
			})
		if got != inForce || source != "GOMEMLIMIT" || strings.Count(out.String(), "\n") != 1 {
			t.Errorf("%d from %q, %s", got, source, out.String())
		}
	}
}

// With the variable set, the call of a program changes nothing in the runtime.
func TestMemoryLimitOfTheProcess(t *testing.T) {
	t.Setenv(memoryVariable, "1GiB")
	before := debug.SetMemoryLimit(-1)
	got, source := MemoryLimit(slog.New(slog.DiscardHandler))
	if got != before || source != memoryVariable || debug.SetMemoryLimit(-1) != before {
		t.Fatalf("%d from %q, before %d", got, source, before)
	}
}
