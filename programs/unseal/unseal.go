// Package unseal is atoom-unseal: it opens sealed files (atoom.id/sealedfile) with a recovery key and nothing else, for a rehearsal and for the day when the
// program that wrote them is gone. Started by age as age-plugin-atoom it opens the pair for a plain age program (record 0081, section 2).
package unseal

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"filippo.io/age"
	"filippo.io/age/plugin"

	"atoom.id/common/harden"
	"atoom.id/key/pair"
	"atoom.id/sealedfile"
)

// The exits.
const (
	exitOK      = 0
	exitRefused = 1 // a file did not open, or none was there
	exitUsage   = 2 // the call, or the recovery key
)

// UI asks the person at the terminal, or at the other end of age.
type UI interface {
	Secret(question string) (string, error)
	Say(text string)
}

// Env is what the program needs of its surroundings.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	UI             UI
	Typed          bool // Stdin is a terminal, so a paper is asked for line by line
	Harden         func() error
	Version        string

	card func(context.Context, cardPlace) (*cardHalf, error) // nil: a real card
}

const usage = `atoom-unseal opens sealed files with a recovery key.

  atoom-unseal open KEY [--newer LIST]... [--to DIR] FILE|DIR...
      opens each file to its end and says which do not open. It writes the content only with --to.
  atoom-unseal identity KEY
      prints the pair as an identity line for age (age -d -i). THE LINE IS SECRET.
  atoom-unseal version

KEY is one of:
  --identity FILE              identities of age: its own post-quantum kind, or a line of "atoom-unseal identity"
  --pair FILE                  both halves of a pair in one file, closed with a passphrase
  --card SERIAL --paper FILE   the P-384 half on a YubiKey (--slot, 89), the ML-KEM half on paper; "-" reads the paper from the terminal
  --record FILE                the public halves, kept apart: another pair is refused

Exits: 0 every file opened, 1 a file did not open or there was none, 2 the call or the key.
`

// swapFlag lets the program run where its memory can be swapped to a disk.
const swapFlag = "allow-swap"

type settings struct {
	identity, pairFile, paper, slot, record, to string
	card                                        uint64
	newer                                       list
	allowSwap                                   bool
}

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(s string) error { *l = append(*l, s); return nil }

// Run runs one command and returns the exit code.
func Run(ctx context.Context, args []string, e Env) int {
	if len(args) == 0 {
		_, _ = io.WriteString(e.Stderr, usage)
		return exitUsage
	}
	var s settings
	fl := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	fl.StringVar(&s.identity, "identity", "", "")
	fl.StringVar(&s.pairFile, "pair", "", "")
	fl.Uint64Var(&s.card, "card", 0, "")
	fl.StringVar(&s.slot, "slot", "89", "")
	fl.StringVar(&s.paper, "paper", "", "")
	fl.StringVar(&s.record, "record", "", "")
	fl.BoolVar(&s.allowSwap, swapFlag, false, "")
	if args[0] == "open" {
		fl.Var(&s.newer, "newer", "")
		fl.StringVar(&s.to, "to", "", "")
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintln(e.Stderr, "atoom-unseal:", err)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		_, _ = io.WriteString(e.Stdout, usage)
		return exitOK
	case "version", "--version":
		_, _ = fmt.Fprintln(e.Stdout, e.Version)
		return exitOK
	case "open", "identity":
	default:
		return fail(fmt.Errorf("no command %q; see atoom-unseal help", args[0]))
	}
	if err := fl.Parse(args[1:]); err != nil {
		return fail(fmt.Errorf("%w; see atoom-unseal help", err))
	}
	if (args[0] == "open") != (fl.NArg() > 0) {
		return fail(errors.New("open takes files or directories, identity takes none; see atoom-unseal help"))
	}
	// Before any key is read. Dumps are closed also when the last step, the swap, fails.
	if err := e.Harden(); err != nil {
		var step *harden.StepError
		if !s.allowSwap || !errors.As(err, &step) || step.Step != harden.StepMemoryLock {
			return fail(fmt.Errorf("%w. Turn the swap off, or let the program lock its memory (ulimit -l unlimited), or accept the risk with --%s", err, swapFlag))
		}
	}
	identities, line, done, err := s.keys(ctx, e)
	if err != nil {
		return fail(err)
	}
	defer done()
	if args[0] == "identity" {
		if line == nil {
			return fail(errors.New("identity needs a pair: --pair, or --card with --paper"))
		}
		_, _ = fmt.Fprintln(e.Stdout, line())
		return exitOK
	}
	j := &job{identities: identities, newer: s.newer, to: s.to, out: e.Stdout}
	finished := true
	for _, p := range fl.Args() {
		if err := j.path(ctx, p); err != nil {
			_, _ = fmt.Fprintln(e.Stderr, "atoom-unseal: NOT FINISHED:", err)
			finished = false
			break
		}
	}
	_, _ = fmt.Fprintf(e.Stdout, "%d opened, %d FAILED, %d skipped\n", j.total.opened, j.total.refused, j.total.other)
	if !finished || j.total.refused > 0 || j.total.opened == 0 {
		return exitRefused
	}
	return exitOK
}

// keys opens the one key source that the call names. line is nil for keys of age's own kind.
func (s settings) keys(ctx context.Context, e Env) (ids []sealedfile.Identity, line func() string, done func(), err error) {
	done = func() {}
	sources := 0
	for _, given := range []bool{s.identity != "", s.pairFile != "", s.card != 0 || s.paper != ""} {
		if given {
			sources++
		}
	}
	if sources != 1 || (s.card == 0) != (s.paper == "") || s.card > 1<<32-1 {
		return nil, nil, done, errors.New("name one key: --identity, --pair, or --card with --paper")
	}
	card := e.card
	if card == nil {
		card = func(ctx context.Context, p cardPlace) (*cardHalf, error) { return openCard(ctx, p, e.UI) }
	}
	var closers []func()
	done = func() {
		for _, c := range closers {
			c()
		}
	}
	held := func(ctx context.Context, p cardPlace) (*cardHalf, error) {
		h, err := card(ctx, p)
		if err == nil {
			closers = append(closers, h.close)
		}
		return h, err
	}

	var found []*halves
	switch {
	case s.identity != "":
		ids, found, err = readIdentities(ctx, s.identity, e.UI, held)
	case s.pairFile != "":
		var raw []byte
		if raw, err = readSmall(s.pairFile); err == nil {
			var h *halves
			h, err = readPairFile(raw, func() (string, error) { return e.UI.Secret("Passphrase of the pair file") })
			found = append(found, h)
		}
	default:
		var h *halves
		h, err = s.cardAndPaper(ctx, e, held)
		found = append(found, h)
	}
	if err != nil {
		done()
		return nil, nil, func() {}, err
	}
	if s.record != "" {
		if err := s.compare(found); err != nil {
			done()
			return nil, nil, func() {}, err
		}
	}
	for _, h := range found {
		e.UI.Say("The pair " + h.private.Public().Label())
		ids = append(ids, sealedfile.WithPair(h.private))
		line = h.line
	}
	if len(found) > 1 || s.identity != "" {
		line = nil
	}
	return ids, line, done, nil
}

func (s settings) cardAndPaper(ctx context.Context, e Env, card func(context.Context, cardPlace) (*cardHalf, error)) (*halves, error) {
	slot, err := strconv.ParseUint(s.slot, 16, 8)
	if err != nil {
		return nil, fmt.Errorf("%w: --slot is two hexadecimal digits", ErrKeys)
	}
	in, ask := e.Stdin, func(q string) { _, _ = io.WriteString(e.Stderr, q) }
	if s.paper != "-" {
		raw, err := readSmall(s.paper)
		if err != nil {
			return nil, err
		}
		defer clear(raw)
		in, ask = bytes.NewReader(raw), nil
	} else if !e.Typed {
		ask = nil
	}
	seed, err := readPaper(in, ask)
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	half, err := card(ctx, cardPlace{serial: uint32(s.card), slot: byte(slot)}) //nolint:gosec // keys has compared it
	if err != nil {
		return nil, err
	}
	return withCard(seed, half)
}

// compare holds every pair to the record.
func (s settings) compare(found []*halves) error {
	raw, err := readSmall(s.record)
	if err != nil {
		return err
	}
	want, err := readRecord(raw)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return fmt.Errorf("%w: --record is for a pair, and there is none", ErrKeys)
	}
	for _, h := range found {
		if !h.private.Public().Equal(want) {
			return fmt.Errorf("%w: it is another pair than the one of the record", ErrKeys)
		}
	}
	return nil
}

// readIdentities reads a file of age identities, also one that is closed with a passphrase. The lines of our own plugin are read here, with no other program.
func readIdentities(ctx context.Context, name string, u UI, card func(context.Context, cardPlace) (*cardHalf, error)) ([]sealedfile.Identity, []*halves, error) {
	raw, err := readSmall(name)
	if err != nil {
		return nil, nil, err
	}
	defer clear(raw)
	if bytes.HasPrefix(raw, []byte(ageMagic)) {
		if raw, err = openWithPassphrase(raw, func() (string, error) { return u.Secret("Passphrase of the identity file") }); err != nil {
			return nil, nil, err
		}
		defer clear(raw)
	}
	var ids []sealedfile.Identity
	var found []*halves
	for n, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if name, data, err := plugin.ParseIdentity(l); err == nil {
			if name != PluginName {
				return nil, nil, fmt.Errorf("%w: line %d is for another plugin: use age itself", ErrKeys, n+1)
			}
			h, err := parseLine(ctx, data, card)
			if err != nil {
				return nil, nil, err
			}
			found = append(found, h)
			continue
		}
		some, err := age.ParseIdentities(strings.NewReader(l))
		if err != nil {
			return nil, nil, fmt.Errorf("%w: line %d is no identity", ErrKeys, n+1) // the error of age could hold the line
		}
		for _, i := range some {
			ids = append(ids, sealedfile.WithAge(i))
		}
	}
	if len(ids)+len(found) == 0 {
		return nil, nil, fmt.Errorf("%w: no identity in the file", ErrKeys)
	}
	return ids, found, nil
}

// readSmall reads a file that holds a key or a record. No such file is large.
func readSmall(name string) ([]byte, error) {
	const most = 64 << 10
	f, err := os.Open(name) //nolint:gosec // the path is the caller's
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, most+1))
	if err != nil {
		return nil, err
	}
	if len(b) > most {
		return nil, fmt.Errorf("%w: %q is larger than %d octets", ErrKeys, name, most)
	}
	return b, nil
}

// isNoAnswer is a card, or whatever else holds a half, that did not answer.
func isNoAnswer(err error) bool { return errors.Is(err, pair.ErrAgree) }
