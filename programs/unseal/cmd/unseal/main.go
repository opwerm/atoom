// Command unseal is the thin main of atoom-unseal (atoom.id/programs/unseal). age starts it as its plugin under the name age-plugin-atoom.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"golang.org/x/term"

	"atoom.id/common/harden"
	"atoom.id/programs/unseal"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() { os.Exit(run()) }

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	e := unseal.Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, UI: terminal{}, Typed: term.IsTerminal(int(os.Stdin.Fd())), Version: versionString(),
		Harden: func() error { _, err := harden.Process(); return err },
	}
	if unseal.IsPlugin(os.Args[1:]) {
		return unseal.RunPlugin(ctx, e, os.Args[1])
	}
	return unseal.Run(ctx, os.Args[1:], e)
}

// terminal asks at the terminal itself, also when the input or the output goes elsewhere.
type terminal struct{}

func (terminal) Secret(question string) (string, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", errors.New("there is no terminal to ask for a secret")
	}
	defer func() { _ = tty.Close() }()
	_, _ = fmt.Fprintf(tty, "%s: ", question)
	b, err := term.ReadPassword(int(tty.Fd()))
	_, _ = fmt.Fprintln(tty)
	defer clear(b)
	return strings.TrimSuffix(string(b), "\r"), err
}

func (terminal) Say(text string) { _, _ = fmt.Fprintln(os.Stderr, text) }

func versionString() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}
