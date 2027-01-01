package start

import (
	"io/fs"
	"log/slog"
	"os"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
)

const (
	// memoryVariable is the variable that the Go runtime reads its soft memory limit from.
	memoryVariable = "GOMEMLIMIT"
	// unlimited is the least number that counts as no limit. Version 1 writes "no limit" as a number close to 2^63.
	unlimited = 1 << 50
)

// cgroups is where the memory limit of a control group stands, in one version of the interface: the mount, and the file of a group.
type cgroups struct{ mount, file string }

var (
	cgroupsV1 = cgroups{mount: "sys/fs/cgroup/memory", file: "memory.limit_in_bytes"}
	cgroupsV2 = cgroups{mount: "sys/fs/cgroup", file: "memory.max"}
)

// MemoryLimit sets the soft memory limit of Go (runtime/debug.SetMemoryLimit) for a program in a container or a systemd unit, says in
// one log line what it did, and returns the limit and where it came from.
//
// When the variable GOMEMLIMIT is set, the runtime has applied it already: nothing is changed, whatever its size, the source is
// "GOMEMLIMIT" and bytes is the limit in force. Else the limit is three quarters of the smallest memory limit of the control group of
// the process and of its parents (cgroup version 2 and 1), and the source is the path of the file that gave it. Else nothing is
// changed, and the result is 0 and "".
func MemoryLimit(log *slog.Logger) (bytes int64, source string) {
	return memoryLimit(logger(log), os.DirFS("/"), os.Getenv, debug.SetMemoryLimit)
}

// memoryLimit is MemoryLimit over the files below "/", a reader of variables and the setter of the runtime.
func memoryLimit(log *slog.Logger, root fs.FS, getenv func(string) string, set func(int64) int64) (int64, string) {
	if getenv(memoryVariable) != "" {
		current := set(-1) // a negative number only asks
		log.Info("memory limit left as the environment has it", "bytes", current, "source", memoryVariable)
		return current, memoryVariable
	}
	smallest, file, found := smallestLimit(root)
	if !found {
		log.Info("no memory limit found, none set")
		return 0, ""
	}
	bytes, source := smallest*3/4, "/"+file // smallest is below 2^50: no overflow
	set(bytes)
	log.Info("memory limit set", "bytes", bytes, "source", source)
	return bytes, source
}

// smallestLimit is the smallest memory limit that holds for the process, and the file that gives it. A limit on a parent holds for its
// children too, so the group and every parent up to the mount are read. A host may have both versions at once; both are read.
func smallestLimit(root fs.FS) (smallest int64, file string, found bool) {
	self, err := fs.ReadFile(root, "proc/self/cgroup")
	if err != nil {
		return 0, "", false
	}
	for line := range strings.Lines(string(self)) {
		// <hierarchy>:<controllers>:<path>. Version 2 is the hierarchy 0 with no controllers.
		field := strings.SplitN(strings.TrimRight(line, "\n"), ":", 3)
		if len(field) != 3 {
			continue
		}
		var version cgroups
		switch {
		case field[0] == "0" && field[1] == "":
			version = cgroupsV2
		case slices.Contains(strings.Split(field[1], ","), "memory"):
			version = cgroupsV1
		default:
			continue
		}
		// A path that begins with "/.." is a group outside the namespace of this process: where it lies under the mount cannot be
		// said, and a limit that is too high is worse than none.
		if field[2] == "/.." || strings.HasPrefix(field[2], "/../") {
			continue
		}
		// Inside a container the path may be the host's and not be there under the mount. The walk then finds nothing until it
		// reaches the mount, which is the group.
		for group := path.Clean("/" + field[2]); ; group = path.Dir(group) {
			name := path.Join(version.mount, group, version.file)
			if limit, ok := readLimit(root, name); ok && (!found || limit < smallest) {
				smallest, file, found = limit, name, true
			}
			if group == "/" {
				break
			}
		}
	}
	return smallest, file, found
}

// readLimit is the limit that a file holds. A file that is not there or cannot be read, and one that holds "max", 0, a number of
// 2^50 or more or no number at all, is no limit.
func readLimit(root fs.FS, name string) (int64, bool) {
	raw, err := fs.ReadFile(root, name)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || n == 0 || n >= unlimited {
		return 0, false
	}
	return int64(n), true
}
