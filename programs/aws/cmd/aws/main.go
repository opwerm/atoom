// Command aws is the thin main of atoom-aws, the program that runs the AWS drivers (atoom.id/programs/aws, record 0072).
//
// Started by Lambda as the extension atoom-aws (no argument, AWS_LAMBDA_RUNTIME_API set), it serves with the flags of
// ATOOM_AWS_ARGS, a JSON array such as ["--config","/var/task/atoom-aws.json"], registers with the Extensions API once every listener
// is bound, and stops on SHUTDOWN (socket.LambdaProgramMain, record 0038).
package main

import (
	"os"
	"runtime/debug"

	atoomaws "atoom.id/programs/aws"
	"atoom.id/socket"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() {
	os.Exit(socket.LambdaProgramMain(os.Args, []string{"serve"}, os.Stderr, func(args []string, ready func()) int {
		return atoomaws.Run(args, versionString(), os.Stdout, os.Stderr, ready)
	}))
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
