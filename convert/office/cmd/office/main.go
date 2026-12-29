// Command office is the thin main of the driver for Office files of the convert port: it serves the port on a UNIX socket, and does
// nothing else. The library (atoom.id/convert/office) is the driver. It runs on Linux.
//
//	office [serve] --socket PATH [--input-bytes N] [--text-bytes N] [--wall D] [--cpu D] [--memory-bytes N] [--concurrency N]
//	               [--service NAME] [--allow-unconfined] [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID]
//	               [--socket-mode MODE] [--allow-memory-read-by-same-user]
//	               [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	office version  (also --version)
//
// The limits and their defaults are in the driver's README, as is the memory a host must give. The socket is guarded
// (atoom.id/socket, docs/socket-guard.md): mode 0600 and the uid of the process by default. The exit status is 0 on success, 1 on a
// failure and 2 on a usage error.
//
// Started by Lambda as the extension atoom-convert-office, it serves with the flags of ATOOM_CONVERT_OFFICE_ARGS, registers with the
// Extensions API once its socket answers, and stops on SHUTDOWN (socket.LambdaMain, records 0038 and 0085).
//
// The log goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name (atoom.id/otel), and
// the metrics are read at /metrics only with --metrics. Only the process that serves does either: a child that reads a file starts
// with an empty environment and starts no telemetry.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"

	atoomsocket "atoom.id/socket"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() {
	os.Exit(atoomsocket.LambdaMain(os.Args, []string{"serve"}, os.Stderr, func(args []string) int { return run(args, os.Stdout, os.Stderr) }))
}

func run(args []string, stdout, stderr io.Writer) int {
	// Before anything else: the driver starts this program again to read each file.
	if status, ok := child(args); ok {
		return status
	}
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	switch {
	case verb == "version" || verb == "--version":
		_, _ = fmt.Fprintln(stdout, versionString())
		return 0
	case verb == "serve":
		return serve(args[1:], stderr)
	case strings.HasPrefix(verb, "-"):
		// A container names flags alone.
		return serve(args, stderr)
	}
	_, _ = fmt.Fprintln(stderr, "usage: office serve|version")
	return 2
}

func versionString() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}
