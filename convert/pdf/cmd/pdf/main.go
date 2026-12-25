// Command pdf is the thin main of the PDF driver of the convert port: it serves the port on a UNIX socket, and does nothing else.
// The library (atoom.id/convert/pdf) is the driver. It runs on Linux.
//
//	pdf [serve] --socket PATH [--input-bytes N] [--pages N] [--text-bytes N] [--output-bytes N] [--wall D] [--cpu D]
//	            [--memory-bytes N] [--concurrency N] [--scratch DIR] [--service NAME]
//	            [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	pdf licenses
//	pdf version  (also --version)
//
// The limits and their defaults are in the driver's README, as is the memory a host must give. The socket is guarded
// (atoom.id/socket, docs/socket-guard.md): mode 0600 and the uid of the process by default. The exit status is 0 on success, 1 on a
// failure and 2 on a usage error.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"

	"atoom.id/convert/pdf"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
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
	case verb == "licenses":
		_, _ = fmt.Fprint(stdout, pdf.Notices)
		return 0
	case verb == "serve":
		return serve(args[1:], stderr)
	case strings.HasPrefix(verb, "-"):
		// A container names flags alone.
		return serve(args, stderr)
	}
	_, _ = fmt.Fprintln(stderr, "usage: pdf serve|licenses|version")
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
