package unseal

import (
	"context"

	"filippo.io/age"
	"filippo.io/age/plugin"

	"atoom.id/sealedfile"
)

// IsPlugin says whether age has started the program as its plugin.
func IsPlugin(args []string) bool {
	for _, a := range args {
		if len(a) > len(pluginFlag) && a[:len(pluginFlag)] == pluginFlag {
			return true
		}
	}
	return false
}

const pluginFlag = "--age-plugin="

// RunPlugin speaks age's plugin protocol. It opens and never writes: a file that age itself writes for the pair would have no id and no last line.
func RunPlugin(ctx context.Context, e Env, machine string) int {
	p, err := plugin.New(PluginName)
	if err != nil {
		return exitUsage
	}
	p.SetIO(e.Stdin, e.Stdout, e.Stderr)
	// age holds the identity, the key of the file and the content in memory that nobody locks, so a swap that cannot be closed is no reason to refuse here.
	_ = e.Harden()
	u := pluginUI{p}
	card := e.card
	if card == nil {
		card = func(ctx context.Context, place cardPlace) (*cardHalf, error) { return openCard(ctx, place, u) }
	}
	var closers []func()
	defer func() {
		for _, c := range closers {
			c()
		}
	}()
	p.HandleIdentity(func(data []byte) (age.Identity, error) {
		h, err := parseLine(ctx, data, func(ctx context.Context, place cardPlace) (*cardHalf, error) {
			half, err := card(ctx, place)
			if err == nil {
				closers = append(closers, half.close)
			}
			return half, err
		})
		if err != nil {
			return nil, err
		}
		return sealedfile.ForAge(ctx, sealedfile.WithPair(h.private)), nil
	})
	if machine != pluginFlag+"identity-v1" {
		_, _ = e.Stderr.Write([]byte("age-plugin-atoom opens files and does not write them: use the program that makes the backups\n"))
		return exitUsage
	}
	return p.IdentityV1()
}

type pluginUI struct{ p *plugin.Plugin }

func (u pluginUI) Secret(question string) (string, error) { return u.p.RequestValue(question, true) }
func (u pluginUI) Say(text string)                        { _ = u.p.DisplayMessage(text) }
