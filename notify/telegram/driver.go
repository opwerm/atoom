// Package telegram is the Telegram bot driver of the notify port (record 0073): a notice is one plain message of a bot to a chat, with
// no link preview, silent when it is normal. It only sends: it never asks Telegram for updates.
//
// A named destination is one chat. A recipient of a class is the numeric user id of a person, who has started the bot: a bot cannot
// write first, and Telegram's refusal is denied. It logs nothing, and no error of it holds an id, a text, the token or a word of
// Telegram.
package telegram

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"atoom.id/notify"
	core "atoom.id/telegram"
	"atoom.id/telegram/bot"
)

// TextLimit is the longest text of a notice, in characters: Telegram takes 4096, and a character may count as two of those.
const TextLimit = core.MaxMessage / 2

// Settings are the bot of the notices. The token is in a file, never in the settings.
type Settings struct {
	TokenFile string `json:"tokenFile"`
	// URL is the Bot API server; "" is Telegram's.
	URL string `json:"url,omitempty"`
	// CAFile holds the authorities the server's certificate is checked against; "" is those of the system.
	CAFile string `json:"caFile,omitempty"`
}

// Driver sends notices by a bot. It is a [notify.Driver].
type Driver struct{ client *bot.Client }

var _ notify.Driver = (*Driver)(nil)

// New makes the driver over a client of the Bot API.
func New(client *bot.Client) *Driver { return &Driver{client: client} }

// Client makes the client of the settings.
func (s Settings) Client() (*bot.Client, error) {
	return bot.New(bot.Options{TokenFile: s.TokenFile, URL: s.URL, CAFile: s.CAFile})
}

// TextLimit implements [notify.Driver].
func (*Driver) TextLimit() int { return TextLimit }

// CheckDestination takes one chat id.
func (*Driver) CheckDestination(to []string) error {
	if len(to) == 1 {
		if _, ok := core.ParseChatID(to[0]); ok {
			return nil
		}
	}
	return errors.New("telegram: a destination is one chat, by its numeric id")
}

// CheckClass takes a class with no domains.
func (*Driver) CheckClass(c notify.Class) error {
	if len(c.Domains) != 0 {
		return errors.New("telegram: a class of a bot has no domains: a recipient is a numeric user id")
	}
	return nil
}

// Recipient is the numeric user id of a person.
func (*Driver) Recipient(_ notify.Class, recipient string) (string, bool) {
	_, ok := core.ParseUserID(recipient)
	return recipient, ok
}

// Send makes one try.
func (d *Driver) Send(ctx context.Context, m notify.Message) (notify.Receipt, error) {
	if d.CheckDestination(slices.Clone(m.To)) != nil {
		return notify.Receipt{}, notify.Refuse(notify.ReasonContent, 0)
	}
	chat, _ := core.ParseChatID(m.To[0])
	sent, err := d.client.SendMessage(ctx, bot.Send{ChatID: chat, Text: m.Text, Silent: !m.Urgent})
	var failed *bot.Error
	switch {
	case err == nil:
		// The number of the message only: the chat id of a class is its recipient.
		return notify.Receipt{Reference: strconv.FormatInt(sent.MessageID, 10)}, nil
	case !errors.As(err, &failed):
		return notify.Receipt{}, notify.ErrUnknown
	}
	switch failed.Kind {
	case bot.Denied:
		return notify.Receipt{}, notify.Refuse(notify.ReasonDenied, 0)
	case bot.Quota:
		return notify.Receipt{}, notify.Refuse(notify.ReasonQuota, failed.RetryAfter)
	case bot.NotSent:
		return notify.Receipt{}, notify.Refuse(notify.ReasonEngine, 0)
	}
	return notify.Receipt{}, notify.ErrUnknown
}
